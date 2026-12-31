package suite

import (
	"context"
	"io"
	"reflect"
	"slices"
	"testing"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// cldG20Passing is a run on one Huawei region in which every step passes: the
// world of CLD-G14 with the provider and the two releases of the Huawei
// overlay, and with the step of J1 that asks whether the Application answers.
func cldG20Passing() *cldG14World {
	w := cldG14Passing()
	w.vars["PROVIDER"] = "huawei"
	w.lists[cldG01HR] = []kube.Object{
		cldG01Release("flux-system", "bp-huawei-evs-csi", nil, cldG01Overlay, "True"),
		cldG01Release("flux-system", "bp-huawei-cloud-controller", nil, cldG01Overlay, "True"),
	}
	w.prior = append(w.prior, priorStep("J1", "J1.6", Pass, ""))
	return w
}

// TestCLDG20: the good record passes, and each record in which one step of the
// life cycle failed fails that step and no other. A record of another cloud or
// of two regions is refused.
func TestCLDG20(t *testing.T) {
	all := []string{"CLD-G20.1", "CLD-G20.2", "CLD-G20.3", "CLD-G20.4", "CLD-G20.5", "CLD-G20.6", "CLD-G20.7"}
	cases := []struct {
		name   string
		change func(w *cldG14World)
		steps  []string // the recorded steps, nil for all seven
		fails  string   // the one step that fails, "" when every step passes
		err    string
	}{
		{name: "every step passes", change: func(*cldG14World) {}},
		{name: "the deployment has no identifier", change: func(w *cldG14World) { w.deploy.ID = "" },
			fails: "CLD-G20.1", err: "the run did not name the deployment under test (--deployment)"},
		{name: "the run reaches two regions", change: func(w *cldG14World) { w.regions = append(w.regions, kube.Region{ID: "region-b"}) },
			steps: []string{"CLD-G20.1", "CLD-G20.5", "CLD-G20.6", "CLD-G20.7"},
			fails: "CLD-G20.1", err: "the run reaches 2 regions [region-a region-b]; a single-region life cycle reaches exactly one"},
		{name: "provisioned on hetzner", change: func(w *cldG14World) { w.vars["PROVIDER"] = "hetzner" },
			fails: "CLD-G20.2", err: `PROVIDER of the ConfigMap flux-system/sovereign-variables of region region-a is "hetzner", not "huawei"`},
		{name: "provisioned on aws", change: func(w *cldG14World) { w.vars["PROVIDER"] = "aws" },
			fails: "CLD-G20.2", err: `PROVIDER of the ConfigMap flux-system/sovereign-variables of region region-a is "aws", not "huawei"`},
		{name: "a second region was requested", change: func(w *cldG14World) { w.deploy.NodesRequested["region-b"] = 3 },
			fails: "CLD-G20.3", err: "the deployment also asked for the regions [region-b], so it is not a single-region deployment"},
		{name: "one node is not Ready", change: func(w *cldG14World) { w.lists["nodes"][1] = cldG14Node("n2", "False") },
			fails: "CLD-G20.3", err: "2 nodes are Ready in region region-a and 3 were requested"},
		{name: "the kit is not Ready", change: func(w *cldG14World) {
			w.lists[cldG01Ks][1] = cldG01Kustomization("bootstrap-kit", "False", 5, 5)
		}, fails: "CLD-G20.4", err: `region region-a: bootstrap-kit is not Ready (Ready="False", ReasonFalse)`},
		{name: "a release of the overlay is not Ready", change: func(w *cldG14World) {
			w.lists[cldG01HR][1] = cldG01Release("flux-system", "bp-huawei-cloud-controller", nil, cldG01Overlay, "False")
		}, fails: "CLD-G20.4", err: `region region-a: the release bp-huawei-cloud-controller that provider-pack applied is not Ready (Ready="False", ReasonFalse)`},
		{name: "the Application does not answer", change: func(w *cldG14World) {
			w.prior[len(w.prior)-1] = priorStep("J1", "J1.6", Fail, "HTTP 503")
		}, fails: "CLD-G20.5", err: "journey J1: step J1.6 is FAIL: HTTP 503"},
		{name: "journey J5 did not run", change: func(w *cldG14World) { w.prior = replaced(w.prior, "J5", "", nil) },
			fails: "CLD-G20.6", err: "journey J5: no step was recorded in this run"},
		{name: "the wipe left orphans", change: func(w *cldG14World) { w.deploy.PreviousWipeOrphans = 2 },
			fails: "CLD-G20.7", err: "the wipe of deployment dep-1 left 2 orphans"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			w := cldG20Passing()
			c.change(w)
			r := w.runAs(cldG20ID, cldG20Provider)

			ids := []string{}
			for _, s := range stepsOf(r, cldG20ID) {
				ids = append(ids, s.ID)
				want, wantErr := Pass, ""
				if s.ID == c.fails {
					want, wantErr = Fail, c.err
				}
				if s.Status != want || s.Error != wantErr {
					t.Errorf("%s is %s with the error %q; want %s with %q", s.ID, s.Status, s.Error, want, wantErr)
				}
			}
			steps := c.steps
			if steps == nil {
				steps = all
			}
			if !slices.Equal(ids, steps) {
				t.Errorf("the check recorded the steps %q; want %q", ids, steps)
			}
			result := Pass
			if c.fails != "" {
				result = Fail
			}
			if len(r.run.Checks) != 1 || r.run.Checks[0].ID != cldG20ID || r.run.Checks[0].Status != result {
				t.Errorf("the check results are %+v; want one, %s %s", r.run.Checks, cldG20ID, result)
			}
		})
	}
}

// TestCLDG20Registered holds that the suite runs CLD-G20 for Huawei on the live
// readers, with the type of CLD-G14.
func TestCLDG20Registered(t *testing.T) {
	c, ok := registry[cldG20ID].(cldG14Check)
	if !ok || c.id != "CLD-G20" || c.provider != "huawei" {
		t.Fatalf("the registry holds %+v; want the cldG14Check CLD-G20 for huawei", registry[cldG20ID])
	}
	if c.get == nil || reflect.ValueOf(c.get).Pointer() != reflect.ValueOf(kube.Region.GetList).Pointer() {
		t.Errorf("the registered check does not list with kube.Region.GetList")
	}
	if c.vars == nil || reflect.ValueOf(c.vars).Pointer() != reflect.ValueOf(sovereignVariables).Pointer() {
		t.Errorf("the registered check does not read the variables with sovereignVariables")
	}
}

// TestCLDG20NotOnAPair: a run that does not declare one region, as every run on
// a pair of regions, records the check as not run and never as passed.
func TestCLDG20NotOnAPair(t *testing.T) {
	e := entry(cldG20ID, StateExpectedFail, "cloud")
	e.Needs = []string{"single-region"} // the needs value of the gate row
	r := &runner{out: io.Discard, run: &Run{Mode: "run"}}
	cc := &CheckContext{Regions: []kube.Region{{ID: "region-a"}, {ID: "region-b"}}, Caps: map[string]bool{"multi-region": true}}
	r.runChecks(context.Background(), &Manifest{Checks: []ManifestCheck{e}}, []Check{registry[cldG20ID]}, cc, true)
	if len(r.run.Checks) != 1 || r.run.Checks[0].ID != cldG20ID || r.run.Checks[0].Status != Skip {
		t.Errorf("the check results are %+v; want one, %s %s", r.run.Checks, cldG20ID, Skip)
	}
}
