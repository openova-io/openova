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

// kindIndex: object-storage, whose composite kind is ObjectBucket, postgres, whose composite kind is
// PostgresInstance, and cache, which has none.
const kindIndex = `{"capabilities": [
 {"name": "object-storage", "title": "Object storage", "compositeKind": "ObjectBucket", "defaultImplementation": "bp-object-bucket", "contracts": [
   {"version": "v1", "status": "current", "probe": "p1", "keys": [], "contextFields": []}], "providers": []},
 {"name": "postgres", "title": "PostgreSQL database", "compositeKind": "PostgresInstance", "defaultImplementation": "bp-postgres", "contracts": [
   {"version": "v1", "status": "current", "probe": "g1", "keys": [], "contextFields": []}], "providers": []},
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
		{name: "cloud offers managed PostgreSQL", pack: "huawei", capability: "postgres", ok: true},
		{name: "cloud without managed PostgreSQL", pack: "hetzner", capability: "postgres", reason: "the cloud profile hetzner has no spec.services.postgresinstances"},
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

	// A cloud whose profile says one service is not available: that capability is not available, with
	// the profile's reason, and the other stays available.
	for _, tc := range []struct {
		entry, off, other, reason string
	}{
		{"objectbuckets", "object-storage", "postgres", "no object storage in this cloud region"},
		{"postgresinstances", "postgres", "object-storage", "no managed PostgreSQL in this cloud region"},
	} {
		t.Run("cloud says "+tc.entry+" is not available", func(t *testing.T) {
			dir := t.TempDir()
			for _, f := range []string{filepath.Join("_contract", "cloudprofile.schema.json"), filepath.Join("huawei", "profile.yaml")} {
				b, err := os.ReadFile(filepath.Clean(filepath.Join(repoProviders, f)))
				if err != nil {
					t.Fatal(err)
				}
				if f == filepath.Join("huawei", "profile.yaml") {
					from := tc.entry + ": {available: true}"
					if !strings.Contains(string(b), from) {
						t.Fatalf("huawei profile has no %q to turn off", from)
					}
					b = []byte(strings.Replace(string(b), from, tc.entry+`: {available: false, reason: "`+tc.reason+`"}`, 1))
				}
				if err := os.MkdirAll(filepath.Join(dir, filepath.Dir(f)), 0o750); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(dir, f), b, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			t.Setenv(cloudprofile.ProviderEnv, "huawei")
			t.Setenv(cloudprofile.InstallationEnv, "")
			services := FromCloudProfile(context.Background(), idx, dir, noRead)
			if ok, reason := services.Available(tc.off); ok || reason != tc.reason {
				t.Errorf("Available(%s) = %v %q, want false with the profile's reason", tc.off, ok, reason)
			}
			if ok, reason := services.Available(tc.other); !ok || reason != "" {
				t.Errorf("Available(%s) = %v %q, want available", tc.other, ok, reason)
			}
		})
	}

	// The registry offers the cloud-native implementation exactly where the profile says the cloud has it.
	bps := []*unstructured.Unstructured{
		provider("bp-object-bucket", "object-storage", "in-cluster", "stable"),
		provider("bp-object-bucket-managed", "object-storage", "cloud-native", "stable"),
		provider("bp-postgres", "postgres", "in-cluster", "stable"),
		provider("bp-postgres-managed", "postgres", "cloud-native", "stable"),
	}
	for _, tc := range []struct {
		pack, capability string
		want             []string
	}{
		{"huawei", "object-storage", []string{"bp-object-bucket", "bp-object-bucket-managed"}},
		{"hetzner", "object-storage", []string{"bp-object-bucket"}},
		{"huawei", "postgres", []string{"bp-postgres", "bp-postgres-managed"}},
		{"hetzner", "postgres", []string{"bp-postgres"}},
	} {
		t.Setenv(cloudprofile.ProviderEnv, tc.pack)
		t.Setenv(cloudprofile.InstallationEnv, "")
		reg := NewRegistry(idx, bps, nil, FromCloudProfile(context.Background(), idx, repoProviders, noRead))
		if got := names(reg.Offer(tc.capability).Offered); strings.Join(got, ",") != strings.Join(tc.want, ",") {
			t.Errorf("%s %s: offered %v, want %v", tc.pack, tc.capability, got, tc.want)
		}
	}
}
