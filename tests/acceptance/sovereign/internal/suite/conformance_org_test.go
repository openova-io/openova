package suite

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// conformanceInner is a check that only says that it ran.
type conformanceInner struct {
	id  string
	ran *int
}

func (c conformanceInner) ID() string { return c.id }
func (c conformanceInner) Run(_ context.Context, _ *CheckContext, rec StepRecorder) error {
	*c.ran++
	rec.Step(c.id+".1", "the check itself", func(Evidence) error { return nil })
	return nil
}

// conformanceSteps records the steps and their errors.
type conformanceSteps struct {
	ids  []string
	errs []string
	ev   []Evidence
}

func (s *conformanceSteps) Step(id, _ string, fn func(Evidence) error) {
	ev := Evidence{}
	err := fn(ev)
	s.ids, s.ev = append(s.ids, id), append(s.ev, ev)
	if err != nil {
		s.errs = append(s.errs, err.Error())
	}
}
func (s *conformanceSteps) Skip(id, _, _ string) { s.ids = append(s.ids, id+" skipped") }

// conformanceKubectl is a kubectl that answers the first read with first and
// every later one with then.
func conformanceKubectl(t *testing.T, first, then string) string {
	t.Helper()
	dir := t.TempDir()
	for name, body := range map[string]string{"first": first, "then": then} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	script := "#!/bin/sh\necho \"$*\" >> " + dir + "/args\nif [ -f " + dir + "/read ]; then cat " + dir + "/then; else touch " + dir + "/read; cat " + dir + "/first; fi\n"
	path := filepath.Join(dir, "kubectl")
	if err := os.WriteFile(path, []byte(script), 0o700); err != nil { //nolint:gosec // G306: the test's own program must be executable
		t.Fatal(err)
	}
	return path
}

func conformanceObject(status, reason, message string) string {
	return `{"status":{"conditions":[{"type":"Ready","status":"True"},{"type":"AgentRuntimeReady","status":"` + status + `","reason":"` + reason + `","message":"` + message + `"}]}}`
}

const (
	conformanceDone    = `200 {"items":[{"org_tenant_id":"id-9","subdomain":"conformance","state":"done"}]}`
	conformanceCreated = `POST /api/v1/organizations {"admin_email":"conformance@acceptance.invalid","kind":"internal","plan_slug":"m","subdomain":"conformance"}`
)

// conformanceRun runs check id with the Organization in front of it.
func conformanceRun(t *testing.T, id, kubectl string, answers map[string][]string) (rec *conformanceSteps, ran int, calls, bodies string) {
	t.Helper()
	saved := conformanceRuntime
	conformanceRuntime = 2 * time.Second
	defer func() { conformanceRuntime = saved }()
	rec = &conformanceSteps{}
	calls, bodies, err := fixtureRun(t, answers, func(ctx context.Context, cc *CheckContext) error {
		cc.Regions = []kube.Region{{ID: "r-a", Kubectl: kubectl}}
		return withConformanceOrganization([]Check{conformanceInner{id: id, ran: &ran}})[0].Run(ctx, cc, rec)
	})
	if err != nil {
		t.Fatal(err)
	}
	return rec, ran, calls, bodies
}

// A new installation has no Organization conformance: it is created through
// the console API, and the check runs when its agent runtime is Ready.
func TestConformanceOrg_IsMadeBeforeTheCheck(t *testing.T) {
	kubectl := conformanceKubectl(t, conformanceObject("False", "NotReady", "installing"), conformanceObject("True", "ReleaseReady", "installed"))
	rec, ran, calls, bodies := conformanceRun(t, aipG08ID, kubectl, map[string][]string{
		fixtureList:                      {`200 {"items":[]}`},
		"POST /api/v1/organizations":     {`202 {"org_tenant_id":"id-9","subdomain":"conformance","state":"pending"}`},
		"GET /api/v1/organizations/id-9": {`200 {"state":"vcluster-created"}`, `200 {"state":"done"}`},
	})
	fixtureWant(t, "bodies", bodies, conformanceCreated)
	fixtureWant(t, "calls", calls, "GET /api/v1/organizations, POST /api/v1/organizations, GET /api/v1/organizations/id-9, GET /api/v1/organizations/id-9")
	fixtureWant(t, "steps", strings.Join(rec.ids, " "), "AIP-G08.0 AIP-G08.1")
	if ran != 1 || len(rec.errs) != 0 {
		t.Fatalf("the check ran %d times, errors %v", ran, rec.errs)
	}
	if got := rec.ev[0]["agent_runtime"]; got != "AgentRuntimeReady=True ReleaseReady: installed" {
		t.Errorf("evidence agent_runtime = %v", got)
	}
}

// An Organization that is there costs one read, and a check that needs no
// agent runtime does not wait for one.
func TestConformanceOrg_AnExistingOneIsUsed(t *testing.T) {
	_, ran, calls, _ := conformanceRun(t, aipG04ID, "/nonexistent/kubectl", map[string][]string{fixtureList: {conformanceDone}})
	fixtureWant(t, "calls", calls, fixtureList)
	if ran != 1 {
		t.Errorf("the check ran %d times, want 1", ran)
	}
}

// Without the Organization, or without its runtime, the check does not run and
// the step carries the cause.
func TestConformanceOrg_StopsTheCheck(t *testing.T) {
	rec, ran, _, _ := conformanceRun(t, aipG08ID, "/nonexistent/kubectl", map[string][]string{
		fixtureList: {`200 {"items":[]}`}, "POST /api/v1/organizations": {`503 {"error":"org-pool-empty"}`}})
	if ran != 0 || len(rec.errs) != 1 || !strings.Contains(rec.errs[0], "POST /api/v1/organizations conformance: HTTP 503") {
		t.Errorf("ran %d, errors %v", ran, rec.errs)
	}
	for want, object := range map[string]string{
		"AgentRuntimeReady=False AgentPlatformAbsent: no platform":     conformanceObject("False", "AgentPlatformAbsent", "no platform"),
		"the Organization's object has no condition AgentRuntimeReady": `{"status":{"conditions":[{"type":"Ready","status":"True"}]}}`,
	} {
		rec, ran, _, _ := conformanceRun(t, aipG22ID, conformanceKubectl(t, object, object), map[string][]string{fixtureList: {conformanceDone}})
		if ran != 0 || len(rec.errs) != 1 || !strings.Contains(rec.errs[0], want) {
			t.Errorf("ran %d, errors %v, want %q", ran, rec.errs, want)
		}
	}
}

// The run of the checks makes the Organization in the cloud: without a console
// session its step fails and the check does not run. Elsewhere the check runs
// as it is.
func TestConformanceOrg_ARunInTheCloudMakesItFirst(t *testing.T) {
	for _, id := range []string{aipG04ID, aipG08ID} {
		for in, want := range map[RunIn]int{RunInCloud: 0, RunInSelf: 1} {
			ran := 0
			r := &runner{out: io.Discard, run: &Run{Mode: "run"}}
			cc := &CheckContext{RunIn: in}
			r.runChecks(context.Background(), &Manifest{Checks: []ManifestCheck{entry(id, StateRequired, "cloud")}},
				[]Check{conformanceInner{id: id, ran: &ran}}, cc, true)
			if ran != want || len(r.run.Steps) != 1 {
				t.Fatalf("%s in %s: the check ran %d times, want %d; %d steps", id, in, ran, want, len(r.run.Steps))
			}
			first := r.run.Steps[0].Name
			if made := strings.Contains(first, "the Organization "+aipG07Org+" exists"); made != (in == RunInCloud) {
				t.Errorf("%s in %s: the first step is %q", id, in, first)
			}
		}
	}
}

// Only the checks that need the Organization make it, in their old order.
func TestConformanceOrg_OnlyWhereItIsNeeded(t *testing.T) {
	var all []Check
	for _, id := range []string{"FND-G02", aipG04ID, aipG08ID, aipG09ID, aipG11ID, aipG22ID, "NET-G06"} {
		all = append(all, conformanceInner{id: id, ran: new(int)})
	}
	var ids, made []string
	for _, c := range withConformanceOrganization(all) {
		ids = append(ids, c.ID())
		if _, ok := c.(conformanceCheck); ok {
			made = append(made, c.ID())
		}
	}
	if want := []string{"FND-G02", aipG04ID, aipG08ID, aipG09ID, aipG11ID, aipG22ID, "NET-G06"}; !slices.Equal(ids, want) {
		t.Errorf("order %v, want %v", ids, want)
	}
	if want := []string{aipG04ID, aipG08ID, aipG09ID, aipG11ID, aipG22ID}; !slices.Equal(made, want) {
		t.Errorf("made for %v, want %v", made, want)
	}
}

// The Organization stays: the name of a removed agent space is never given out
// again, so the helper of the test Organizations does not remove it.
func TestConformanceOrg_IsNeverRemoved(t *testing.T) {
	calls, _, err := fixtureRun(t, nil, func(ctx context.Context, cc *CheckContext) error {
		return RemoveOrganization(ctx, cc, aipG07Org)
	})
	fixtureFails(t, err, `the slug "conformance" is not a slug of the gate`)
	fixtureWant(t, "calls", calls, "")
	fixtureFails(t, ensureConformanceOrganization(context.Background(), &CheckContext{}), "the run has no console session")
}
