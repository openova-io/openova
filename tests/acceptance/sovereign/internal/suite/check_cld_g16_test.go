package suite

import (
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// TestCLDG16 runs the steps of CLD-G14 as CLD-G16, on AWS: the passing run, and
// one failure of each of the seven steps.
func TestCLDG16(t *testing.T) {
	all := []string{"CLD-G16.1", "CLD-G16.2", "CLD-G16.3", "CLD-G16.4", "CLD-G16.5", "CLD-G16.6", "CLD-G16.7"}
	cases := []struct {
		name   string
		change func(w *cldG14World)
		fails  string // the one step that fails, "" when every step passes
		err    string
	}{
		{name: "every step passes", change: func(*cldG14World) {}},
		{name: "the deployment has no identifier", change: func(w *cldG14World) { w.deploy.ID = "" },
			fails: "CLD-G16.1", err: "the run did not name the deployment under test (--deployment)"},
		{name: "provisioned on hetzner", change: func(w *cldG14World) { w.vars["PROVIDER"] = "hetzner" },
			fails: "CLD-G16.2", err: `PROVIDER of the ConfigMap flux-system/sovereign-variables of region region-a is "hetzner", not "aws"`},
		{name: "one node is not Ready", change: func(w *cldG14World) { w.lists["nodes"][1] = cldG14Node("n2", "False") },
			fails: "CLD-G16.3", err: "2 nodes are Ready in region region-a and 3 were requested"},
		{name: "the overlay is not Ready", change: func(w *cldG14World) {
			w.lists[cldG01Ks][0] = cldG01Kustomization("provider-pack", "False", 2, 2)
		}, fails: "CLD-G16.4", err: `region region-a: provider-pack is not Ready (Ready="False", ReasonFalse)`},
		{name: "journey J1 did not run", change: func(w *cldG14World) { w.prior = replaced(w.prior, "J1", "", nil) },
			fails: "CLD-G16.5", err: "journey J1: no step was recorded in this run"},
		{name: "journey J5 did not run", change: func(w *cldG14World) { w.prior = replaced(w.prior, "J5", "", nil) },
			fails: "CLD-G16.6", err: "journey J5: no step was recorded in this run"},
		{name: "the wipe left orphans", change: func(w *cldG14World) { w.deploy.PreviousWipeOrphans = 2 },
			fails: "CLD-G16.7", err: "the wipe of deployment dep-1 left 2 orphans"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			w := cldG14Passing()
			w.vars["PROVIDER"] = "aws"
			c.change(w)
			r := w.runAs(cldG16ID, cldG16Provider)

			ids := []string{}
			for _, s := range stepsOf(r, cldG16ID) {
				ids = append(ids, s.ID)
				want, wantErr := Pass, ""
				if s.ID == c.fails {
					want, wantErr = Fail, c.err
				}
				if s.Status != want || s.Error != wantErr {
					t.Errorf("%s is %s with the error %q; want %s with %q", s.ID, s.Status, s.Error, want, wantErr)
				}
			}
			if !slices.Equal(ids, all) {
				t.Errorf("the check recorded the steps %q; want %q", ids, all)
			}
			result := Pass
			if c.fails != "" {
				result = Fail
			}
			if len(r.run.Checks) != 1 || r.run.Checks[0].ID != cldG16ID || r.run.Checks[0].Status != result {
				t.Errorf("the check results are %+v; want one, %s %s", r.run.Checks, cldG16ID, result)
			}
		})
	}
}

// TestCLDG16Registered holds that the suite runs CLD-G16 for AWS on the live
// readers, with the type of CLD-G14.
func TestCLDG16Registered(t *testing.T) {
	c, ok := registry[cldG16ID].(cldG14Check)
	if !ok || cldG16ID != "CLD-G16" {
		t.Fatalf("the registry must hold the check CLD-G16 as a cldG14Check")
	}
	if c.id != "CLD-G16" || c.provider != "aws" {
		t.Errorf("the registered check is %s for the provider %s; want CLD-G16 for aws", c.id, c.provider)
	}
	if c.get == nil || reflect.ValueOf(c.get).Pointer() != reflect.ValueOf(kube.Region.GetList).Pointer() {
		t.Errorf("the registered check does not list with kube.Region.GetList")
	}
	if c.vars == nil || reflect.ValueOf(c.vars).Pointer() != reflect.ValueOf(sovereignVariables).Pointer() {
		t.Errorf("the registered check does not read the variables with sovereignVariables")
	}
}

// TestCLDG16Gate holds the gate row: this check runs CLD-G16, which fails until
// a one-region AWS Sovereign passes it, and the AWS pack stays unproven until
// then (ADR-0024).
func TestCLDG16Gate(t *testing.T) {
	raw, err := os.ReadFile("../../../../../docs/ledger/gates.yaml")
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(string(raw), "\n")
	start := slices.Index(lines, "- id: "+cldG16ID)
	if start < 0 {
		t.Fatalf("docs/ledger/gates.yaml has no gate %s", cldG16ID)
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
	for k, want := range map[string]string{"state": "expected-fail", "runs_in": "[cloud]", "proof": "fresh", "implementation": "tests/acceptance/sovereign/internal/suite/check_cld_g16.go", "delivered_by": "CLD-204"} {
		if fields[k] != want {
			t.Errorf("gate %s has %s %q; want %q", cldG16ID, k, fields[k], want)
		}
	}
	profile, err := os.ReadFile("../../../../../infra/providers/aws/profile.yaml")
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
		t.Errorf("infra/providers/aws/profile.yaml has the lifecycle lines %q; want [unproven] while gate %s is %s", lifecycle, cldG16ID, fields["state"])
	}
}
