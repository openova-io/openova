package suite

import (
	"context"
	"errors"
	"io"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// cldG14World is what one run of CLD-G14 reads: the regions the run
// reaches, the deployment, the bootstrap variables, the lists of the one
// region and the steps the journeys recorded before the checks.
type cldG14World struct {
	regions  []kube.Region
	deploy   *DeploymentInfo
	vars     map[string]string
	varsErr  error
	lists    map[string][]kube.Object
	listErr  map[string]error
	prior    []*Step
	readings []string
}

// cldG14Node returns a node whose condition Ready has the status ready.
func cldG14Node(name, ready string) kube.Object {
	return kube.Object{
		"metadata": map[string]any{"name": name},
		"status":   map[string]any{"conditions": []any{map[string]any{"type": "Ready", "status": ready}}},
	}
}

// cldG14Passing is a run on one Hetzner region in which every step passes:
// three of three nodes Ready, the kit Ready at its generation with the one
// release of the overlay Ready, journeys J1 and J5 passed, and the previous
// deployment wiped with no orphan.
func cldG14Passing() *cldG14World {
	return &cldG14World{
		regions: []kube.Region{{ID: "region-a"}},
		deploy: &DeploymentInfo{ID: "dep-2", NodesRequested: map[string]int{"region-a": 3},
			PreviousDeploymentID: "dep-1", PreviousWipeOrphans: 0},
		vars: map[string]string{"PROVIDER": "hetzner", "SOVEREIGN_FQDN": "t42.omani.works"},
		lists: map[string][]kube.Object{
			"nodes":  {cldG14Node("n1", "True"), cldG14Node("n2", "True"), cldG14Node("n3", "True")},
			cldG01Ks: {cldG01Kustomization("provider-pack", "True", 2, 2), cldG01Kustomization("bootstrap-kit", "True", 5, 5)},
			cldG01HR: {cldG01Release("flux-system", "bp-hcloud-ccm", nil, cldG01Overlay, "True"), cldG01Release("flux-system", "bp-cilium", nil, "bootstrap-kit", "False")},
		},
		listErr: map[string]error{},
		prior: []*Step{
			priorStep("D0", "D0.1", Pass, ""),
			priorStep("J1", "J1.1", Pass, ""), priorStep("J1", "J1.2", Pass, ""),
			priorStep("J5", "J5.1", Pass, ""),
		},
	}
}

// run runs the check against the world the way the runner does, with the
// regions of the world and no other, and returns the runner.
func (w *cldG14World) run() *runner { return w.runAs(cldG14ID, cldG14Provider) }

// runAs is run for the gate id that proves the provider.
func (w *cldG14World) runAs(id, provider string) *runner {
	c := cldG14Check{
		id: id, provider: provider,
		get: func(r kube.Region, _ context.Context, resource, namespace string, _ ...string) ([]kube.Object, error) {
			w.readings = append(w.readings, r.ID+" "+resource+" "+namespace)
			if err := w.listErr[resource]; err != nil {
				return nil, err
			}
			return w.lists[resource], nil
		},
		vars: func(_ context.Context, r kube.Region) (map[string]string, string, error) {
			w.readings = append(w.readings, r.ID+" variables")
			if w.varsErr != nil {
				return nil, "", w.varsErr
			}
			return w.vars, "ConfigMap flux-system/sovereign-variables", nil
		},
	}
	cc := &CheckContext{Regions: w.regions, Deploy: w.deploy}
	r := &runner{out: io.Discard, run: &Run{Mode: "run", Steps: w.prior}}
	m := &Manifest{Checks: []ManifestCheck{entry(id, StateExpectedFail, "cloud")}}
	r.runChecks(context.Background(), m, []Check{c}, cc, true)
	return r
}

// cldG14Steps returns the steps the check recorded.
func cldG14Steps(r *runner) []*Step { return stepsOf(r, cldG14ID) }

// stepsOf returns the steps that the check id recorded.
func stepsOf(r *runner, id string) []*Step {
	out := []*Step{}
	for _, s := range r.run.Steps {
		if s.Journey == id {
			out = append(out, s)
		}
	}
	return out
}

// TestCLDG14: from a run in which every step passes, each case changes one
// thing. want lists the recorded steps as "<id> <status>", and errs the
// error of every failed step in order: a value that was not given or cannot
// be read fails its step, never passes it.
func TestCLDG14(t *testing.T) {
	all := []string{"CLD-G14.1 PASS", "CLD-G14.2 PASS", "CLD-G14.3 PASS", "CLD-G14.4 PASS", "CLD-G14.5 PASS", "CLD-G14.6 PASS", "CLD-G14.7 PASS"}
	with := func(id, status string) []string {
		out := slices.Clone(all)
		for i, s := range out {
			if strings.HasPrefix(s, id+" ") {
				out[i] = id + " " + status
			}
		}
		return out
	}
	oneRegionNotJudged := []string{"CLD-G14.1 FAIL", "CLD-G14.5 PASS", "CLD-G14.6 PASS", "CLD-G14.7 PASS"}
	cases := []struct {
		name   string
		change func(w *cldG14World)
		// runs is how many times the case is run, once when it is 0: a
		// result an unsorted map would order differently is asked for
		// more than once, so that an order the check does not fix shows.
		runs int
		want []string
		errs []string
	}{
		{name: "every step passes", change: func(*cldG14World) {}, want: all, errs: []string{}},
		{name: "no deployment", change: func(w *cldG14World) { w.deploy = nil },
			want: []string{"CLD-G14.1 FAIL", "CLD-G14.2 PASS", "CLD-G14.3 FAIL", "CLD-G14.4 PASS", "CLD-G14.5 PASS", "CLD-G14.6 PASS", "CLD-G14.7 FAIL"},
			errs: []string{"the run did not name the deployment under test (--deployment)",
				"the run did not say how many nodes region region-a was asked for (--nodes-requested)",
				"the run did not name the previous deployment (--previous-deployment-id)"}},
		{name: "no deployment and two regions", change: func(w *cldG14World) {
			w.deploy = nil
			w.regions = append(w.regions, kube.Region{ID: "region-b"})
		}, want: []string{"CLD-G14.1 FAIL", "CLD-G14.5 PASS", "CLD-G14.6 PASS", "CLD-G14.7 FAIL"},
			errs: []string{"the run did not name the deployment under test (--deployment)",
				"the run did not name the previous deployment (--previous-deployment-id)"}},
		{name: "the deployment has no identifier", change: func(w *cldG14World) { w.deploy.ID = "" },
			want: with("CLD-G14.1", Fail), errs: []string{"the run did not name the deployment under test (--deployment)"}},
		{name: "no region", change: func(w *cldG14World) { w.regions = nil },
			want: oneRegionNotJudged, errs: []string{"the run reaches 0 regions []; a single-region life cycle reaches exactly one"}},
		{name: "two regions", change: func(w *cldG14World) { w.regions = append(w.regions, kube.Region{ID: "region-b"}) },
			want: oneRegionNotJudged, errs: []string{"the run reaches 2 regions [region-a region-b]; a single-region life cycle reaches exactly one"}},
		{name: "provisioned on huawei", change: func(w *cldG14World) { w.vars["PROVIDER"] = "huawei" },
			want: with("CLD-G14.2", Fail), errs: []string{`PROVIDER of the ConfigMap flux-system/sovereign-variables of region region-a is "huawei", not "hetzner"`}},
		{name: "no PROVIDER", change: func(w *cldG14World) { delete(w.vars, "PROVIDER") },
			want: with("CLD-G14.2", Fail), errs: []string{`PROVIDER of the ConfigMap flux-system/sovereign-variables of region region-a is "", not "hetzner"`}},
		{name: "the variables cannot be read", change: func(w *cldG14World) { w.varsErr = errors.New("configmaps is forbidden") },
			want: with("CLD-G14.2", Fail), errs: []string{"configmaps is forbidden"}},
		{name: "the nodes requested were not given", change: func(w *cldG14World) { w.deploy.NodesRequested = nil },
			want: with("CLD-G14.3", Fail), errs: []string{"the run did not say how many nodes region region-a was asked for (--nodes-requested)"}},
		{name: "nodes were requested for another region only", change: func(w *cldG14World) { w.deploy.NodesRequested = map[string]int{"region-b": 3} },
			want: with("CLD-G14.3", Fail), errs: []string{"the run did not say how many nodes region region-a was asked for (--nodes-requested)"}},
		{name: "the deployment asked for a second region", change: func(w *cldG14World) { w.deploy.NodesRequested["region-b"] = 3 },
			want: with("CLD-G14.3", Fail), errs: []string{"the deployment also asked for the regions [region-b], so it is not a single-region deployment"}},
		{name: "three regions were asked for out of order", change: func(w *cldG14World) {
			w.deploy.NodesRequested = map[string]int{"region-a": 3, "region-c": 3, "region-b": 3}
		}, runs: 16, want: with("CLD-G14.3", Fail), errs: []string{"the deployment also asked for the regions [region-b region-c], so it is not a single-region deployment"}},
		{name: "a second region was asked for and one node is not Ready", change: func(w *cldG14World) {
			w.deploy.NodesRequested["region-b"] = 3
			w.lists["nodes"][0] = cldG14Node("n1", "Unknown")
		}, want: with("CLD-G14.3", Fail), errs: []string{"the deployment also asked for the regions [region-b], so it is not a single-region deployment; 2 nodes are Ready in region region-a and 3 were requested"}},
		{name: "one node is not Ready", change: func(w *cldG14World) { w.lists["nodes"][1] = cldG14Node("n2", "False") },
			want: with("CLD-G14.3", Fail), errs: []string{"2 nodes are Ready in region region-a and 3 were requested"}},
		{name: "one node more than requested", change: func(w *cldG14World) { w.lists["nodes"] = append(w.lists["nodes"], cldG14Node("n4", "True")) },
			want: with("CLD-G14.3", Fail), errs: []string{"4 nodes are Ready in region region-a and 3 were requested"}},
		{name: "no node", change: func(w *cldG14World) { w.lists["nodes"] = nil },
			want: with("CLD-G14.3", Fail), errs: []string{"0 nodes are Ready in region region-a and 3 were requested"}},
		{name: "the nodes cannot be listed", change: func(w *cldG14World) { w.listErr["nodes"] = errors.New("nodes is forbidden") },
			want: with("CLD-G14.3", Fail), errs: []string{"nodes is forbidden"}},
		{name: "provider-pack is not Ready", change: func(w *cldG14World) {
			w.lists[cldG01Ks][0] = cldG01Kustomization("provider-pack", "False", 2, 2)
		}, want: with("CLD-G14.4", Fail), errs: []string{`region region-a: provider-pack is not Ready (Ready="False", ReasonFalse)`}},
		{name: "bootstrap-kit has not applied its generation", change: func(w *cldG14World) {
			w.lists[cldG01Ks][1] = cldG01Kustomization("bootstrap-kit", "True", 6, 5)
		}, want: with("CLD-G14.4", Fail), errs: []string{"region region-a: bootstrap-kit has not applied its generation 6 (observed 5)"}},
		{name: "no Kustomization bootstrap-kit", change: func(w *cldG14World) { w.lists[cldG01Ks] = w.lists[cldG01Ks][:1] },
			want: with("CLD-G14.4", Fail), errs: []string{"region region-a: no Kustomization flux-system/bootstrap-kit"}},
		{name: "a release of the overlay is not Ready", change: func(w *cldG14World) {
			w.lists[cldG01HR][0] = cldG01Release("flux-system", "bp-hcloud-ccm", nil, cldG01Overlay, "False")
		}, want: with("CLD-G14.4", Fail), errs: []string{`region region-a: the release bp-hcloud-ccm that provider-pack applied is not Ready (Ready="False", ReasonFalse)`}},
		{name: "provider-pack applied no release", change: func(w *cldG14World) { w.lists[cldG01HR] = w.lists[cldG01HR][1:] },
			want: with("CLD-G14.4", Fail), errs: []string{"region region-a: provider-pack applied no release"}},
		{name: "the Kustomizations cannot be listed", change: func(w *cldG14World) { w.listErr[cldG01Ks] = errors.New("kustomizations is forbidden") },
			want: with("CLD-G14.4", Fail), errs: []string{"kustomizations is forbidden"}},
		{name: "the HelmReleases cannot be listed", change: func(w *cldG14World) { w.listErr[cldG01HR] = errors.New("helmreleases is forbidden") },
			want: with("CLD-G14.4", Fail), errs: []string{"helmreleases is forbidden"}},
		{name: "journey J1 recorded no step", change: func(w *cldG14World) { w.prior = replaced(w.prior, "J1", "", nil) },
			want: with("CLD-G14.5", Fail), errs: []string{"journey J1: no step was recorded in this run"}},
		{name: "a step of journey J1 failed", change: func(w *cldG14World) {
			w.prior = replaced(w.prior, "J1", "J1.2", priorStep("J1", "J1.2", Fail, "the release is not Ready"))
		}, want: with("CLD-G14.5", Fail), errs: []string{"journey J1: step J1.2 is FAIL: the release is not Ready"}},
		{name: "journey J5 recorded no step", change: func(w *cldG14World) { w.prior = replaced(w.prior, "J5", "", nil) },
			want: with("CLD-G14.6", Fail), errs: []string{"journey J5: no step was recorded in this run"}},
		{name: "journey J5 was not run", change: func(w *cldG14World) {
			w.prior = replaced(w.prior, "J5", "J5.1", priorStep("J5", "-", Skip, "no Application was created"))
		}, want: with("CLD-G14.6", Fail), errs: []string{"journey J5: step - is SKIP: no Application was created"}},
		{name: "the previous deployment was not named", change: func(w *cldG14World) { w.deploy.PreviousDeploymentID, w.deploy.PreviousWipeOrphans = "", -1 },
			want: with("CLD-G14.7", Fail), errs: []string{"the run did not name the previous deployment (--previous-deployment-id)"}},
		{name: "the orphans were not counted", change: func(w *cldG14World) { w.deploy.PreviousWipeOrphans = -1 },
			want: with("CLD-G14.7", Fail), errs: []string{"the run did not say how many orphans the wipe of deployment dep-1 left (--previous-wipe-orphans)"}},
		{name: "the previous deployment is the one under test", change: func(w *cldG14World) { w.deploy.PreviousDeploymentID = "dep-2" },
			want: with("CLD-G14.7", Fail), errs: []string{"the previous deployment dep-2 is the deployment under test"}},
		{name: "the wipe left orphans", change: func(w *cldG14World) { w.deploy.PreviousWipeOrphans = 2 },
			want: with("CLD-G14.7", Fail), errs: []string{"the wipe of deployment dep-1 left 2 orphans"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			for run := 0; run < max(tc.runs, 1) && !t.Failed(); run++ {
				w := cldG14Passing()
				tc.change(w)
				r := w.run()
				got, errs := []string{}, []string{}
				for _, s := range cldG14Steps(r) {
					got = append(got, s.ID+" "+s.Status)
					if s.Status == Fail {
						errs = append(errs, s.Error)
					}
				}
				if !slices.Equal(got, tc.want) {
					t.Errorf("run %d: steps %q; want %q", run+1, got, tc.want)
				}
				if !slices.Equal(errs, tc.errs) {
					t.Errorf("run %d: errors %q; want %q", run+1, errs, tc.errs)
				}
				wantStatus := Pass
				if len(tc.errs) > 0 {
					wantStatus = Fail
				}
				if len(r.run.Checks) != 1 || r.run.Checks[0].ID != cldG14ID || r.run.Checks[0].Status != wantStatus {
					t.Errorf("run %d: check results %+v; want one %s %s", run+1, r.run.Checks, cldG14ID, wantStatus)
				}
				if len(w.regions) != 1 && len(w.readings) != 0 {
					t.Errorf("run %d: with %d regions the check read %q; want no reading", run+1, len(w.regions), w.readings)
				}
			}
		})
	}
}

// TestCLDG14Evidence: the passing run records what it read in each step,
// and reads the variables, the nodes, the Kustomizations and the
// HelmReleases of flux-system of the one region.
func TestCLDG14Evidence(t *testing.T) {
	w := cldG14Passing()
	steps := cldG14Steps(w.run())
	want := []Evidence{
		{"regions": []string{"region-a"}, "deployment_id": "dep-2"},
		{"source": "ConfigMap flux-system/sovereign-variables", "provider": "hetzner"},
		{"nodes": 3, "ready": 3, "not_ready": []string{}, "requested": 3},
		{"kustomizations": map[string]string{
			"provider-pack": "Ready=True generation 2 observed 2 revision main@sha1:abc",
			"bootstrap-kit": "Ready=True generation 5 observed 5 revision main@sha1:abc",
		}, "releases_of_the_overlay": []string{"bp-hcloud-ccm Ready=True"}},
		{"journey": "J1", "steps": 2, "not_passed": []string{}},
		{"journey": "J5", "steps": 1, "not_passed": []string{}},
		{"deployment_id": "dep-2", "previous_deployment_id": "dep-1", "previous_wipe_orphans": 0},
	}
	if len(steps) != len(want) {
		t.Fatalf("%d steps; want %d", len(steps), len(want))
	}
	for i, s := range steps {
		if !reflect.DeepEqual(s.Evidence, want[i]) {
			t.Errorf("step %s evidence %v; want %v", s.ID, s.Evidence, want[i])
		}
	}
	reads := []string{"region-a variables", "region-a nodes ", "region-a " + cldG01Ks + " flux-system", "region-a " + cldG01HR + " flux-system"}
	if !slices.Equal(w.readings, reads) {
		t.Errorf("readings %q; want %q", w.readings, reads)
	}
}

// TestCLDG14Registered: the registry holds the check, reading the cluster
// with kube.Region.GetList and the variables with sovereignVariables.
func TestCLDG14Registered(t *testing.T) {
	c, ok := registry[cldG14ID].(cldG14Check)
	if !ok || cldG14ID != "CLD-G14" {
		t.Fatalf("the registry must hold the check CLD-G14")
	}
	if c.get == nil || reflect.ValueOf(c.get).Pointer() != reflect.ValueOf(kube.Region.GetList).Pointer() {
		t.Errorf("the registered check does not list with kube.Region.GetList")
	}
	if c.vars == nil || reflect.ValueOf(c.vars).Pointer() != reflect.ValueOf(sovereignVariables).Pointer() {
		t.Errorf("the registered check does not read the variables with sovereignVariables")
	}
}

// TestCLDG14Gate holds the gate row: CLD-182 delivers CLD-G14, run by this
// check; it fails until a single-region Hetzner Sovereign passes it. It also
// holds the Hetzner pack unproven: the pack is proven only by a record of
// this check (ADR-0024), so it moves to proven in the same change that makes
// CLD-G14 required, and not before.
func TestCLDG14Gate(t *testing.T) {
	raw, err := os.ReadFile("../../../../../docs/ledger/gates.yaml")
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(string(raw), "\n")
	start := slices.Index(lines, "- id: "+cldG14ID)
	if start < 0 {
		t.Fatalf("docs/ledger/gates.yaml has no gate %s", cldG14ID)
	}
	fields := map[string]string{}
	for _, l := range lines[start+1:] {
		if !strings.HasPrefix(l, "  ") {
			break
		}
		if k, v, ok := strings.Cut(strings.TrimSpace(l), ": "); ok {
			fields[k] = v
		}
	}
	for k, want := range map[string]string{"state": "expected-fail", "runs_in": "[cloud]", "proof": "fresh", "implementation": "tests/acceptance/sovereign/internal/suite/check_cld_g14.go", "delivered_by": "CLD-182"} {
		if fields[k] != want {
			t.Errorf("gate %s has %s %q; want %q", cldG14ID, k, fields[k], want)
		}
	}
	profile, err := os.ReadFile("../../../../../infra/providers/hetzner/profile.yaml")
	if err != nil {
		t.Fatal(err)
	}
	lifecycle := []string{}
	for _, l := range strings.Split(string(profile), "\n") {
		if v, ok := strings.CutPrefix(l, "  lifecycle: "); ok {
			lifecycle = append(lifecycle, v)
		}
	}
	if !slices.Equal(lifecycle, []string{"unproven"}) {
		t.Errorf("infra/providers/hetzner/profile.yaml has the lifecycle lines %q; want [unproven] while gate %s is %s", lifecycle, cldG14ID, fields["state"])
	}
}
