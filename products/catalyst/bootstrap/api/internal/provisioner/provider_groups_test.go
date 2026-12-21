package provisioner

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"
)

// groupsFixedEnv fixes every server-side value writeTfvars reads from the
// environment, so the variables document depends on the request alone.
func groupsFixedEnv(t *testing.T) {
	t.Helper()
	for _, kv := range os.Environ() {
		if name, _, _ := strings.Cut(kv, "="); strings.HasPrefix(name, "CATALYST_") {
			t.Setenv(name, "")
		}
	}
	t.Setenv("CATALYST_API_PUBLIC_URL", "https://console.parent.example.org/sovereign")
	t.Setenv("CATALYST_GITOPS_REPO_URL", "https://git.parent.example.org/catalog/openova")
	t.Setenv("CATALYST_GITOPS_BRANCH", "main")
	t.Setenv("CATALYST_EGRESS_CIDRS", "198.51.100.10/32")
	t.Setenv("CATALYST_DEFAULT_ADMIN_CIDRS", "203.0.113.0/24")
}

// echoAdapterSpec returns the spec the adapter received, so the variables
// document also holds everything the engine hands the adapter.
func echoAdapterSpec(spec providers.ProvisionSpec) (map[string]any, error) {
	return map[string]any{"adapter_spec": spec}, nil
}

// tfvarsOf writes the variables document of req and returns its bytes.
func tfvarsOf(t *testing.T, req Request) []byte {
	t.Helper()
	dir := t.TempDir()
	if err := writeTfvars(dir, req); err != nil {
		t.Fatalf("writeTfvars: %v", err)
	}
	raw, err := os.ReadFile(filepath.Clean(filepath.Join(dir, "tofu.auto.tfvars.json")))
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func sha(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// oneProviderShapes are the request shapes of the existing tests of this
// package: the legacy singular fields, one region, two regions of one cloud
// (TestWriteTfvars_ModuleSpecPlacesRegions) and the layout with a secondary
// first (TestWriteTfvars_SecondaryLayout_PrimaryIsFirstRegion).
func oneProviderShapes() map[string]func() Request {
	return map[string]func() Request{
		"singular": func() Request {
			req := validBase()
			req.Region, req.ControlPlaneSize, req.WorkerSize = "fsn1", "cx42", "cx32"
			return req
		},
		"one-region": func() Request {
			req := validBase()
			req.Regions = []RegionSpec{{Provider: "hetzner", CloudRegion: "fsn1", ControlPlaneSize: "cx42", WorkerSize: "cx32", WorkerCount: 2}}
			return req
		},
		"two-regions": func() Request {
			req := huaweiValidBase()
			req.BcpTopology = ""
			req.SetCredential("region", "eu-test-9")
			req.Regions = []RegionSpec{
				{Provider: "huawei", CloudRegion: "zone-tag-a", ControlPlaneSize: "s7n.large.4", WorkerSize: "m7n.xlarge.8", WorkerCount: 3},
				{Provider: "huawei", CloudRegion: "zone-tag-b", Zone: "not-written", ControlPlaneSize: "s7n.large.4", WorkerSize: "m7n.xlarge.8", WorkerCount: 2},
			}
			return req
		},
		"secondary-layout": func() Request {
			req := validBase()
			req.BcpTopology = ""
			req.DeploymentID = "0123456789abcdef"
			req.Regions = []RegionSpec{
				{Provider: "hetzner", CloudRegion: "fsn1", ControlPlaneSize: "cpx32", WorkerSize: "cpx32", WorkerCount: 2, Role: "secondary"},
				{Provider: "hetzner", CloudRegion: "fsn1", Code: "fsn1-dataplane", Zone: "fsn1-dc14", ControlPlaneSize: "cpx32", WorkerSize: "cpx42", WorkerCount: 3, Role: "primary"},
			}
			return req
		},
	}
}

// TestProviderGroups_OneProviderRequestUnchanged_Golden is the proof that a
// one-provider request means what it meant before regions carried their own
// provider: for each shape, the validated request, the key of its working
// directory and the variables document the engine writes are byte for byte
// the ones origin/main produced (recorded at 387d1a7f3b with this fixture).
// Its one provider group holds every region, keeps the request's working
// directory, and the group's request writes the same document.
func TestProviderGroups_OneProviderRequestUnchanged_Golden(t *testing.T) {
	groupsFixedEnv(t)
	withDouble(t, oneCloudRegion, echoAdapterSpec)
	golden := map[string]struct {
		key, vars string
		varsLen   int
		request   string
		regionIdx []int
	}{
		"singular":         {"acme-openova-io", "1746f2dcc5b66ea895008d5d3365f33e0d74a36e9c26089a6930b5998af97e96", 5784, "b207a981f82202415bbd89984b055b16f665700c0821c86b1a432fa10b4dfcee", nil},
		"one-region":       {"acme-openova-io", "5bfbf20e7cd851988bbc3467a7f86087754400df2f51f2ebb7c6315a5e1f6019", 5784, "377162ec1584ccd6a8224097af31186d1fab24861bff7e1690b282790abbc0ab", []int{0}},
		"two-regions":      {"acme-openova-io", "979e644b5b336208bb23a87c93bf3b08de20017f7c3e0c2bb1e1a51634fd7cee", 6508, "293cd5975cc90d5575d4368a229ddfe8742951d868589c0229e6220ca5926488", []int{0, 1}},
		"secondary-layout": {"0123456789abcdef", "3b67c69e4a0127ef0f7d6bc57626c10ddefd3ab0da558d3dcb360f837a1c15bb", 6292, "1716ddf95741482ed952703672eb5de08eab564b70f3695669a4abb8ee8b2635", []int{0, 1}},
	}
	shapes := oneProviderShapes()
	if len(shapes) != len(golden) {
		t.Fatalf("%d shapes, %d golden entries", len(shapes), len(golden))
	}
	for name, build := range shapes {
		want := golden[name]
		req := build()
		if err := req.Validate(); err != nil {
			t.Fatalf("%s: Validate: %v", name, err)
		}
		rj, err := json.Marshal(req)
		if err != nil {
			t.Fatal(err)
		}
		if got := sha(rj); got != want.request {
			t.Errorf("%s: validated request json sha256 = %s, origin/main %s", name, got, want.request)
		}
		raw := tfvarsOf(t, req)
		if got := sha(raw); got != want.vars || len(raw) != want.varsLen {
			t.Errorf("%s: variables document sha256 = %s (%d bytes), origin/main %s (%d bytes)", name, got, len(raw), want.vars, want.varsLen)
		}
		groups := ProviderGroups(&req)
		if len(groups) != 1 || groups[0].Provider != req.Provider || !reflect.DeepEqual(groups[0].RegionIdx, want.regionIdx) {
			t.Fatalf("%s: groups = %+v, want one group %q holding %v", name, groups, req.Provider, want.regionIdx)
		}
		if got := req.GroupWorkdirKey(groups[0]); got != want.key || got != req.workdirKey() {
			t.Errorf("%s: group working-directory key = %q, want %q (the request's %q)", name, got, want.key, req.workdirKey())
		}
		sub, err := req.groupRequest(groups[0], len(groups))
		if err != nil {
			t.Fatalf("%s: groupRequest: %v", name, err)
		}
		if got := tfvarsOf(t, sub); string(got) != string(raw) {
			t.Errorf("%s: the group's request writes another document (%s) than the request (%s)", name, sha(got), sha(raw))
		}
	}
}

// TestRequest_ParsesPerRegionProviderAndCredentialsByProvider: the body names
// a provider per region and the credentials of each provider.
func TestRequest_ParsesPerRegionProviderAndCredentialsByProvider(t *testing.T) {
	body := `{"regions":[{"provider":"hetzner","cloudRegion":"fsn1"},{"provider":" Huawei ","cloudRegion":"region-b"},{"provider":"hetzner","cloudRegion":"hel1"}],` +
		`"credentialsByProvider":{"huawei":{"agency":"a-1"},"hetzner":{"hcloud_token":"T"}}}`
	var req Request
	if err := json.Unmarshal([]byte(body), &req); err != nil {
		t.Fatal(err)
	}
	if req.Regions[1].Provider != " Huawei " || req.CredentialsByProvider["huawei"]["agency"] != "a-1" || req.CredentialsByProvider["hetzner"]["hcloud_token"] != "T" {
		t.Fatalf("parsed %+v / %+v", req.Regions, req.CredentialsByProvider)
	}
	want := []ProviderGroup{{Provider: "hetzner", RegionIdx: []int{0, 2}}, {Provider: "huawei", RegionIdx: []int{1}}}
	if got := ProviderGroups(&req); !reflect.DeepEqual(got, want) {
		t.Fatalf("groups = %+v, want %+v", got, want)
	}
	if got := ResolveProvider(&req); got != "hetzner" {
		t.Errorf("ResolveProvider = %q, want the provider of regions[0]", got)
	}
}

// TestProviderGroups_MixedOrderAndWorkdirKeys: groups follow the order in
// which providers first appear, group 0 holds regions[0] even when the
// top-level provider names another one, a group may skip positions, and only
// group 0 keeps the request's working directory.
func TestProviderGroups_MixedOrderAndWorkdirKeys(t *testing.T) {
	req := validBase()
	req.Provider = "hetzner"
	req.Regions = []RegionSpec{{Provider: "huawei"}, {Provider: "hetzner"}, {Provider: "HUAWEI"}, {Provider: "hetzner"}}
	groups := ProviderGroups(&req)
	want := []ProviderGroup{{Provider: "huawei", RegionIdx: []int{0, 2}}, {Provider: "hetzner", RegionIdx: []int{1, 3}}}
	if !reflect.DeepEqual(groups, want) {
		t.Fatalf("groups = %+v, want %+v", groups, want)
	}
	if got := req.GroupWorkdirKey(groups[0]); got != "acme-openova-io" {
		t.Errorf("group 0 key = %q", got)
	}
	if got := req.GroupWorkdirKey(groups[1]); got != "acme-openova-io~r1" {
		t.Errorf("group 1 key = %q, want the sibling acme-openova-io~r1", got)
	}
	if got := homeProvider(&req); got != "huawei" {
		t.Errorf("homeProvider = %q, want the provider of regions[0]", got)
	}
}

// TestCredentialsFor: the home provider reads Credentials overlaid with its
// entry; another provider reads its entry; a provider with none is refused by
// name. The returned map is a copy.
func TestCredentialsFor(t *testing.T) {
	req := Request{
		Credentials:           map[string]string{"a": "1", "b": "2"},
		CredentialsByProvider: map[string]map[string]string{"Hetzner": {"b": "3"}, "plain": {"plain_token": "P"}},
		Regions:               []RegionSpec{{Provider: "hetzner"}, {Provider: "plain"}},
	}
	home, err := req.CredentialsFor("HETZNER")
	if err != nil || !reflect.DeepEqual(home, map[string]string{"a": "1", "b": "3"}) {
		t.Fatalf("home = %v, %v", home, err)
	}
	home["a"] = "changed"
	if req.Credentials["a"] != "1" {
		t.Error("CredentialsFor returned the request's own map")
	}
	other, err := req.CredentialsFor("plain")
	if err != nil || !reflect.DeepEqual(other, map[string]string{"plain_token": "P"}) {
		t.Fatalf("plain = %v, %v", other, err)
	}

	req.CredentialsByProvider = nil
	_, err = req.CredentialsFor("plain")
	var fe *providers.FieldError
	if !errors.As(err, &fe) || fe.Field != "credentialsByProvider.plain" || !strings.Contains(fe.Message, `"plain"`) {
		t.Fatalf("missing credentials of a provider: err = %v, want a refusal on credentialsByProvider.plain", err)
	}
}

// mixedRequest is a valid two-region request whose second region another
// provider builds.
func mixedRequest(topLevel string) Request {
	req := validBase()
	req.Provider = topLevel
	req.BcpTopology = ""
	req.Regions = []RegionSpec{
		{Provider: "hetzner", CloudRegion: "fsn1", ControlPlaneSize: "cx42", WorkerSize: "cx32", WorkerCount: 2},
		{Provider: "huawei", CloudRegion: "region-b", ControlPlaneSize: "s7n.large.4", WorkerSize: "m7n.xlarge.8", WorkerCount: 2},
	}
	return req
}

// TestValidate_MixedProviders_RefusedByName: a request whose regions use two
// providers is refused explicitly, naming both, whether or not the top-level
// provider is set. (Before, with no top-level provider it failed on
// "provider: required", and with one the top-level adapter normalised the
// other provider's region.)
func TestValidate_MixedProviders_RefusedByName(t *testing.T) {
	for _, topLevel := range []string{"", "hetzner", "huawei"} {
		req := mixedRequest(topLevel)
		err := req.Validate()
		var fe *providers.FieldError
		if !errors.As(err, &fe) || fe.Field != "regions" || fe.Message != `use more than one provider ("hetzner", "huawei"); not enabled` {
			t.Errorf("top-level %q: err = %v, want the refusal on regions naming both providers", topLevel, err)
		}
	}
}

// TestValidate_CredentialsByProvider_HomeEntryFolded: the credentials of a
// one-provider request given in credentialsByProvider are folded into
// Credentials, and the request writes the document it writes when they are
// given in credentials.
func TestValidate_CredentialsByProvider_HomeEntryFolded(t *testing.T) {
	groupsFixedEnv(t)
	withDouble(t, oneCloudRegion, echoAdapterSpec)
	legacy := oneProviderShapes()["one-region"]()
	if err := legacy.Validate(); err != nil {
		t.Fatal(err)
	}
	byProvider := oneProviderShapes()["one-region"]()
	byProvider.CredentialsByProvider = map[string]map[string]string{"Hetzner": byProvider.Credentials}
	byProvider.Credentials = nil
	if err := byProvider.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	if byProvider.CredentialsByProvider != nil || byProvider.Credential("hcloud_token") != "TEST-TOKEN-NOT-REAL" {
		t.Fatalf("after Validate: credentials %v, by provider %v", byProvider.Credentials, byProvider.CredentialsByProvider)
	}
	if got, want := tfvarsOf(t, byProvider), tfvarsOf(t, legacy); string(got) != string(want) {
		t.Errorf("credentials by provider write %s, credentials %s", sha(got), sha(want))
	}
}

// TestValidate_CredentialsByProvider_RefusedByName: an entry whose provider
// no region uses, and a provider named twice, are refused on the entry.
func TestValidate_CredentialsByProvider_RefusedByName(t *testing.T) {
	cases := map[string]struct {
		byProvider map[string]map[string]string
		field, msg string
	}{
		"unused provider": {map[string]map[string]string{"huawei": {"agency": "a"}}, "credentialsByProvider.huawei", `no region uses provider "huawei"`},
		"named twice":     {map[string]map[string]string{"hetzner": {"x": "1"}, "Hetzner": {"x": "2"}}, "credentialsByProvider.hetzner", "names the provider twice"},
	}
	for name, tc := range cases {
		req := validBase()
		req.Region = "fsn1"
		req.CredentialsByProvider = tc.byProvider
		err := req.Validate()
		var fe *providers.FieldError
		if !errors.As(err, &fe) || fe.Field != tc.field || fe.Message != tc.msg {
			t.Errorf("%s: err = %v, want %s: %s", name, err, tc.field, tc.msg)
		}
	}
}

// TestRefuseServerOnlyCredentials_CredentialsByProvider: a body never sets a
// server-only key, in credentials or in the entry of any provider.
func TestRefuseServerOnlyCredentials_CredentialsByProvider(t *testing.T) {
	req := Request{CredentialsByProvider: map[string]map[string]string{"hetzner": {"hcloud_token": "T"}, "Huawei": {"access_key": "AK"}}}
	fe := RefuseServerOnlyCredentials(&req)
	if fe == nil || fe.Field != "credentialsByProvider.huawei.access_key" {
		t.Fatalf("got %v, want a refusal on credentialsByProvider.huawei.access_key", fe)
	}
	req.CredentialsByProvider = map[string]map[string]string{"hetzner": {"hcloud_token": "T"}}
	if fe := RefuseServerOnlyCredentials(&req); fe != nil {
		t.Fatalf("a body credential was refused: %v", fe)
	}
}

// TestNormalizeGroups_EachGroupItsOwnProvider: with groups enabled, each group
// is normalised once, by its own provider, with its own credentials; the
// installation reaches the home group only, an explicit storage class no
// group, and the sizes each group sets come back into the regions.
func TestNormalizeGroups_EachGroupItsOwnProvider(t *testing.T) {
	var seen []providers.ProvisionSpec
	withDouble(t, func(spec *providers.ProvisionSpec) {
		for i := range spec.Regions {
			spec.Regions[i].WorkerSize += "-n"
		}
		seen = append(seen, *spec)
	}, nil)
	req := huaweiValidBase()
	req.SetCredential("region", "eu-test-9")
	req.StorageClass = "explicit-class"
	req.Regions = []RegionSpec{
		{Provider: "huawei", CloudRegion: "zone-tag-a", ControlPlaneSize: "s7n.large.4", WorkerSize: "m7n.xlarge.8", WorkerCount: 3},
		{Provider: "hetzner", CloudRegion: "fsn1", ControlPlaneSize: "cx42", WorkerSize: "cx32", WorkerCount: 2},
		{Provider: "huawei", CloudRegion: "zone-tag-b", ControlPlaneSize: "s7n.large.4", WorkerSize: "m7n.xlarge.8", WorkerCount: 1},
	}
	req.CredentialsByProvider = map[string]map[string]string{"hetzner": {"hcloud_token": "TEST-TOKEN-NOT-REAL", "hcloud_project_id": "test-project"}}
	groups := ProviderGroups(&req)
	if err := req.normalizeGroups(groups); err != nil {
		t.Fatalf("normalizeGroups: %v", err)
	}
	if len(seen) != 2 || len(seen[0].Regions) != 2 || len(seen[1].Regions) != 1 {
		t.Fatalf("adapter calls = %d (%+v), want huawei with 2 regions then hetzner with 1", len(seen), seen)
	}
	if seen[0].Installation != testInstallation || seen[0].Creds.Get("access_key") == "" {
		t.Errorf("home group: installation %q, access key %q", seen[0].Installation, seen[0].Creds.Get("access_key"))
	}
	if seen[1].Installation != "" || seen[1].Creds.Get("access_key") != "" || seen[1].Creds.Get("hcloud_token") != "TEST-TOKEN-NOT-REAL" {
		t.Errorf("second group: installation %q, credentials %v", seen[1].Installation, seen[1].Creds.Raw)
	}
	if seen[0].StorageClass != "" || seen[1].StorageClass != "" {
		t.Errorf("explicit storage class reached a group: %q, %q", seen[0].StorageClass, seen[1].StorageClass)
	}
	for i, want := range []string{"m7n.xlarge.8-n", "cx32-n", "m7n.xlarge.8-n"} {
		if got := req.Regions[i].WorkerSize; got != want {
			t.Errorf("regions[%d] worker size = %q, want %q", i, got, want)
		}
	}
	if req.Provider != "huawei" || req.WorkerSize != "m7n.xlarge.8-n" || req.StorageClass != "explicit-class" {
		t.Errorf("request after: provider %q, worker size %q, storage class %q", req.Provider, req.WorkerSize, req.StorageClass)
	}

	req.CredentialsByProvider = nil
	var fe *providers.FieldError
	if err := req.normalizeGroups(groups); !errors.As(err, &fe) || fe.Field != "credentialsByProvider.hetzner" {
		t.Fatalf("group without credentials: err = %v", err)
	}
}
