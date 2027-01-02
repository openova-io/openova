package provisioner

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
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
// The variables documents were recorded again when ADR-0044 added the one key
// ORIGIN_PARENT_NOTIFY_URL, empty here: 36 bytes each,
// and when ADR-0060 added CLOUD_CREDENTIAL_SHARED ("true" here) and
// CLOUD_CREDENTIAL_FINGERPRINT (empty here): 79 bytes each, and when
// REGISTRY_PATH_TOFU_PROVIDERS became the origin's path: 11 bytes each,
// and when SOV-624 gave the node artifacts the path they are published at:
// 11 bytes each,
// and when ADR-0060 added the four keys of the replacement of the cloud key,
// each with its default here: 141 bytes,
// and when INF-642 gave the provider packages of two platforms their own path:
// 2 bytes each, and when ADR-0080 took the two keys of the object storage out:
// 131 bytes each.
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
		"singular":         {"acme-openova-io", "558caf23ce804a6023397021df8d880e22267e0e0ed7eab8ff6a5058ef22f9e0", 5933, "b207a981f82202415bbd89984b055b16f665700c0821c86b1a432fa10b4dfcee", nil},
		"one-region":       {"acme-openova-io", "815ab0bb353d6c740799dcddac4ab0244a5b912127fbbdcd20f47a08647f7f49", 5933, "377162ec1584ccd6a8224097af31186d1fab24861bff7e1690b282790abbc0ab", []int{0}},
		"two-regions":      {"acme-openova-io", "b419f47b0f67effbb7c768282b6b457929d9df5ff113a5ef9990c808e11b2c54", 6657, "293cd5975cc90d5575d4368a229ddfe8742951d868589c0229e6220ca5926488", []int{0, 1}},
		"secondary-layout": {"0123456789abcdef", "64d5b009a471970e3047ede3e3a6ed3011ddec725ca9e91322f2cc046d79021a", 6441, "1716ddf95741482ed952703672eb5de08eab564b70f3695669a4abb8ee8b2635", []int{0, 1}},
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

// modulePathIn points the engine's module path (CATALYST_TOFU_MODULE_PATH) at
// the hetzner pack of dir, so the engine resolves every provider's pack to
// dir/<provider>.
func modulePathIn(t *testing.T, dir string) {
	t.Helper()
	t.Setenv("CATALYST_TOFU_MODULE_PATH", filepath.Join(dir, "hetzner"))
}

// registryPack is the HCL of a pack whose output network_registry is the JSON
// of a local, built the way the real packs build it, with entry as the entry
// of each region.
func registryPack(entry string) string {
	return "output \"network_registry\" {\n  value = jsonencode(local.network_registry)\n}\n\nlocals {\n  network_registry = {\n    mtu = 1450\n    regions = [\n      for c in local.region_keys : " + entry + "\n    ]\n  }\n}\n"
}

// sitePacksIn writes into dir a pack per provider, whose module declares the
// contract's regions[].siteTunnel when declares[p] is true.
func sitePacksIn(t *testing.T, dir string, declares map[string]bool) {
	t.Helper()
	for p, d := range declares {
		body := registryPack(`{ code = c }`)
		if d {
			body = registryPack("{\n        code = c\n        siteTunnel = {\n          endpoint = \"192.0.2.1\"\n        }\n      }")
		}
		if err := os.MkdirAll(filepath.Join(dir, p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, p, "outputs.tf"), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

// sitePacks points the module path at a folder holding a pack per provider,
// whose module declares the contract's regions[].siteTunnel when declares[p]
// is true.
func sitePacks(t *testing.T, declares map[string]bool) {
	t.Helper()
	dir := t.TempDir()
	sitePacksIn(t, dir, declares)
	modulePathIn(t, dir)
}

// TestValidate_MixedProviders_RefusedByName: a request whose regions use two
// providers is refused by name, saying what is missing, whether or not the
// top-level provider is set: a pack that declares no regions[].siteTunnel, a
// provider with no credentials, a minted identity. (Before S9 every such
// request was refused as "not enabled".)
func TestValidate_MixedProviders_RefusedByName(t *testing.T) {
	refused := func(t *testing.T, req Request, field, message string) {
		t.Helper()
		var fe *providers.FieldError
		if err := req.Validate(); !errors.As(err, &fe) || fe.Field != field || !strings.Contains(fe.Message, message) {
			t.Errorf("top-level %q: err = %v, want the refusal on %s saying %q", req.Provider, err, field, message)
		}
	}
	for _, topLevel := range []string{"", "hetzner", "huawei"} {
		sitePacks(t, map[string]bool{"hetzner": true, "huawei": false})
		refused(t, mixedRequest(topLevel), "regions", `provider "huawei": its pack declares no regions[].siteTunnel of the contract`)

		sitePacks(t, map[string]bool{"hetzner": true, "huawei": true})
		req := mixedRequest(topLevel)
		req.Credentials, req.CredentialsByProvider = map[string]string{}, nil
		other := "huawei"
		if homeProvider(&req) == "huawei" {
			other = "hetzner"
		}
		refused(t, req, "credentialsByProvider."+other, `the regions of provider "`+other+`" need its credentials`)

		req = mixedRequest(topLevel)
		req.CloudCredentialMode = CredentialModeMinted
		refused(t, req, "cloudCredentialMode", "a minted identity serves one provider; a deployment of more than one takes the credentials it is given")
	}
}

// packsOf points the module path at a folder holding, for each provider, a
// pack whose main.tf is the given HCL. It returns the folder.
func packsOf(t *testing.T, mainTF map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for p, body := range mainTF {
		if err := os.MkdirAll(filepath.Join(dir, p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, p, "main.tf"), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	modulePathIn(t, dir)
	return dir
}

// declaresSiteTunnel is packDeclaresSiteTunnel of a pack that can be read.
func declaresSiteTunnel(t *testing.T, provider string) bool {
	t.Helper()
	declared, err := packDeclaresSiteTunnel(provider)
	if err != nil {
		t.Fatalf("the pack of %q: %v", provider, err)
	}
	return declared
}

// The real declarations of regions[].siteTunnel of the two packs of the first
// deployment across two clouds, copied unchanged into the registry entry they
// sit in, built the way those packs build it (output network_registry is the
// JSON of local.network_registry, whose regions is a for expression over the
// regions, whose entry is a merge):
//   - realHuaweiSiteTunnel: infra/providers/huawei/main.tf lines 2386-2390 of
//     branch fix/the-site-tunnel-in-the-second-clouds-pack (b06bdf08fb), an
//     object on several lines inside a for expression;
//   - realAWSSiteTunnel: infra/providers/aws/main.tf lines 482-483 of branch
//     fix/the-site-tunnel-in-the-third-clouds-pack (8aecaad82b), the whole
//     object on one line, with a comment above it.
const (
	realHuaweiSiteTunnel = `output "network_registry" {
  value = jsonencode(local.network_registry)
}

locals {
  network_registry = {
    mtu = 1450
    regions = [
      for c in local.region_keys : merge(
        {
          code = c
        },
        {
          for k, v in {
            siteTunnel = local.site_tunnel_by_region[c]
          } : k => v if local.site_tunnel_enabled
        },
      )
    ]
  }
}
`
	realAWSSiteTunnel = `output "network_registry" {
  value = jsonencode(local.network_registry)
}

locals {
  network_registry = {
    mtu = 1450
    regions = [
      for c in local.region_keys : merge(
        {
          code = c
        },
        # The site tunnel to a peer of another provider group (site-tunnel.tf).
        { for k, v in { siteTunnel = { endpoint = aws_eip.cp[c].public_ip, port = local.site_tunnel_port, gatewayAddress = local.control_plane_ip[c], tunnelAddress = local.site_tunnel_address[c], mtu = local.site_tunnel_mtu } } : k => v if local.site_tunnel_paired },
      )
    ]
  }
}
`
)

// TestPackDeclaresSiteTunnel_RealPairRecognised: the real packs of the first
// deployment across two clouds both declare regions[].siteTunnel, and a
// request of the two passes the refusals of the provider groups.
func TestPackDeclaresSiteTunnel_RealPairRecognised(t *testing.T) {
	packsOf(t, map[string]string{"huawei": realHuaweiSiteTunnel, "aws": realAWSSiteTunnel})
	for _, p := range []string{"huawei", "aws"} {
		if !declaresSiteTunnel(t, p) {
			t.Errorf("the real pack of %q: its regions[].siteTunnel is not recognised", p)
		}
	}
	req := validBase()
	req.Provider, req.BcpTopology = "", BcpTopologyActiveActive
	req.Regions = []RegionSpec{
		{Provider: "huawei", CloudRegion: "region-b", ControlPlaneSize: "s7n.large.4", WorkerSize: "m7n.xlarge.8", WorkerCount: 2},
		{Provider: "aws", CloudRegion: "region-c", ControlPlaneSize: "m7i.large", WorkerSize: "m7i.xlarge", WorkerCount: 2},
	}
	req.CredentialsByProvider = map[string]map[string]string{"aws": {"access_key": "x"}}
	if err := refuseIncompleteGroups(&req); err != nil {
		t.Fatalf("a request of the real pair is refused: %v", err)
	}
}

// TestPackDeclaresSiteTunnel_ReadFromStructure: the declaration is a key of
// the registry entry of the parsed module, whatever the layout of its text: on
// one line, on several lines, with a comment beside it, quoted, or with the
// registry written in place in the output. The key anywhere else declares
// nothing: in a variable's default or type, in tags, as a module argument, in
// an unrelated local, on the registry itself or inside a value of the entry;
// nor does a mention that is no key (a comment, a string, an attribute read).
func TestPackDeclaresSiteTunnel_ReadFromStructure(t *testing.T) {
	declared := map[string]string{
		"one_line":          registryPack(`{ code = c, siteTunnel = { endpoint = "192.0.2.1", port = 51820 } }`),
		"several_lines":     registryPack("{\n        code = c\n        siteTunnel = {\n          endpoint = \"192.0.2.1\"\n          port     = 51820\n        }\n      }"),
		"comment_beside":    registryPack("{\n        # the peer of the other provider group\n        siteTunnel /* contract */ = { endpoint = \"192.0.2.1\" } # its endpoint\n      }"),
		"quoted_key":        registryPack(`{ "siteTunnel" = null }`),
		"registry_in_place": "output \"network_registry\" {\n  value = jsonencode({ regions = [for c in [\"a\"] : { code = c, siteTunnel = null }] })\n}\n",
	}
	for name, body := range declared {
		packsOf(t, map[string]string{"p": body})
		if !declaresSiteTunnel(t, "p") {
			t.Errorf("%s: the declaration is not recognised:\n%s", name, body)
		}
	}
	noEntryKey := registryPack(`{ code = c }`)
	elsewhere := map[string]string{
		"variable_default": "variable \"p\" {\n  default = { siteTunnel = null }\n}\n" + noEntryKey,
		"variable_type":    "variable \"regions\" {\n  type = list(object({ code = string, siteTunnel = optional(string) }))\n}\n" + noEntryKey,
		"tags":             "resource \"x\" \"y\" {\n  tags = { siteTunnel = \"on\" }\n}\n" + noEntryKey,
		"module_argument":  "module \"m\" {\n  source = \"./m\"\n  peer   = { siteTunnel = var.x }\n}\n" + noEntryKey,
		"unrelated_local":  "locals {\n  firewall = { siteTunnel = 51820 }\n}\n" + noEntryKey,
		"on_the_registry":  "output \"network_registry\" {\n  value = jsonencode({ siteTunnel = null, regions = [for c in [\"a\"] : { code = c }] })\n}\n",
		"inside_a_value":   registryPack(`{ code = c, peer = { siteTunnel = null } }`),
		"mentions_only":    "# regions[].siteTunnel in the network registry\nlocals {\n  peers = [for p in local.peer_regions : p if try(p.siteTunnel, null) != null]\n  note  = \"siteTunnel = {}\"\n}\n" + noEntryKey,
		"no_registry":      "locals {\n  region = { code = \"x\", siteTunnel = null }\n}\n",
	}
	for name, body := range elsewhere {
		packsOf(t, map[string]string{"p": body})
		if declaresSiteTunnel(t, "p") {
			t.Errorf("%s: a declaration is recognised where there is none:\n%s", name, body)
		}
	}
}

// TestPackDeclaresSiteTunnel_UnreadableEntryRefusedByName: a registry entry
// built in a form the check cannot follow is refused naming the provider, the
// file and the line where it is built, never guessed: the request is refused
// with that message, not as a pack that declares nothing.
func TestPackDeclaresSiteTunnel_UnreadableEntryRefusedByName(t *testing.T) {
	cases := map[string]struct {
		body string
		line int
	}{
		"not_jsonencode":   {"output \"network_registry\" {\n  value = local.network_registry\n}\n", 2},
		"registry_merged":  {"output \"network_registry\" {\n  value = jsonencode(merge(local.a, local.b))\n}\n", 2},
		"local_not_found":  {"output \"network_registry\" {\n  value = jsonencode(local.registry)\n}\n", 2},
		"regions_by_local": {"output \"network_registry\" {\n  value = jsonencode({\n    regions = local.regions\n  })\n}\n", 3},
		"entry_by_call":    {registryPack(`lookup(local.entries, c)`), 9},
		"computed_key":     {registryPack(`{ (local.k) = null }`), 9},
		"filter_changes":   {registryPack("merge(\n        { code = c },\n        { for k, v in local.extra : k => v },\n      )"), 11},
	}
	for name, c := range cases {
		dir := packsOf(t, map[string]string{"hetzner": realHuaweiSiteTunnel, "huawei": c.body})
		want := `the registry entry of "huawei" is built in a way this check cannot read: ` + filepath.Join(dir, "huawei", "main.tf") + ":" + strconv.Itoa(c.line)
		if _, err := packDeclaresSiteTunnel("huawei"); err == nil || err.Error() != want {
			t.Errorf("%s: err = %v, want %q", name, err, want)
		}
		var fe *providers.FieldError
		err := func() error { req := mixedRequest(""); return req.Validate() }()
		if !errors.As(err, &fe) || fe.Field != "regions" || fe.Message != want {
			t.Errorf("%s: the request: err = %v, want the refusal on regions %q", name, err, want)
		}
	}
}

// TestPackDeclaresSiteTunnel_RealPacksReadable: the registry entry of every
// pack of the repository is built in a form the check reads.
func TestPackDeclaresSiteTunnel_RealPacksReadable(t *testing.T) {
	real, err := filepath.Abs(ProvidersDir)
	if err != nil {
		t.Fatal(err)
	}
	modulePathIn(t, real)
	for _, p := range []string{"aws", "hetzner", "huawei", "local"} {
		if _, err := packDeclaresSiteTunnel(p); err != nil {
			t.Errorf("the pack of %q: %v", p, err)
		}
	}
}

// unreadableRefusal asserts that a request of hetzner and huawei is refused
// because the pack of huawei could not be read, naming the provider, the file
// and the error, and never as a pack that declares no site tunnel.
func unreadableRefusal(t *testing.T, file, cause string) {
	t.Helper()
	var fe *providers.FieldError
	err := func() error { req := mixedRequest(""); return req.Validate() }()
	want := `the pack of "huawei" could not be read: ` + file + ": "
	if !errors.As(err, &fe) || fe.Field != "regions" || !strings.Contains(fe.Message, want) || !strings.Contains(fe.Message, cause) {
		t.Fatalf("err = %v, want the refusal on regions starting %q and naming %q", err, want, cause)
	}
	if strings.Contains(fe.Message, "declares no") {
		t.Fatalf("an unreadable pack is refused as one that declares nothing: %v", err)
	}
}

// TestValidate_PackMissingDirectory_RefusedWithItsError: the pack directory of
// a provider does not exist; the request is refused naming the directory and
// the error of its listing.
func TestValidate_PackMissingDirectory_RefusedWithItsError(t *testing.T) {
	dir := packsOf(t, map[string]string{"hetzner": realHuaweiSiteTunnel})
	unreadableRefusal(t, filepath.Join(dir, "huawei"), "no such file or directory")
}

// TestValidate_PackUnreadableFile_RefusedWithItsError: a *.tf file of a pack
// cannot be read (a link to a file that is not there, which no user can read);
// the request is refused naming the file and the error of its read.
func TestValidate_PackUnreadableFile_RefusedWithItsError(t *testing.T) {
	dir := packsOf(t, map[string]string{"hetzner": realHuaweiSiteTunnel, "huawei": realHuaweiSiteTunnel})
	file := filepath.Join(dir, "huawei", "variables.tf")
	if err := os.Symlink(filepath.Join(dir, "huawei", "absent.tf.src"), file); err != nil {
		t.Fatal(err)
	}
	unreadableRefusal(t, file, "no such file or directory")
}

// TestValidate_PackFileDoesNotParse_RefusedWithItsError: a *.tf file of a pack
// does not parse; the request is refused naming the file and the parse error,
// even when another file of the pack declares the site tunnel.
func TestValidate_PackFileDoesNotParse_RefusedWithItsError(t *testing.T) {
	dir := packsOf(t, map[string]string{"hetzner": realHuaweiSiteTunnel, "huawei": realHuaweiSiteTunnel})
	file := filepath.Join(dir, "huawei", "outputs.tf")
	if err := os.WriteFile(file, []byte("locals {\n  r = {\n    siteTunnel = {\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	unreadableRefusal(t, file, "line ")
}

// TestPackDir_UnsetModulePathIsTheEnginesDirectory: with
// CATALYST_TOFU_MODULE_PATH unset, the check reads each pack in the directory
// the engine New configures runs the provisioning tool in.
func TestPackDir_UnsetModulePathIsTheEnginesDirectory(t *testing.T) {
	t.Setenv("CATALYST_TOFU_MODULE_PATH", "")
	for _, provider := range []string{"hetzner", "huawei", "aws"} {
		if got, want := packDir(provider), New().resolveModulePath(provider); got != want {
			t.Fatalf("provider %q: the check reads %s, the engine runs the provisioning tool in %s", provider, got, want)
		}
	}
}

// TestPackDeclaresSiteTunnel_FollowsTheModulePath: the check reads the packs
// in the directory the engine runs the provisioning tool in, resolved from the
// module path, never the default directory of the packs: with the module path
// at packs that declare the field and the default directory at packs that do
// not, the request passes, and the other way round it is refused.
func TestPackDeclaresSiteTunnel_FollowsTheModulePath(t *testing.T) {
	prev := ProvidersDir
	t.Cleanup(func() { ProvidersDir = prev })
	for _, modulePathDeclares := range []bool{true, false} {
		moduleDir, defaultDir := t.TempDir(), t.TempDir()
		sitePacksIn(t, moduleDir, map[string]bool{"hetzner": modulePathDeclares, "huawei": modulePathDeclares})
		sitePacksIn(t, defaultDir, map[string]bool{"hetzner": !modulePathDeclares, "huawei": !modulePathDeclares})
		modulePathIn(t, moduleDir)
		ProvidersDir = defaultDir
		if got := packDir("huawei"); got != filepath.Join(moduleDir, "huawei") {
			t.Fatalf("the check reads %s, want the pack the engine runs in, %s", got, filepath.Join(moduleDir, "huawei"))
		}
		if got := New().resolveModulePath("huawei"); got != packDir("huawei") {
			t.Fatalf("the engine runs the provisioning tool in %s, the check reads %s", got, packDir("huawei"))
		}
		req := mixedRequest("")
		req.CredentialsByProvider = map[string]map[string]string{"hetzner": {"k": "x"}, "huawei": {"k": "x"}}
		// The check itself: Validate also reads the cloud profiles from the
		// default directory, which this test fills with packs only.
		err := refuseIncompleteGroups(&req)
		if modulePathDeclares && err != nil {
			t.Errorf("the module path declares the field, the default directory does not: err = %v, want the request accepted", err)
		}
		var fe *providers.FieldError
		if !modulePathDeclares && (!errors.As(err, &fe) || !strings.Contains(fe.Message, "its pack declares no regions[].siteTunnel of the contract")) {
			t.Errorf("the default directory declares the field, the module path does not: err = %v, want the refusal of a pack that declares none", err)
		}
	}
}

// TestValidate_PackWithoutSiteTunnel_RefusedByName: a pack whose module only
// mentions siteTunnel (in a comment, a string and an attribute read) truly
// lacks the field, and the request is refused naming that provider.
func TestValidate_PackWithoutSiteTunnel_RefusedByName(t *testing.T) {
	packsOf(t, map[string]string{
		"hetzner": realHuaweiSiteTunnel,
		"huawei":  "# regions[].siteTunnel of the peer\nlocals {\n  peers = [for p in local.peer_regions : p if try(p.siteTunnel, null) != null]\n  note  = \"siteTunnel = {}\"\n}\n",
	})
	var fe *providers.FieldError
	err := func() error { req := mixedRequest(""); return req.Validate() }()
	if !errors.As(err, &fe) || fe.Field != "regions" || !strings.Contains(fe.Message, `provider "huawei": its pack declares no regions[].siteTunnel of the contract`) {
		t.Fatalf("err = %v, want the refusal on regions naming provider \"huawei\"", err)
	}
}

// TestValidate_MoreThanTwoProviders_RefusedByName: a request whose regions use
// three providers is refused by name, even when every pack declares the site
// tunnel and every provider has its credentials: three clouds in one
// deployment were never rehearsed.
func TestValidate_MoreThanTwoProviders_RefusedByName(t *testing.T) {
	sitePacks(t, map[string]bool{"hetzner": true, "huawei": true, "aws": true})
	for _, topLevel := range []string{"", "hetzner", "huawei", "aws"} {
		req := mixedRequest(topLevel)
		req.Regions = append(req.Regions, RegionSpec{Provider: "aws", CloudRegion: "region-c", ControlPlaneSize: "m7i.large", WorkerSize: "m7i.xlarge", WorkerCount: 2})
		req.CredentialsByProvider = map[string]map[string]string{"hetzner": {"k": "x"}, "huawei": {"k": "x"}, "aws": {"k": "x"}}
		var fe *providers.FieldError
		err := req.Validate()
		if !errors.As(err, &fe) || fe.Field != "regions" || !strings.Contains(fe.Message, "the regions use 3 providers (") ||
			!strings.Contains(fe.Message, `"hetzner"`) || !strings.Contains(fe.Message, `"huawei"`) || !strings.Contains(fe.Message, `"aws"`) ||
			!strings.Contains(fe.Message, "a deployment of more than two providers is refused: three clouds in one deployment were never rehearsed, and the order (the first provider, the second, the first again) and the site tunnel are designed for two") {
			t.Errorf("top-level %q: err = %v, want the refusal on regions of more than two providers", topLevel, err)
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
