package suite

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

const (
	confListed  = `200 {"items":[{"org_tenant_id":"id-c","subdomain":"conformance","state":"done"}]}`
	confEmpty   = `200 {"items":[]}`
	confEnvs    = "GET /api/v1/refs/organizations/conformance/environments"
	confApp     = "GET /api/v1/sovereigns/dep-1/applications/agents-service-management?namespace=conformance"
	confReady   = `200 {"name":"agents-service-management","conditions":[{"type":"Ready","status":"True"}]}`
	confRuntime = `get organizations.orgs.openova.io conformance -o jsonpath={range .status.conditions[?(@.type=="AgentRuntimeReady")]}{.status}|{.reason}|{.message}{end}`
)

// confRun prepares the Organization conformance against the console's answers
// and what kubectl says, per command line in turn (the last one repeats). A
// command line without an answer is an error.
func confRun(t *testing.T, answers, objects map[string][]string) (calls, bodies string, run *Run) {
	t.Helper()
	run = &Run{Mode: "run"}
	f := conformanceFixture{runtime: 50 * time.Millisecond, agents: 50 * time.Millisecond, every: time.Millisecond,
		kubectl: func(r kube.Region, _ context.Context, _ io.Reader, args ...string) ([]byte, error) {
			line := strings.Join(args, " ")
			q := objects[line]
			if r.ID != "r-a" || len(q) == 0 {
				return nil, errors.New("NotFound: " + line)
			}
			if len(q) > 1 {
				objects[line] = q[1:]
			}
			return []byte(q[0]), nil
		}}
	calls, bodies, _ = fixtureRun(t, answers, func(ctx context.Context, cc *CheckContext) error {
		f.run(ctx, cc, checkRecorder{r: &runner{out: io.Discard, run: run}, id: conformanceJourney})
		return nil
	})
	return calls, bodies, run
}

func confObjects(runtime ...string) map[string][]string {
	o := map[string][]string{confRuntime: runtime}
	for _, agent := range []string{"conformance-probe", "correlator", "investigator", "scribe"} {
		o["-n conformance get agents.api.kagent.dev "+agent+" -o "+g11Ready] = []string{"False|Reconciling|starts", "True|Ready|runs"}
	}
	return o
}

func confFailed(t *testing.T, run *Run, id, want string) {
	t.Helper()
	last := run.Steps[len(run.Steps)-1]
	if last.ID != id || last.Status != Fail || !strings.Contains(last.Error, want) {
		t.Errorf("the last step is %s %s %q; want %s FAIL with %q", last.ID, last.Status, last.Error, id, want)
	}
}

func TestConformanceIsPreparedOnceAndKept(t *testing.T) {
	// A fresh installation: the Organization, its runtime and its agents come.
	calls, bodies, run := confRun(t, map[string][]string{fixtureList: {confEmpty},
		"POST /api/v1/organizations":     {`202 {"org_tenant_id":"id-c","subdomain":"conformance","state":"pending"}`},
		"GET /api/v1/organizations/id-c": {`200 {"state":"done"}`},
		confEnvs:                         {`200 {"environments":[{"name":"conformance-prod"}]}`},
		confApp:                          {`404 {"error":"application-not-found"}`, confReady}, fixtureInstall: {`202 {}`}},
		confObjects("", "False|Installing|the release is new", "True|ReleaseReady|runs"))
	if len(run.Steps) != 4 {
		t.Fatalf("the preparation recorded %d steps, want 4", len(run.Steps))
	}
	for _, s := range run.Steps {
		if s.Status != Pass || s.Journey != "CONF" {
			t.Errorf("step %s of %s: %s %s", s.ID, s.Journey, s.Status, s.Error)
		}
	}
	fixtureWant(t, "calls", calls, fixtureList+", POST /api/v1/organizations, GET /api/v1/organizations/id-c, "+confApp+", "+confEnvs+", "+fixtureInstall+", "+confApp)
	fixtureWant(t, "bodies", bodies, `POST /api/v1/organizations {"admin_email":"conformance@acceptance.invalid","kind":"internal","plan_slug":"m","subdomain":"conformance"}, `+
		fixtureInstall+` {"blueprint":"bp-agents-service-management","environment":"conformance-prod","name":"agents-service-management","org":"conformance",`+
		`"placement":{"regions":["r-a"]},"topology":"singleton","values":{"modelAlias":"conformance-echo"}}`)

	// The next run finds everything and writes nothing.
	calls, bodies, run = confRun(t, map[string][]string{fixtureList: {confListed}, confApp: {confReady}}, confObjects("True|ReleaseReady|runs"))
	if len(run.Steps) != 4 || run.Steps[3].Status != Pass {
		t.Errorf("the second preparation: %d steps, the last %+v", len(run.Steps), run.Steps[len(run.Steps)-1])
	}
	fixtureWant(t, "calls of the next run", calls, fixtureList+", "+confApp+", "+confApp)
	fixtureWant(t, "bodies of the next run", bodies, "")

	// It is never removed.
	calls, _, err := fixtureRun(t, nil, func(ctx context.Context, cc *CheckContext) error { return RemoveOrganization(ctx, cc, "conformance") })
	fixtureFails(t, err, `the slug "conformance" is not a slug of the gate`)
	fixtureWant(t, "calls of a remove", calls, "")
}

func TestConformancePreparationFails(t *testing.T) {
	there := func() map[string][]string {
		return map[string][]string{fixtureList: {confListed}, confApp: {confReady}}
	}

	_, _, run := confRun(t, map[string][]string{fixtureList: {confEmpty}, "POST /api/v1/organizations": {`503 {"error":"org-pool-empty"}`}}, confObjects(""))
	confFailed(t, run, "CONF.1", "POST /api/v1/organizations conformance: HTTP 503")

	// An installation without the agent platform is told by its own words,
	// and nothing is installed that could not run.
	calls, _, run := confRun(t, there(), confObjects("False|NoAgentPlatform|This installation runs no agent platform"))
	confFailed(t, run, "CONF.2", "the Organization conformance has no agent runtime: AgentRuntimeReady False (NoAgentPlatform): This installation runs no agent platform")
	if strings.Contains(run.Steps[1].Error, "timed out") {
		t.Errorf("the wait did not end at the answer: %s", run.Steps[1].Error)
	}
	fixtureWant(t, "calls without an agent platform", calls, fixtureList)

	_, _, run = confRun(t, there(), confObjects(""))
	confFailed(t, run, "CONF.2", "last observed: there is no condition AgentRuntimeReady")

	broken := there()
	broken[confApp] = []string{`500 {"error":"boom"}`}
	calls, _, run = confRun(t, broken, confObjects("True|ReleaseReady|runs"))
	confFailed(t, run, "CONF.3", "HTTP 500 (want 200 or 404)")
	fixtureWant(t, "calls when the read of the Application fails", calls, fixtureList+", "+confApp)

	objects := confObjects("True|ReleaseReady|runs")
	objects["-n conformance get agents.api.kagent.dev scribe -o "+g11Ready] = []string{"False|Reconciling|no worker"}
	_, _, run = confRun(t, there(), objects)
	confFailed(t, run, "CONF.4", "the Agent conformance/scribe is not Ready: timed out after 50ms; last observed: Ready False (Reconciling): no worker")
}

// confCheck is a check that records one passing step.
type confCheck string

func (c confCheck) ID() string { return string(c) }

func (c confCheck) Run(_ context.Context, _ *CheckContext, rec StepRecorder) error {
	rec.Step(string(c)+".1", "runs", func(Evidence) error { return nil })
	return nil
}

// TestConformanceBeforeTheFirstCheckThatNeedsIt: a run prepares the
// Organization once, after the check that reboots a node and before the first
// check that needs it; a failed preparation leaves the judgement to the checks.
func TestConformanceBeforeTheFirstCheckThatNeedsIt(t *testing.T) {
	saved := conformancePrepare
	conformancePrepare.runtime, conformancePrepare.every = 5*time.Millisecond, time.Millisecond
	conformancePrepare.kubectl = func(kube.Region, context.Context, io.Reader, ...string) ([]byte, error) { return nil, nil }
	defer func() { conformancePrepare = saved }()
	reboot := entry("INF-G01", StateRequired, "cloud")
	reboot.Needs = []string{rebootNeed}
	unmet := entry(aipG02ID, StateRequired, "cloud")
	unmet.Needs = []string{"absent"}
	m := &Manifest{Checks: []ManifestCheck{unmet, entry("FND-G01", StateRequired, "cloud"), entry(aipG08ID, StateRequired, "cloud"),
		entry(aipG22ID, StateRequired, "cloud"), reboot}}
	order := func(in RunIn, checks ...Check) string {
		r := &runner{out: io.Discard, run: &Run{Mode: "run"}}
		_, _, _ = fixtureRun(t, map[string][]string{fixtureList: {confListed}}, func(ctx context.Context, cc *CheckContext) error {
			cc.RunIn, cc.Caps = in, map[string]bool{rebootNeed: true}
			r.runChecks(ctx, m, checks, cc, true)
			return nil
		})
		ids := []string{}
		for _, s := range r.run.Steps {
			ids = append(ids, s.ID)
		}
		for _, c := range r.run.Checks {
			if c.Status != Pass && !c.unmet {
				t.Errorf("%s is %s %q: the preparation is not the check's step", c.ID, c.Status, c.Reason)
			}
		}
		return strings.Join(ids, " ")
	}
	all := []Check{confCheck(aipG02ID), confCheck("FND-G01"), confCheck(aipG08ID), confCheck(aipG22ID), confCheck("INF-G01")}
	fixtureWant(t, "steps", order(RunInCloud, all...), "INF-G01.1 - FND-G01.1 CONF.1 CONF.2 AIP-G08.1 AIP-G22.1")
	fixtureWant(t, "steps without a check that needs it", order(RunInCloud, confCheck("FND-G01")), "FND-G01.1")
	fixtureWant(t, "steps of a run in self", order(RunInSelf, confCheck(aipG08ID)), "AIP-G08.1")
}

// TestConformanceChecksAreAllNamed: a check file that uses the Organization
// conformance or a model session of it is in conformanceChecks, so no check
// looks into an Organization that nothing made.
func TestConformanceChecksAreAllNamed(t *testing.T) {
	files, err := filepath.Glob("check_*.go")
	if err != nil {
		t.Fatal(err)
	}
	uses := regexp.MustCompile(`\b(aipG07Org|openModelSession|modelCheck\{|modelUsageEvent)`)
	id := regexp.MustCompile(`(?m)ID\s*=\s*"([A-Z]+-G\d+)"`)
	found := []string{}
	for _, name := range files {
		raw, err := os.ReadFile(name) //nolint:gosec // G304: a source file of this package
		if err != nil {
			t.Fatal(err)
		}
		if strings.HasSuffix(name, "_test.go") || !uses.Match(raw) {
			continue
		}
		for _, m := range id.FindAllStringSubmatch(string(raw), -1) {
			found = append(found, m[1])
		}
	}
	want := slices.Clone(conformanceChecks)
	slices.Sort(found)
	slices.Sort(want)
	if !slices.Equal(slices.Compact(found), want) {
		t.Errorf("the checks that use the Organization conformance are %v; conformanceChecks names %v", found, want)
	}
}
