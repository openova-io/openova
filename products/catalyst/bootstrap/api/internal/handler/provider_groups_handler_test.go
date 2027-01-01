// provider_groups_handler_test.go — the handlers work per provider group.
//
// A deployment whose regions name more than one provider has one provider
// group per provider (provisioner.ProviderGroups). These tests drive the wipe,
// the janitor's probe, destroy and sweep, the export, the delivered state and
// the secondary kubeconfig through two fake providers that record every call
// and the credential VALUES they are given, with no cloud. The one-group tests
// hold each handler to the path it took before groups existed: the same
// calls, with the same arguments, against the same directory.
package handler

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/cloudprofile"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providergroup"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
)

const (
	s5A = "s5fakea"
	s5B = "s5fakeb"
)

type s5Call struct {
	Op       string
	Provider string
	DepID    string
	Creds    map[string]string
	Recorded providers.RecordedPlace // of a wipe
}

var (
	s5Mu    sync.Mutex
	s5Seen  []s5Call
	s5Fails = map[string]bool{}
	s5Hooks = map[string]func(){} // run at the start of a provider's wipe

	s5DuringKilled func() // run by wipeRestartedDuring at the moment its program is killed
)

func s5During(provider string, hook func()) {
	s5Mu.Lock()
	defer s5Mu.Unlock()
	s5Hooks[provider] = hook
}

func s5Reset(fail ...string) {
	s5Mu.Lock()
	defer s5Mu.Unlock()
	s5Seen = nil
	s5Hooks = map[string]func(){}
	s5Fails = map[string]bool{}
	for _, f := range fail {
		s5Fails[f] = true
	}
}

func s5Record(op, provider, depID string, creds map[string]string, recorded ...providers.RecordedPlace) bool {
	s5Mu.Lock()
	defer s5Mu.Unlock()
	c := make(map[string]string, len(creds))
	for k, v := range creds {
		c[k] = v
	}
	call := s5Call{Op: op, Provider: provider, DepID: depID, Creds: c}
	if len(recorded) == 1 {
		call.Recorded = recorded[0]
	}
	s5Seen = append(s5Seen, call)
	return s5Fails[provider]
}

func s5Calls(op string) []s5Call {
	s5Mu.Lock()
	defer s5Mu.Unlock()
	var out []s5Call
	for _, c := range s5Seen {
		if c.Op == op {
			out = append(out, c)
		}
	}
	return out
}

func s5Providers(calls []s5Call) []string {
	out := make([]string, 0, len(calls))
	for _, c := range calls {
		out = append(out, c.Provider)
	}
	return out
}

// s5NoForeignCreds fails when a call of one provider carried a credential
// value of the other provider, or the wipe body's credential (group 0's).
func s5NoForeignCreds(t *testing.T, calls []s5Call) {
	t.Helper()
	for _, c := range calls {
		for k, v := range c.Creds {
			if c.Provider == s5B && (v == "a-secret" || v == "fake-hetzner-token") {
				t.Errorf("%s %s got %s=%q, a credential of %s", c.Op, s5B, k, v, s5A)
			}
			if c.Provider == s5A && v == "b-secret" {
				t.Errorf("%s %s got %s=%q, a credential of %s", c.Op, s5A, k, v, s5B)
			}
		}
	}
}

type s5Fake struct{ name string }

func (p s5Fake) Name() string { return p.name }

func (p s5Fake) Wipe(_ context.Context, spec providers.WipeSpec, _ func(msg string)) (*providers.WipeResult, error) {
	s5Mu.Lock()
	hook := s5Hooks[p.name]
	s5Mu.Unlock()
	if hook != nil {
		hook()
	}
	if s5Record("wipe", p.name, spec.DeploymentID, spec.Creds.Raw, spec.Recorded) {
		return &providers.WipeResult{ProviderPurge: map[string][]string{}, Errors: []string{p.name + " destroy failed"}}, nil
	}
	return &providers.WipeResult{TofuDestroyed: true, VerifiedZeroOrphans: true, KindsRead: []string{"servers"}, ProviderPurge: map[string][]string{}}, nil
}

func (p s5Fake) ListServers(_ context.Context, depID, _ string, creds providers.ProviderCreds) ([]providers.ServerInfo, error) {
	s5Record("list", p.name, depID, creds.Raw)
	return nil, nil
}

func (s5Fake) ValidateCreds(context.Context, providers.ProviderCreds) error { return nil }

func (s5Fake) Normalize(*providers.ProvisionSpec, *cloudprofile.Profile) error { return nil }

func (p s5Fake) RegionLabel(_, cloudRegion string) string { return p.name + "-" + cloudRegion }

func (p s5Fake) TfVars(spec providers.ProvisionSpec, _ *cloudprofile.Profile) (map[string]any, error) {
	s5Record("variables", p.name, spec.DeploymentID, spec.Creds.Raw)
	return map[string]any{}, nil
}

func init() {
	providers.RegisterProvider(s5A, s5Fake{name: s5A})
	providers.RegisterProvider(s5B, s5Fake{name: s5B})
}

// s5Dep is a deployment whose region 0 is s5A's and region 1 is s5B's when
// two is true; both regions are s5A's otherwise.
func s5Dep(id string, two bool) *Deployment {
	second := s5A
	if two {
		second = s5B
	}
	req := provisioner.Request{
		SovereignFQDN:       id + ".omani.works",
		SovereignDomainMode: "byo",
		Regions: []provisioner.RegionSpec{
			{Provider: s5A, CloudRegion: "ra"},
			{Provider: second, CloudRegion: "rb"},
		},
		Credentials: map[string]string{"token": "a-secret"},
	}
	if two {
		req.Provider = s5A
		req.CredentialsByProvider = map[string]map[string]string{s5B: {"token": "b-secret"}}
	}
	return &Deployment{ID: id, Status: "failed", StartedAt: time.Now().Add(-45 * time.Minute), Request: req}
}

func s5Seed(t *testing.T, dir, state string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o750); err != nil {
		t.Fatalf("seed %s: %v", dir, err)
	}
	for name, body := range map[string]string{"terraform.tfstate": state, "tofu.auto.tfvars.json": "{}", "main.tf": "# " + filepath.Base(dir)} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			t.Fatalf("seed %s/%s: %v", dir, name, err)
		}
	}
}

func s5Wipe(t *testing.T, dep *Deployment) *Handler {
	t.Helper()
	h := NewWithPDM(silentLogger(), &fakePDM{})
	h.deployments.Store(dep.ID, dep)
	w := callWipeDeployment(h, dep.ID, "", hetznerWipeBody)
	if w.Code != 202 {
		t.Fatalf("wipe status=%d, want 202 — body=%s", w.Code, w.Body.String())
	}
	waitForWipeDone(t, dep, 60*time.Second)
	return h
}

// TestProviderGroupsWipe_ReverseOrderOwnCredentials: the last group is wiped
// first, each by its own provider with its own credentials.
func TestProviderGroupsWipe_ReverseOrderOwnCredentials(t *testing.T) {
	s5Reset()
	root := t.TempDir()
	t.Setenv("CATALYST_TOFU_WORKDIR", root)
	dep := s5Dep("dep-s5-order", true)
	s5Seed(t, filepath.Join(root, dep.ID), `{"a":1}`)
	s5Seed(t, filepath.Join(root, dep.ID+"~r1"), `{"b":1}`)
	s5Wipe(t, dep)

	wipes := s5Calls("wipe")
	if got, want := s5Providers(wipes), []string{s5B, s5A}; !reflect.DeepEqual(got, want) {
		t.Fatalf("wipe order = %v, want %v (the reverse of the apply)", got, want)
	}
	if wipes[0].Creds["token"] != "b-secret" || wipes[1].Creds["token"] != "a-secret" {
		t.Errorf("token values: %s=%q %s=%q, want b-secret and a-secret", s5B, wipes[0].Creds["token"], s5A, wipes[1].Creds["token"])
	}
	if wipes[1].Creds["hcloud_token"] != "fake-hetzner-token" {
		t.Errorf("group 0 lost the body's credential: %q", wipes[1].Creds["hcloud_token"])
	}
	for _, c := range wipes {
		if c.DepID != dep.ID {
			t.Errorf("%s wiped deployment %q, want %q", c.Provider, c.DepID, dep.ID)
		}
	}
	s5NoForeignCreds(t, wipes)
}

// TestProviderGroupsWipe_SecondGroupFails_FirstGroupUntouched: a failed wipe
// of the second group stops the wipe; the first group is never wiped and its
// state stays byte for byte, and the report lists each group.
func TestProviderGroupsWipe_SecondGroupFails_FirstGroupUntouched(t *testing.T) {
	s5Reset(s5B)
	root := t.TempDir()
	t.Setenv("CATALYST_TOFU_WORKDIR", root)
	dep := s5Dep("dep-s5-stop", true)
	aDir, bDir := filepath.Join(root, dep.ID), filepath.Join(root, dep.ID+"~r1")
	aState := `{"version":4,"resources":[{"name":"kept"}]}`
	s5Seed(t, aDir, aState)
	s5Seed(t, bDir, `{"b":1}`)
	s5Wipe(t, dep)

	if got := s5Providers(s5Calls("wipe")); !reflect.DeepEqual(got, []string{s5B}) {
		t.Fatalf("wipes = %v, want only %s: the first group must not be wiped after the second failed", got, s5B)
	}
	raw, err := os.ReadFile(filepath.Clean(filepath.Join(aDir, "terraform.tfstate")))
	if err != nil || string(raw) != aState {
		t.Fatalf("first group's state changed: %q, %v", raw, err)
	}
	if _, err := os.Stat(filepath.Join(bDir, "terraform.tfstate")); err != nil {
		t.Errorf("the failed group's state was removed: %v", err)
	}

	calls := providergroup.Calls(dep.ID, dep.Request, root, nil, providergroup.CallCredentials)
	g := providergroup.NotWiped(calls[0], calls[1])
	if g.Provider != s5A || g.Wiped || len(g.Errors) != 1 {
		t.Errorf("report of the group not wiped = %+v", g)
	}
	var two, one wipeResponse
	two.AddGroups([]providergroup.Report{g, {Provider: s5B, Errors: []string{s5B + " destroy failed"}}})
	if two.TofuDestroyed || !reflect.DeepEqual(two.Errors, []string{s5B + " destroy failed", g.Errors[0]}) {
		t.Errorf("two-group report: destroyed=%v errors=%v, want false and each group's error in wipe order", two.TofuDestroyed, two.Errors)
	}
	one.AddGroups([]providergroup.Report{{Provider: s5A, TofuDestroyed: true, VerifiedZeroOrphans: true}})
	if !one.TofuDestroyed || !one.VerifiedZeroOrphans || one.Groups != nil {
		t.Errorf("one-group report = %+v, want the group's own fields and no groups", one)
	}
}

// TestProviderGroupsWipe_FoldersGoTogether: the second group is destroyed and
// checked, the first fails. Both folders stay with their states, the repeated
// wipe runs through both groups and ends clean, and only then both are gone.
func TestProviderGroupsWipe_FoldersGoTogether(t *testing.T) {
	s5Reset(s5A)
	root := t.TempDir()
	t.Setenv("CATALYST_TOFU_WORKDIR", root)
	dep := s5Dep("dep-s5-together", true)
	dirs := []string{filepath.Join(root, dep.ID), filepath.Join(root, dep.ID+"~r1")}
	for _, dir := range dirs {
		s5Seed(t, dir, `{"of":"`+filepath.Base(dir)+`"}`)
	}
	s5Wipe(t, dep)

	report := dep.lastWipeReport
	if len(report.Groups) != 2 || report.Groups[0].TofuDestroyed || !report.Groups[1].TofuDestroyed || !report.Groups[1].VerifiedZeroOrphans || !report.RecordRetained {
		t.Fatalf("report = %+v, want the first group failed, the second destroyed and checked, the record kept", report)
	}
	for i, dir := range dirs {
		raw, err := os.ReadFile(filepath.Clean(filepath.Join(dir, "terraform.tfstate")))
		if want := `{"of":"` + filepath.Base(dir) + `"}`; err != nil || string(raw) != want {
			t.Errorf("state of group %d after the wipe that did not end = %q, %v, want %q", i, raw, err, want)
		}
		if !report.Groups[i].WorkdirRetained {
			t.Errorf("group %d: the report does not say that its folder stayed", i)
		}
	}

	s5Reset()
	s5Wipe(t, dep)
	if got := s5Providers(s5Calls("wipe")); !reflect.DeepEqual(got, []string{s5B, s5A}) {
		t.Errorf("repeated wipe ran %v, want both groups", got)
	}
	// The fixture has no cluster, so the report itself names the record sets it could not list.
	r := dep.lastWipeReport
	if !r.TofuDestroyed || !r.VerifiedZeroOrphans || r.RecordRetained || !r.LocalCleaned || len(r.Groups) != 2 {
		t.Fatalf("repeated wipe did not end clean: %+v", r)
	}
	for i, g := range r.Groups {
		if len(g.Errors) != 0 || g.WorkdirRetained {
			t.Errorf("repeated wipe, group %d: errors %v, folder retained %v, want neither", i, g.Errors, g.WorkdirRetained)
		}
	}
	for i, dir := range dirs {
		if _, err := os.Stat(dir); !os.IsNotExist(err) {
			t.Errorf("folder of group %d still stands after the clean wipe: %v", i, err)
		}
	}
}

// TestProviderGroupsJanitor_PerProvider: the probe and the destroy ask each
// provider with its own credentials; the destroy runs in reverse and stops at
// the first failure; the sweep resolves a provider's own credentials.
func TestProviderGroupsJanitor_PerProvider(t *testing.T) {
	root := t.TempDir()
	h := NewWithPDM(silentLogger(), &fakePDM{})
	dep := s5Dep("dep-s5-janitor", true)
	h.deployments.Store(dep.ID, dep)
	ctx := context.Background()

	s5Reset()
	alive, err := h.failedDeploymentInfraAlive(ctx, dep, root)
	if alive || err != nil {
		t.Fatalf("alive=%v err=%v, want false, nil", alive, err)
	}
	lists := s5Calls("list")
	if got := s5Providers(lists); !reflect.DeepEqual(got, []string{s5A, s5B}) {
		t.Fatalf("probes = %v, want each provider once", got)
	}
	if lists[0].Creds["token"] != "a-secret" || lists[1].Creds["token"] != "b-secret" {
		t.Errorf("probe tokens %q %q, want a-secret b-secret", lists[0].Creds["token"], lists[1].Creds["token"])
	}
	s5NoForeignCreds(t, lists)

	s5Reset(s5B)
	if err := h.destroyFailedDeploymentInfra(ctx, dep, root); err == nil {
		t.Fatal("destroy with a failing second group returned no error")
	}
	if got := s5Providers(s5Calls("wipe")); !reflect.DeepEqual(got, []string{s5B}) {
		t.Fatalf("destroy calls = %v, want only %s", got, s5B)
	}

	s5Reset()
	if err := h.destroyFailedDeploymentInfra(ctx, dep, root); err != nil {
		t.Fatalf("destroy: %v", err)
	}
	wipes := s5Calls("wipe")
	if got := s5Providers(wipes); !reflect.DeepEqual(got, []string{s5B, s5A}) {
		t.Fatalf("destroy order = %v, want %s then %s", got, s5B, s5A)
	}
	s5NoForeignCreds(t, wipes)

	for name, want := range map[string]string{s5A: "a-secret", s5B: "b-secret"} {
		creds, ok := h.sweepCredentials(s5Fake{name: name}, name, root)
		if !ok || creds["token"] != want {
			t.Errorf("sweepCredentials(%s) = %v, %v; want token %q", name, creds, ok, want)
		}
	}
	if providergroup.IndexOf(&dep.Request, s5B) != 1 || providergroup.IndexOf(&dep.Request, "absent") != -1 {
		t.Error("IndexOf")
	}
	if providergroup.DeploymentIDOfWorkdir(dep.ID+"~r1") != dep.ID || providergroup.DeploymentIDOfWorkdir(dep.ID) != dep.ID {
		t.Error("DeploymentIDOfWorkdir")
	}

	calls := providergroup.Calls(dep.ID, dep.Request, root, []map[string]string{{"hcloud_token": "fake-hetzner-token"}}, providergroup.CallCredentials)
	if len(calls) != 2 || calls[1].Dir != filepath.Join(root, dep.ID+"~r1") ||
		len(calls[1].Request.Regions) != 1 || calls[1].Request.Regions[0].CloudRegion != "rb" ||
		calls[1].Creds["token"] != "b-secret" || calls[1].Creds["hcloud_token"] != "" {
		t.Errorf("group 1 call = %+v", calls[1])
	}
}

// TestProviderGroupsExport_HoldsEveryGroupDir: the archive holds group 0's
// files at the top and every other group's under its directory's name.
func TestProviderGroupsExport_HoldsEveryGroupDir(t *testing.T) {
	root := t.TempDir()
	h := NewWithPDM(silentLogger(), &fakePDM{})
	dep := s5Dep("dep-s5-export", true)
	h.deployments.Store(dep.ID, dep)
	s5Seed(t, filepath.Join(root, dep.ID), `{"a":1}`)
	bDir := filepath.Join(root, dep.ID+"~r1")
	s5Seed(t, bDir, `{"b":1}`)

	archive, err := buildTofuArchive(filepath.Join(root, dep.ID))
	if err != nil {
		t.Fatalf("buildTofuArchive: %v", err)
	}
	top := len(archive)
	bOnly, err := buildTofuArchive(bDir)
	if err != nil || len(bOnly) == 0 {
		t.Fatalf("buildTofuArchive(group 1) = %d files, %v", len(bOnly), err)
	}
	if err := providergroup.AddArchives(archive, root, dep.ID, dep.Request, buildTofuArchive); err != nil {
		t.Fatalf("AddArchives: %v", err)
	}
	for rel, body := range bOnly {
		if archive[dep.ID+"~r1/"+rel] != body {
			t.Errorf("archive misses group 1's %s", rel)
		}
	}
	if len(archive) != top+len(bOnly) {
		t.Errorf("archive has %d files, want %d", len(archive), top+len(bOnly))
	}
}

// TestProviderGroupsDeliveredState_Merged: the state delivered at the
// hand-over is the merge of the groups' states.
func TestProviderGroupsDeliveredState_Merged(t *testing.T) {
	root := t.TempDir()
	dep := s5Dep("dep-s5-state", true)
	s5Seed(t, filepath.Join(root, dep.ID), `{"version":4,"resources":[{"name":"a"}],"outputs":{"network_registry":{"value":"{\"regions\":[{\"r\":\"a\"}],\"mtu\":1450}","type":"string"}}}`)
	s5Seed(t, filepath.Join(root, dep.ID+"~r1"), `{"version":4,"resources":[{"name":"b"}],"outputs":{"network_registry":{"value":"{\"regions\":[{\"r\":\"b\"}],\"mtu\":1400}","type":"string"},"extra":{"value":"x","type":"string"}}}`)

	raw, path, err := providergroup.DeliveredState(root, dep.ID, dep.Request)
	if err != nil {
		t.Fatalf("DeliveredState: %v", err)
	}
	if path != filepath.Join(root, dep.ID, "terraform.tfstate") {
		t.Errorf("path = %s", path)
	}
	var st struct {
		Resources []struct{ Name string } `json:"resources"`
		Outputs   map[string]struct {
			Value json.RawMessage `json:"value"`
		} `json:"outputs"`
	}
	if err := json.Unmarshal(raw, &st); err != nil {
		t.Fatalf("merged state: %v", err)
	}
	if len(st.Resources) != 2 || st.Resources[0].Name != "a" || st.Resources[1].Name != "b" {
		t.Errorf("resources = %+v, want a then b", st.Resources)
	}
	if _, ok := st.Outputs["extra"]; !ok {
		t.Error("an output only group 1 has is missing")
	}
	var text string
	if err := json.Unmarshal(st.Outputs["network_registry"].Value, &text); err != nil {
		t.Fatalf("network_registry value: %v", err)
	}
	var reg struct {
		Regions []struct{ R string } `json:"regions"`
		MTU     float64              `json:"mtu"`
	}
	if err := json.Unmarshal([]byte(text), &reg); err != nil {
		t.Fatalf("network_registry: %v", err)
	}
	if len(reg.Regions) != 2 || reg.Regions[0].R != "a" || reg.Regions[1].R != "b" || reg.MTU != 1400 {
		t.Errorf("network_registry = %+v, want regions a, b and mtu 1400", reg)
	}
}

// TestProviderGroupsSecondaryKubeconfig_AcrossProviders: a region of another
// provider than the primary's keeps its public address.
func TestProviderGroupsSecondaryKubeconfig_AcrossProviders(t *testing.T) {
	h := NewWithPDM(silentLogger(), &fakePDM{})
	two, one := s5Dep("dep-s5-kc2", true), s5Dep("dep-s5-kc1", false)
	h.deployments.Store(two.ID, two)
	h.deployments.Store(one.ID, one)
	if !providergroup.AcrossProviders(&two.Request, "rb-1") {
		t.Error("the region of the second provider must keep its public address")
	}
	if providergroup.AcrossProviders(&two.Request, "ra-0") || providergroup.AcrossProviders(&one.Request, "rb-1") {
		t.Error("a region of the primary's provider must not keep its public address")
	}
}

// TestProviderGroupsOneGroup_SamePathAsBase holds a deployment of one group
// to what each handler did before groups: the base resolved the credentials
// with providergroup.CallCredentials(cp, provider, body, request, root/<id>), the
// janitor with janitorWipeCredsRaw, delivered root/<id>/terraform.tfstate as
// read, archived root/<id> only, never kept a secondary region's public
// address, and wiped with one Wipe call carrying the body's credentials.
func TestProviderGroupsOneGroup_SamePathAsBase(t *testing.T) {
	s5Reset()
	root := t.TempDir()
	t.Setenv("CATALYST_TOFU_WORKDIR", root)
	dep := s5Dep("dep-s5-one", false)
	dir := filepath.Join(root, dep.ID)
	state := `{"version":4,"resources":[{"name":"a"}]}`
	s5Seed(t, dir, state)
	body := map[string]string{"hcloud_token": "fake-hetzner-token"}
	cp := s5Fake{name: s5A}

	calls := providergroup.Calls(dep.ID, dep.Request, root, []map[string]string{body}, providergroup.CallCredentials)
	baseCreds, baseErr := providergroup.CallCredentials(cp, s5A, body, dep.Request, dir)
	if len(calls) != 1 || calls[0].Dir != dir || !reflect.DeepEqual(calls[0].Request, dep.Request) ||
		!reflect.DeepEqual(calls[0].Creds, baseCreds) || (calls[0].Err == nil) != (baseErr == nil) {
		t.Fatalf("one group: %+v, base creds %v err %v", calls, baseCreds, baseErr)
	}

	h := NewWithPDM(silentLogger(), &fakePDM{})
	if got, want := janitorCalls(h.log, dep, root)[0].Creds, h.janitorWipeCredsRaw(cp, s5A, dep, root); !reflect.DeepEqual(got, want) {
		t.Errorf("janitor creds %v, base %v", got, want)
	}

	raw, path, err := providergroup.DeliveredState(root, dep.ID, dep.Request)
	if err != nil || string(raw) != state || path != filepath.Join(dir, "terraform.tfstate") {
		t.Errorf("DeliveredState = %q, %s, %v; want the file unchanged", raw, path, err)
	}

	h.deployments.Store(dep.ID, dep)
	archive, err := buildTofuArchive(dir)
	if err != nil {
		t.Fatalf("buildTofuArchive: %v", err)
	}
	n := len(archive)
	if err := providergroup.AddArchives(archive, root, dep.ID, dep.Request, buildTofuArchive); err != nil || len(archive) != n {
		t.Errorf("AddArchives added %d files, err %v; want none", len(archive)-n, err)
	}
	if providergroup.AcrossProviders(&dep.Request, "rb-1") {
		t.Error("one group: no region keeps its public address")
	}

	s5Wipe(t, dep)
	wipes := s5Calls("wipe")
	if len(wipes) != 1 || wipes[0].Provider != s5A || wipes[0].DepID != dep.ID ||
		wipes[0].Creds["hcloud_token"] != "fake-hetzner-token" || wipes[0].Creds["token"] != "a-secret" {
		t.Fatalf("one-group wipe calls = %+v", wipes)
	}
	for _, c := range s5Calls("wipe") {
		if strings.Contains(c.DepID, "~r") {
			t.Errorf("one group wiped a group directory %s", c.DepID)
		}
	}
}

// TestProviderGroupsFold_ZeroOrphansOnlyWhenEveryGroup: the folded report says
// zero orphans were verified only when every group verified them. One group
// that did not verify, though its tofu destroy ran, makes the fold false,
// whichever group it is; two groups that verified fold to true.
func TestProviderGroupsFold_ZeroOrphansOnlyWhenEveryGroup(t *testing.T) {
	verified := providergroup.Report{Provider: s5A, TofuDestroyed: true, VerifiedZeroOrphans: true}
	open := providergroup.Report{Provider: s5B, TofuDestroyed: true, VerifiedZeroOrphans: false}
	for name, groups := range map[string][]providergroup.Report{
		"group 1 not verified": {verified, open},
		"group 0 not verified": {open, verified},
	} {
		if f := providergroup.Fold(groups); f.VerifiedZeroOrphans || !f.TofuDestroyed {
			t.Errorf("%s: folded verifiedZeroOrphans=%v tofuDestroyed=%v, want false and true", name, f.VerifiedZeroOrphans, f.TofuDestroyed)
		}
	}
	if f := providergroup.Fold([]providergroup.Report{verified, verified}); !f.VerifiedZeroOrphans || !f.TofuDestroyed {
		t.Errorf("every group verified: folded verifiedZeroOrphans=%v tofuDestroyed=%v, want true and true", f.VerifiedZeroOrphans, f.TofuDestroyed)
	}
}

// TestProviderGroupsWipe_HomeGroupDrainsOnceBeforeItsWipe: the drain of the
// primary cluster (the handler reads its kubeconfig <id>.yaml) runs once, for
// group 0 only: with one group right before its one wipe, as the base did;
// with two after the second group's wipe and right before group 0's own.
func TestProviderGroupsWipe_HomeGroupDrainsOnceBeforeItsWipe(t *testing.T) {
	for name, tc := range map[string]struct {
		two  bool
		want []string
	}{
		"one group":  {false, []string{"drain home", "wipe " + s5A}},
		"two groups": {true, []string{"wipe " + s5B, "drain home", "wipe " + s5A}},
	} {
		t.Run(name, func(t *testing.T) {
			s5Reset()
			root := t.TempDir()
			t.Setenv("CATALYST_TOFU_WORKDIR", root)
			dep := s5Dep("dep-s5-drain", tc.two)
			calls := providergroup.Calls(dep.ID, dep.Request, root, []map[string]string{{"hcloud_token": "fake-hetzner-token"}}, providergroup.CallCredentials)
			in := providergroup.WipeInput{
				DeploymentID: dep.ID,
				FQDN:         dep.Request.SovereignFQDN,
				Drain:        func(context.Context) { s5Record("drain", "home", dep.ID, nil) },
			}
			providergroup.WipeAll(context.Background(), in, calls, func(string, string, string) {})

			s5Mu.Lock()
			var got []string
			for _, c := range s5Seen {
				if c.Op == "drain" || c.Op == "wipe" {
					got = append(got, c.Op+" "+c.Provider)
				}
			}
			s5Mu.Unlock()
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("calls = %v, want %v: group 0 alone drains, once, right before its own wipe", got, tc.want)
			}
		})
	}
}
