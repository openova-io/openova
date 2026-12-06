package local

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"sort"
	"strings"
	"testing"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/cloudprofile"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"
)

// moduleDir is infra/providers/local of this repository.
func moduleDir() string {
	return filepath.Join("..", "..", "..", "..", "..", "..", "..", "infra", "providers", Name)
}

// packProfile returns a copy of the cloud profile of the pack, as the engine
// reads it (cloudprofile.Load of infra/providers).
func packProfile(t *testing.T) *cloudprofile.Profile {
	t.Helper()
	profiles, err := cloudprofile.Load(filepath.Dir(moduleDir()))
	if err != nil {
		t.Fatal(err)
	}
	p, ok := profiles[Name]
	if !ok {
		t.Fatalf("no cloud profile %q below %s", Name, filepath.Dir(moduleDir()))
	}
	c := *p
	return &c
}

func fieldOf(err error) string {
	var fe *providers.FieldError
	if errors.As(err, &fe) {
		return fe.Field
	}
	return ""
}

// TestNormalize: the defaults come from the profile, and every value the
// profile does not list is refused on its field.
func TestNormalize(t *testing.T) {
	base := packProfile(t)
	if len(base.Spec.Regions) == 0 || base.Spec.Compute.Defaults == nil {
		t.Fatal("the pack profile has no region or no flavor defaults")
	}
	region, def := base.Spec.Regions[0], *base.Spec.Compute.Defaults

	// other is the pack profile with values no literal of the adapter holds,
	// so a default that is not read from the profile fails this test.
	other := packProfile(t)
	other.Spec.Regions = []cloudprofile.Region{{Code: "site-9", Zones: []string{"site-9b", "site-9c"}, DefaultZone: "site-9c"}}
	other.Spec.Compute.Flavors = []cloudprofile.Flavor{
		{Name: "cp-only", Roles: []string{roleControlPlane}},
		{Name: "w-only", Roles: []string{roleWorker}},
	}
	other.Spec.Compute.Defaults = &cloudprofile.FlavorDefaults{ControlPlaneFlavor: "cp-only", WorkerFlavor: "w-only"}
	single := packProfile(t)
	single.Spec.Capabilities.MultiRegion = false
	// twoCloud lists two cloud regions and allows one: only the capability
	// multiCloudRegion refuses a request that names both.
	twoCloud := packProfile(t)
	twoCloud.Spec.Regions = []cloudprofile.Region{region, {Code: "site-2", Zones: []string{"site-2a"}, DefaultZone: "site-2a"}}
	twoCloud.Spec.Capabilities.MultiRegion, twoCloud.Spec.Capabilities.MultiCloudRegion = true, false

	cases := []struct {
		name    string
		profile *cloudprofile.Profile
		regions []providers.RegionSpec
		field   string                 // the field of the refusal; "" = accepted
		want    []providers.RegionSpec // the regions after Normalize, when accepted
	}{
		{"defaults of the pack profile", base, []providers.RegionSpec{{Code: "region-a", Role: "primary", WorkerCount: 1}}, "",
			[]providers.RegionSpec{{Code: "region-a", CloudRegion: region.Code, Zone: region.DefaultZone, Role: "primary", ControlPlaneSize: def.ControlPlaneFlavor, WorkerSize: def.WorkerFlavor, WorkerCount: 1}}},
		{"defaults of another profile", other, []providers.RegionSpec{{Role: "primary", WorkerCount: 2}}, "",
			[]providers.RegionSpec{{Code: "site-9", CloudRegion: "site-9", Zone: "site-9c", Role: "primary", ControlPlaneSize: "cp-only", WorkerSize: "w-only", WorkerCount: 2}}},
		{"values given are kept", other, []providers.RegionSpec{{Code: "a", CloudRegion: "site-9", Zone: "site-9b", ControlPlaneSize: "cp-only", WorkerSize: "w-only", WorkerCount: 1}}, "",
			[]providers.RegionSpec{{Code: "a", CloudRegion: "site-9", Zone: "site-9b", ControlPlaneSize: "cp-only", WorkerSize: "w-only", WorkerCount: 1}}},
		{"two regions in one cloud region", base, []providers.RegionSpec{{Code: "region-a"}, {Code: "region-b"}}, "",
			[]providers.RegionSpec{
				{Code: "region-a", CloudRegion: region.Code, Zone: region.DefaultZone, ControlPlaneSize: def.ControlPlaneFlavor, WorkerSize: def.WorkerFlavor},
				{Code: "region-b", CloudRegion: region.Code, Zone: region.DefaultZone, ControlPlaneSize: def.ControlPlaneFlavor, WorkerSize: def.WorkerFlavor},
			}},
		{"a worker flavor not listed, no workers", other, []providers.RegionSpec{{WorkerSize: "cp-only"}}, "",
			[]providers.RegionSpec{{Code: "site-9", CloudRegion: "site-9", Zone: "site-9c", ControlPlaneSize: "cp-only", WorkerSize: "cp-only"}}},
		{"no profile", nil, []providers.RegionSpec{{Code: "a"}}, "provider", nil},
		{"no region", base, nil, "regions", nil},
		{"two regions, the profile allows one", single, []providers.RegionSpec{{Code: "a"}, {Code: "b"}}, "regions", nil},
		{"two cloud regions", base, []providers.RegionSpec{{Code: "a"}, {Code: "b", CloudRegion: "elsewhere"}}, "regions[1].cloudRegion", nil},
		{"two cloud regions of the profile, one allowed", twoCloud, []providers.RegionSpec{{Code: "a"}, {Code: "b", CloudRegion: "site-2"}}, "regions[1].cloudRegion", nil},
		{"a cloud region not in the profile", base, []providers.RegionSpec{{Code: "a", CloudRegion: "elsewhere"}}, "regions[0].cloudRegion", nil},
		{"a zone not in the region", other, []providers.RegionSpec{{Zone: "site-9z"}}, "regions[0].zone", nil},
		{"a control-plane flavor not listed", other, []providers.RegionSpec{{ControlPlaneSize: "huge"}}, "regions[0].controlPlaneSize", nil},
		{"a control-plane flavor of the worker role only", other, []providers.RegionSpec{{ControlPlaneSize: "w-only"}}, "regions[0].controlPlaneSize", nil},
		{"a worker flavor of the control-plane role only", other, []providers.RegionSpec{{WorkerSize: "cp-only", WorkerCount: 1}}, "regions[0].workerSize", nil},
		{"the second region is checked", other, []providers.RegionSpec{{Code: "a"}, {Code: "b", WorkerSize: "huge", WorkerCount: 3}}, "regions[1].workerSize", nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			spec := &providers.ProvisionSpec{Regions: append([]providers.RegionSpec(nil), tc.regions...)}
			err := New().Normalize(spec, tc.profile)
			if tc.field != "" {
				if got := fieldOf(err); got != tc.field {
					t.Fatalf("Normalize = %v (field %q), want a refusal on %q", err, got, tc.field)
				}
				return
			}
			if err != nil {
				t.Fatalf("Normalize = %v, want nil", err)
			}
			if !reflect.DeepEqual(spec.Regions, tc.want) {
				t.Fatalf("regions after Normalize\n got %+v\nwant %+v", spec.Regions, tc.want)
			}
		})
	}
}

// TestNormalizeRequiredCredential: a credential field the profile marks
// required is refused when it is missing.
func TestNormalizeRequiredCredential(t *testing.T) {
	p := packProfile(t)
	p.Spec.Credentials.Fields = []cloudprofile.CredentialField{{Key: credRunnerSocket, Label: "socket", Required: true}}
	spec := &providers.ProvisionSpec{Regions: []providers.RegionSpec{{Code: "a"}}}
	if got := fieldOf(New().Normalize(spec, p)); got != "credentials."+credRunnerSocket {
		t.Fatalf("a missing required credential: field %q, want credentials.%s", got, credRunnerSocket)
	}
	spec.Creds = providers.ProviderCreds{Raw: map[string]string{credRunnerSocket: "unix:///run/x.sock"}}
	if err := New().Normalize(spec, p); err != nil {
		t.Fatalf("the credential given: %v", err)
	}
}

// TestTfVars: one row for every combination of the credential (none, blank,
// set) and the profile (the pack's, another with a driver no literal of the
// adapter holds, none, one without a driver). storage_driver is the driver of
// the profile, runner_socket the credential when it is set, and without a
// profile only the credential input is written.
func TestTfVars(t *testing.T) {
	base := packProfile(t)
	if base.Spec.Storage.Driver == "" {
		t.Fatal("the pack profile has no spec.storage.driver")
	}
	pack := base.Spec.Storage.Driver
	other := packProfile(t)
	other.Spec.Storage.Driver = "driver.example.test/other"
	empty := packProfile(t)
	empty.Spec.Storage.Driver = " "
	none := providers.ProviderCreds{}
	blank := providers.ProviderCreds{Raw: map[string]string{credRunnerSocket: "  "}}
	socket := providers.ProviderCreds{Raw: map[string]string{credRunnerSocket: "tcp://127.0.0.1:2375"}}
	const addr = "tcp://127.0.0.1:2375"

	cases := []struct {
		name    string
		creds   providers.ProviderCreds
		profile *cloudprofile.Profile
		want    map[string]any // nil = an error
	}{
		{"no socket, the pack profile", none, base, map[string]any{varStorageDriver: pack}},
		{"no socket, another profile", none, other, map[string]any{varStorageDriver: "driver.example.test/other"}},
		{"no socket, no profile", none, nil, map[string]any{}},
		{"no socket, a profile without a driver", none, empty, nil},
		{"a blank socket, the pack profile", blank, base, map[string]any{varStorageDriver: pack}},
		{"a blank socket, another profile", blank, other, map[string]any{varStorageDriver: "driver.example.test/other"}},
		{"a blank socket, no profile", blank, nil, map[string]any{}},
		{"a blank socket, a profile without a driver", blank, empty, nil},
		{"a socket, the pack profile", socket, base, map[string]any{varStorageDriver: pack, varRunnerSocket: addr}},
		{"a socket, another profile", socket, other, map[string]any{varStorageDriver: "driver.example.test/other", varRunnerSocket: addr}},
		{"a socket, no profile", socket, nil, map[string]any{varRunnerSocket: addr}},
		{"a socket, a profile without a driver", socket, empty, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := New().TfVars(providers.ProvisionSpec{Creds: tc.creds}, tc.profile)
			if tc.want == nil {
				if err == nil {
					t.Fatalf("TfVars = %v, want an error", got)
				}
				return
			}
			if err != nil || !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("TfVars = %v, %v; want %v", got, err, tc.want)
			}
		})
	}
}

// TestTfVarsAreInputsOfTheModule: every variable TfVars writes is declared by
// the module and is neither a common variable nor an engine extra of module
// contract version 1 (the engine refuses such a key, ErrTfVarCollision).
func TestTfVarsAreInputsOfTheModule(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join(moduleDir(), "variables.tf"))
	if err != nil {
		t.Fatal(err)
	}
	declared := map[string]bool{}
	for _, m := range regexp.MustCompile(`(?m)^variable "([a-z0-9_]+)"`).FindAllStringSubmatch(string(raw), -1) {
		declared[m[1]] = true
	}
	craw, err := os.ReadFile(filepath.Join(filepath.Dir(moduleDir()), "_contract", "contract.json"))
	if err != nil {
		t.Fatal(err)
	}
	var contract struct {
		Variables []struct {
			Name string `json:"name"`
		} `json:"variables"`
		EngineExtras []string `json:"engine_extras"`
	}
	if err := json.Unmarshal(craw, &contract); err != nil {
		t.Fatal(err)
	}
	reserved := map[string]bool{}
	for _, v := range contract.Variables {
		reserved[v.Name] = true
	}
	for _, v := range contract.EngineExtras {
		reserved[v] = true
	}
	if len(reserved) == 0 || len(declared) == 0 {
		t.Fatalf("%d contract names and %d module variables read", len(reserved), len(declared))
	}
	vars, err := New().TfVars(providers.ProvisionSpec{Creds: providers.ProviderCreds{Raw: map[string]string{credRunnerSocket: "unix:///x"}}}, packProfile(t))
	if err != nil {
		t.Fatal(err)
	}
	keys := make([]string, 0, len(vars))
	for k := range vars {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	if !reflect.DeepEqual(keys, []string{varRunnerSocket, varStorageDriver}) {
		t.Fatalf("TfVars writes %v", keys)
	}
	for _, k := range keys {
		if !declared[k] {
			t.Errorf("TfVars writes %q, which the module does not declare", k)
		}
		if reserved[k] {
			t.Errorf("TfVars writes %q, a name of module contract version 1", k)
		}
	}
}

// TestTfVarsCarriesTheMarkedCredential: the wipe handler learns which input
// carries a credential by calling TfVars with marked values and no profile.
func TestTfVarsCarriesTheMarkedCredential(t *testing.T) {
	const mark = "\x00credential:" + credRunnerSocket
	vars, err := New().TfVars(providers.ProvisionSpec{Creds: providers.ProviderCreds{Raw: map[string]string{credRunnerSocket: mark}}}, nil)
	if err != nil || vars[varRunnerSocket] != mark {
		t.Fatalf("TfVars = %v, %v; want %s carrying the marked value", vars, err, varRunnerSocket)
	}
}

// moduleLine returns the one line of the module file that matches re, trimmed.
func moduleLine(t *testing.T, file string, re *regexp.Regexp) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Clean(filepath.Join(moduleDir(), file)))
	if err != nil {
		t.Fatal(err)
	}
	var found []string
	for _, l := range strings.Split(string(raw), "\n") {
		if re.MatchString(l) {
			found = append(found, strings.Join(strings.Fields(l), " "))
		}
	}
	if len(found) != 1 {
		t.Fatalf("%s: %d lines match %s, want 1: %q", file, len(found), re, found)
	}
	return found[0]
}

// TestNamePrefixIsTheModulePrefix: the adapter finds what the module made.
// The module's own definitions are read, so a change of either side fails.
func TestNamePrefixIsTheModulePrefix(t *testing.T) {
	want := map[string]string{
		`^\s*fqdn_slug\s*=`:                     `fqdn_slug = replace(var.sovereign_fqdn, ".", "-")`,
		`^\s*name_prefix\s*=`:                   `name_prefix = "catalyst-${local.fqdn_slug}-${substr(var.deployment_id, 0, 8)}"`,
		`^\s*control_planes\s*=`:                `control_planes = { for r in var.regions : "${r.code}-cp1" => {`,
		`^\s*workers\s*=`:                       `workers = merge([for r in var.regions : { for i in range(r.worker_count) : "${r.code}-w${i + 1}" => {`,
		`^\s*name\s*=\s*local\.name_prefix\s*$`: `name = local.name_prefix`,
	}
	for re, line := range want {
		if got := moduleLine(t, "main.tf", regexp.MustCompile(re)); got != line {
			t.Errorf("main.tf: %q, the adapter mirrors %q", got, line)
		}
	}
	for _, re := range []string{`name\s*=\s*"\$\{local\.name_prefix\}-\$\{each\.key\}"`, `"\$\{local\.name_prefix\}-\$\{each\.key\}-rancher"`, `"\$\{local\.name_prefix\}-\$\{each\.key\}-kubelet"`} {
		raw, err := os.ReadFile(filepath.Join(moduleDir(), "main.tf"))
		if err != nil {
			t.Fatal(err)
		}
		if !regexp.MustCompile(re).Match(raw) {
			t.Errorf("main.tf names no object %s: the adapter finds machines and volumes by the prefix and a dash", re)
		}
	}

	cases := []struct{ fqdn, id, want string }{
		{"t1.omani.works", "0123456789abcdef", "catalyst-t1-omani-works-01234567"},
		{"a.b", "abc", "catalyst-a-b-abc"},
		{"a.b", "12345678", "catalyst-a-b-12345678"},
		{" a.b ", " 123456789 ", "catalyst-a-b-12345678"},
		{"", "0123456789abcdef", ""},
		{"t1.omani.works", "", ""},
	}
	for _, tc := range cases {
		got, err := namePrefix(tc.fqdn, tc.id)
		if (err != nil) != (tc.want == "") || got != tc.want {
			t.Errorf("namePrefix(%q, %q) = %q, %v; want %q", tc.fqdn, tc.id, got, err, tc.want)
		}
	}
}

// TestDefaultRunnerSocketIsTheModuleDefault: an empty credential reaches the
// machine driver the module itself uses.
func TestDefaultRunnerSocketIsTheModuleDefault(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join(moduleDir(), "variables.tf"))
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`(?s)variable "runner_socket" \{.*?default\s*=\s*"([^"]*)"`).FindSubmatch(raw)
	if m == nil {
		t.Fatal("variables.tf: no default of runner_socket")
	}
	if string(m[1]) != defaultRunnerSocket {
		t.Fatalf("the module default of runner_socket is %q, the adapter's %q", m[1], defaultRunnerSocket)
	}
	if got := runnerSocket(providers.ProviderCreds{}); got != defaultRunnerSocket {
		t.Fatalf("runnerSocket of no credential = %q", got)
	}
}

// TestRegisteredWithLivenessOnly: the registry returns this adapter for the
// pack name, and of the optional capabilities it has LivenessProber alone.
func TestRegisteredWithLivenessAndIdentityOnly(t *testing.T) {
	cp, err := providers.Get(Name)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := cp.(*Provider); !ok || cp.Name() != Name {
		t.Fatalf("providers.Get(%q) = %T named %q", Name, cp, cp.Name())
	}
	has := map[string]bool{}
	_, has["LivenessProber"] = cp.(providers.LivenessProber)
	_, has["Preflighter"] = cp.(providers.Preflighter)
	_, has["PostApplier"] = cp.(providers.PostApplier)
	_, has["ApplyErrorClassifier"] = cp.(providers.ApplyErrorClassifier)
	_, has["OrphanSweeper"] = cp.(providers.OrphanSweeper)
	_, has["FrontDoorReconciler"] = cp.(providers.FrontDoorReconciler)
	_, has["AdoptionMapper"] = cp.(providers.AdoptionMapper)
	_, has["ObjectStorageValidator"] = cp.(providers.ObjectStorageValidator)
	_, has["ObjectStorageNamer"] = cp.(providers.ObjectStorageNamer)
	_, has["LeftoverLister"] = cp.(providers.LeftoverLister)
	_, has["KeyProber"] = cp.(providers.KeyProber)
	_, has["IdentityManager"] = cp.(providers.IdentityManager)
	want := map[string]bool{"LivenessProber": true, "Preflighter": false, "PostApplier": false, "ApplyErrorClassifier": false, "OrphanSweeper": false,
		"FrontDoorReconciler": false, "AdoptionMapper": false, "ObjectStorageValidator": false, "ObjectStorageNamer": false, "LeftoverLister": false,
		"KeyProber": true, "IdentityManager": true}
	if !reflect.DeepEqual(has, want) {
		t.Fatalf("capabilities %v, want %v", has, want)
	}
}

func TestServerStatus(t *testing.T) {
	for state, want := range map[string]string{"running": "running", "created": "creating", "restarting": "creating", "removing": "deleting",
		"exited": "stopped", "paused": "stopped", "dead": "error", "": "error", "unknown": "error"} {
		if got := serverStatus(state); got != want {
			t.Errorf("serverStatus(%q) = %q, want %q", state, got, want)
		}
	}
}
