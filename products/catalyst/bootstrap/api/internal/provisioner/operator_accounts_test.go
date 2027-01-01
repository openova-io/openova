package provisioner

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"
)

func mountedFiles(t *testing.T, files map[string]string) {
	t.Helper()
	dir, was := t.TempDir(), CloudCredentialsDir()
	for name, value := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(value+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	SetCloudCredentialsDir(dir)
	t.Cleanup(func() { SetCloudCredentialsDir(was) })
}

func TestOperatorAccess_NeverAnotherAccountInstead(t *testing.T) {
	mountedFiles(t, map[string]string{
		"cloud-credential.aws.access_key":        "plain",
		"cloud-credential.aws.second.access_key": "named",
		"cloud-credential.aws.empty.access_key":  "",
		"cloud-credential.huawei.only.region":    "r",
	})
	for _, c := range []struct{ provider, account, key, want string }{
		{"aws", "", "access_key", "plain"},
		{" AWS ", "second", "access_key", "named"},
		{"huawei", "only", "region", "r"},
	} {
		if got, err := OperatorAccess(c.provider, c.account); err != nil || len(got) != 1 || got[c.key] != c.want {
			t.Errorf("%s %q: %v, %v", c.provider, c.account, got, err)
		}
	}
	for _, c := range [][2]string{{"aws", "third"}, {"aws", "empty"}, {"aws", "Second"}, {"huawei", "second"}, {"hetzner", "second"}} {
		got, err := OperatorAccess(c[0], c[1])
		var fe *providers.FieldError
		if got != nil || !errors.Is(err, ErrAccountNotMounted) || !errors.As(err, &fe) || fe.Field != "cloudAccounts."+c[0] {
			t.Errorf("%v: %v, %v; want the refusal", c, got, err)
		}
	}
	if got, err := OperatorCredentials("huawei"); err != nil || len(got) != 0 {
		t.Errorf("the account without a name got %v, %v of a named one", got, err)
	}
	all, err := ReadOperatorCredentials(CloudCredentialsDir())
	if err != nil || len(all) != 1 || all["aws"]["access_key"] != "plain" {
		t.Errorf("read %v, %v", all, err)
	}
}

func TestOperatorFiles_RefusedNames(t *testing.T) {
	for _, name := range []string{
		"cloud-credential.aws.second.cloud_api_domain", "cloud-credential.aws.second.third.access_key",
		"cloud-credential.aws.Second.access_key", "cloud-credential.aws.2nd.access_key", "cloud-credential.aws..access_key",
	} {
		mountedFiles(t, map[string]string{name: "x"})
		if _, err := OperatorAccess("aws", "second"); err == nil || errors.Is(err, ErrAccountNotMounted) || !strings.Contains(err.Error(), name) {
			t.Errorf("%s: %v; want the file refused", name, err)
		}
	}
}

// Two regions of two clouds: each cloud is filled from the account that the
// request names for it, the caller's maps are not written to, and a further
// cloud without a name is not filled, as before.
func TestFillOperatorAccess_EachCloudFromItsAccount(t *testing.T) {
	mountedFiles(t, map[string]string{
		"cloud-credential.aws.access_key":          "aws-plain",
		"cloud-credential.aws.second.access_key":   "aws-second",
		"cloud-credential.huawei.access_key":       "huawei-plain",
		"cloud-credential.huawei.other.access_key": "huawei-other",
	})
	for _, c := range []struct {
		accounts         map[string]string
		home, further    string
		first, mapsStand bool
	}{
		{nil, "huawei-plain", "", true, true},
		{map[string]string{"aws": "second"}, "huawei-plain", "aws-second", true, true},
		{map[string]string{"Huawei": "other"}, "huawei-other", "", true, true},
		{map[string]string{"huawei": "other", "aws": "second"}, "huawei-other", "aws-second", true, true},
	} {
		own, entry := map[string]string{"region": "r"}, map[string]map[string]string{"aws": {"region": "s"}}
		r := Request{Provider: "huawei", CloudAccounts: c.accounts, Credentials: own, CredentialsByProvider: entry,
			Regions: []RegionSpec{{Provider: "huawei"}, {Provider: "aws"}}}
		filled, err := FillOperatorAccess(&r)
		if err != nil || filled != c.first || r.Credentials["access_key"] != c.home || r.CredentialsByProvider["aws"]["access_key"] != c.further || r.CredentialsByProvider["aws"]["region"] != "s" {
			t.Errorf("%v: %v, %v, %v, %v", c.accounts, filled, err, r.Credentials, r.CredentialsByProvider)
		}
		if len(own) != 1 || len(entry["aws"]) != 1 {
			t.Errorf("%v: the caller's maps were written to: %v %v", c.accounts, own, entry)
		}
	}
	r := Request{Provider: "huawei", CloudAccounts: map[string]string{"aws": "gone"}, Regions: []RegionSpec{{Provider: "huawei"}, {Provider: "aws"}}}
	if _, err := FillOperatorAccess(&r); !errors.Is(err, ErrAccountNotMounted) {
		t.Errorf("an account that is gone: %v", err)
	}
}
