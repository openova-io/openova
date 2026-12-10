package capability

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/cloudprofile"
)

// kindIndex: object-storage, whose composite kind is ObjectBucket, and cache, which has none.
const kindIndex = `{"capabilities": [
 {"name": "object-storage", "title": "Object storage", "compositeKind": "ObjectBucket", "defaultImplementation": "bp-object-bucket", "contracts": [
   {"version": "v1", "status": "current", "probe": "p1", "keys": [], "contextFields": []}], "providers": []},
 {"name": "cache", "title": "Cache", "defaultImplementation": "bp-cache", "contracts": [
   {"version": "v1", "status": "current", "probe": "c1", "keys": [], "contextFields": []}], "providers": []}]}`

// repoProviders is infra/providers of this repository.
var repoProviders = filepath.Join("..", "..", "..", "..", "..", "..", "infra", "providers")

func TestCloudServices(t *testing.T) {
	idx, err := LoadIndex([]byte(kindIndex))
	if err != nil {
		t.Fatal(err)
	}
	noRead := cloudprofile.InstallationReader(func(context.Context, string) ([]byte, error) {
		return nil, errors.New("no installation here")
	})
	for _, tc := range []struct {
		name, pack, installation, capability string
		ok                                   bool
		reason                               string
	}{
		{name: "no pack named", capability: "object-storage", reason: "cloud profile: "},
		{name: "unknown pack", pack: "nowhere", capability: "object-storage", reason: "cloud profile: "},
		{name: "installation unreadable", pack: "huawei", installation: "site-a", capability: "object-storage", reason: "cloud profile: cloudprofile: installation \"site-a\": no installation here"},
		{name: "cloud offers the service", pack: "huawei", capability: "object-storage", ok: true},
		{name: "capability without a composite", pack: "huawei", capability: "cache", reason: "the capability cache has no composite kind"},
		{name: "cloud without the service", pack: "hetzner", capability: "object-storage", reason: "the cloud profile hetzner has no spec.services.objectbuckets"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(cloudprofile.ProviderEnv, tc.pack)
			t.Setenv(cloudprofile.InstallationEnv, tc.installation)
			ok, reason := FromCloudProfile(context.Background(), idx, repoProviders, noRead).Available(tc.capability)
			if ok != tc.ok || !strings.HasPrefix(reason, tc.reason) || (tc.reason == "") != (reason == "") {
				t.Errorf("Available(%s) = %v %q, want %v %q", tc.capability, ok, reason, tc.ok, tc.reason)
			}
		})
	}

	// A cloud whose profile says the service is not available: not available, with the profile's reason.
	t.Run("cloud says the service is not available", func(t *testing.T) {
		dir := t.TempDir()
		for _, f := range []string{filepath.Join("_contract", "cloudprofile.schema.json"), filepath.Join("huawei", "profile.yaml")} {
			b, err := os.ReadFile(filepath.Clean(filepath.Join(repoProviders, f)))
			if err != nil {
				t.Fatal(err)
			}
			b = []byte(strings.Replace(string(b), "services: {objectbuckets: {available: true}}", `services: {objectbuckets: {available: false, reason: "no object storage in this cloud region"}}`, 1))
			if err := os.MkdirAll(filepath.Join(dir, filepath.Dir(f)), 0o750); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, f), b, 0o600); err != nil {
				t.Fatal(err)
			}
		}
		t.Setenv(cloudprofile.ProviderEnv, "huawei")
		t.Setenv(cloudprofile.InstallationEnv, "")
		ok, reason := FromCloudProfile(context.Background(), idx, dir, noRead).Available("object-storage")
		if ok || reason != "no object storage in this cloud region" {
			t.Errorf("Available(object-storage) = %v %q, want false with the profile's reason", ok, reason)
		}
	})

	// The registry offers the cloud-native implementation exactly where the profile says the cloud has it.
	bps := []*unstructured.Unstructured{
		provider("bp-object-bucket", "object-storage", "in-cluster", "stable"),
		provider("bp-object-bucket-managed", "object-storage", "cloud-native", "stable"),
	}
	for pack, want := range map[string][]string{
		"huawei":  {"bp-object-bucket", "bp-object-bucket-managed"},
		"hetzner": {"bp-object-bucket"},
	} {
		t.Setenv(cloudprofile.ProviderEnv, pack)
		t.Setenv(cloudprofile.InstallationEnv, "")
		reg := NewRegistry(idx, bps, nil, FromCloudProfile(context.Background(), idx, repoProviders, noRead))
		if got := names(reg.Offer("object-storage").Offered); strings.Join(got, ",") != strings.Join(want, ",") {
			t.Errorf("%s: offered %v, want %v", pack, got, want)
		}
	}
}
