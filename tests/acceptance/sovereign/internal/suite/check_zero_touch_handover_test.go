package suite

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/api"
)

// journeyL1Steps are the six steps of the hand-over chain, written out here so
// that a change of the list in the check is seen.
var journeyL1Steps = []string{"harbor-prewarm", "registry-pivot", "upstream-flip",
	"ownership-pivot", "parent-release", "egress-block-test"}

// journeyL1Created is the startedAt of the fixture record: the create call.
var journeyL1Created = time.Date(2026, 12, 1, 8, 0, 0, 0, time.UTC)

// The fixture deployment records: without a retry call, and with one.
const (
	journeyL1Clean   = `{"id":"dep","status":"ready","startedAt":"2026-12-01T08:00:00Z","retryCalls":[]}`
	journeyL1Retried = `{"id":"dep","status":"ready","startedAt":"2026-12-01T08:00:00Z","retryCalls":[` +
		`{"at":"2026-12-01T09:00:00Z","route":"POST /api/v1/deployments/{id}/phases/{phase}/retry",` +
		`"target":"phase phase1-watch","by":"owner@example.com"}]}`
)

// journeyL1Data is the status record of a Sovereign that became Independent at
// 10:15, two hours and a quarter after the create call, with set applied and
// every key that starts with one of drop removed. It holds what the chart
// writes: the six results of the primary region, and the verdict of step 08
// for each region under the region's key, here the suite's region id, and, for
// the secondary, under the base name of its kubeconfig file, which the check
// does not read.
func journeyL1Data(set map[string]string, drop ...string) string {
	data := map[string]string{"phase": "Independent", "cutoverComplete": "true",
		"cutoverFinishedAt": "2026-12-01T10:15:00Z", "currentStep": "",
		"step.egress-block-test.region.region-a.result":  "success",
		"step.egress-block-test.region.region-b.result":  "success",
		"step.egress-block-test.region.me-east-b.result": "success"}
	for _, s := range journeyL1Steps {
		data["step."+s+".result"] = "success"
	}
	for k, v := range set {
		data[k] = v
	}
	for key := range data {
		for _, d := range drop {
			if strings.HasPrefix(key, d) {
				delete(data, key)
			}
		}
	}
	return kubeList(obj{"metadata": kubeMeta("catalyst", "self-sovereign-cutover-status"), "data": data})
}

// journeyL1Pause is set with the keys of a pause of 14 hours that began at hhmm
// on the day of the create call.
func journeyL1Pause(hhmm string, set map[string]string) map[string]string {
	at, err := time.Parse(time.RFC3339, "2026-12-01T"+hhmm+":00Z")
	if err != nil {
		panic(err)
	}
	out := map[string]string{"releaseHold.startedAt": at.Format(time.RFC3339),
		"releaseHold.until": at.Add(14 * time.Hour).Format(time.RFC3339), "releaseHold.requestedHours": "14"}
	for k, v := range set {
		out[k] = v
	}
	return out
}

func init() {
	// During the hold step 08 has written no region verdict yet.
	handedOver := map[string]string{"phase": "HandedOver", "cutoverComplete": "false", "currentStep": "egress-block-test",
		"step.egress-block-test.result": "running"}
	failed := map[string]string{"phase": "HandedOver", "cutoverComplete": "false", "currentStep": "upstream-flip",
		"failedStep": "upstream-flip", "lastError": "job upstream-flip failed", "step.upstream-flip.result": "failed"}
	// The form the check read before SOV-610, which no writer writes: like the
	// verdict under the base name of the kubeconfig file, it is not read.
	before := map[string]string{}
	for _, s := range journeyL1Steps {
		before["region.region-b.step."+s+".result"] = "success"
	}
	// Only region a answers: the check reads the status record of the primary region alone.
	for scenario, answer := range map[string]string{
		"handover-independent":   journeyL1Data(nil),
		"handover-handed-over":   journeyL1Data(handedOver, "cutoverFinishedAt", "step.egress-block-test.region."),
		"handover-bootstrapping": journeyL1Data(nil, "phase", "cutoverComplete", "cutoverFinishedAt", "step."),
		"handover-chain-failed": journeyL1Data(failed, "cutoverFinishedAt", "step.ownership-pivot.", "step.parent-release.",
			"step.egress-block-test."),
		"handover-owner-wait":          journeyL1Data(map[string]string{"ownerWait": `{"reason":"own-key-required"}`}),
		"handover-incomplete":          journeyL1Data(map[string]string{"cutoverComplete": "false"}),
		"handover-complete-empty":      journeyL1Data(map[string]string{"cutoverComplete": ""}),
		"handover-primary-step-failed": journeyL1Data(map[string]string{"step.upstream-flip.result": "failed"}),
		"handover-empty-result":        journeyL1Data(map[string]string{"step.parent-release.result": ""}),
		"handover-region-b-unrecorded": journeyL1Data(before, "step.egress-block-test.region.region-b."),
		"handover-region-b-failed":     journeyL1Data(map[string]string{"step.egress-block-test.region.region-b.result": "failed"}),
		"handover-region-a-unrecorded": journeyL1Data(nil, "step.egress-block-test.region.region-a."),
		"handover-region-a-failed":     journeyL1Data(map[string]string{"step.egress-block-test.region.region-a.result": "failed"}),
		"handover-at-deadline":         journeyL1Data(map[string]string{"cutoverFinishedAt": "2026-12-01T12:00:00Z"}),
		"handover-at-create":           journeyL1Data(map[string]string{"cutoverFinishedAt": "2026-12-01T08:00:00Z"}),
		"handover-late":                journeyL1Data(map[string]string{"cutoverFinishedAt": "2026-12-01T12:30:00Z"}),
		"handover-earlier":             journeyL1Data(map[string]string{"cutoverFinishedAt": "2026-11-30T10:00:00Z"}),
		"handover-no-finish":           journeyL1Data(nil, "cutoverFinishedAt"),
		"handover-bad-finish":          journeyL1Data(map[string]string{"cutoverFinishedAt": "soon"}),
		"handover-no-record":           kubeList(),
		// An installation that asked for a pause of 14 hours before the parent's release: held from 09:45.
		"handover-pause-held":     journeyL1Data(journeyL1Pause("09:45", handedOver), "cutoverFinishedAt", "step.egress-block-test.region."),
		"handover-pause":          journeyL1Data(journeyL1Pause("09:45", map[string]string{"cutoverFinishedAt": "2026-12-02T00:20:00Z"})),
		"handover-pause-deadline": journeyL1Data(journeyL1Pause("09:45", map[string]string{"cutoverFinishedAt": "2026-12-02T02:00:00Z"})),
		"handover-pause-late":     journeyL1Data(journeyL1Pause("09:45", map[string]string{"cutoverFinishedAt": "2026-12-02T02:00:01Z"})),
		"handover-pause-longer": journeyL1Data(journeyL1Pause("09:45", map[string]string{"cutoverFinishedAt": "2026-12-02T00:50:00Z",
			"releaseHold.until": "2026-12-01T23:45:01Z"})),
		"handover-pause-cut-short": journeyL1Data(journeyL1Pause("09:45", nil)), // ended at 10:15
		"handover-pause-earlier":   journeyL1Data(journeyL1Pause("07:59", map[string]string{"cutoverFinishedAt": "2026-12-01T22:30:00Z"})),
		"handover-pause-no-until":  journeyL1Data(journeyL1Pause("09:45", nil), "releaseHold.until"),
	} {
		fakeAnswers[scenario] = map[string]string{"a configmaps catalyst": answer}
	}
}

// journeyL1Record is a run context whose console answers GET
// /api/v1/deployments/dep with status and the bodies in turn, the last one
// again and again. reads counts the calls.
func journeyL1Record(t *testing.T, status int, bodies ...string) (cc *CheckContext, reads *atomic.Int32) {
	t.Helper()
	reads = &atomic.Int32{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/api/v1/deployments/dep" {
			http.NotFound(w, r)
			return
		}
		n := int(reads.Add(1))
		w.WriteHeader(status)
		_, _ = io.WriteString(w, bodies[min(n, len(bodies))-1])
	}))
	t.Cleanup(srv.Close)
	return &CheckContext{API: api.New(srv.URL, "session"), Deploy: &DeploymentInfo{ID: "dep"}}, reads
}

// journeyL1Clock is the clock of the wait: sleep moves it on, and after the
// n-th sleep the fake kubectl answers from scenario after[n].
type journeyL1Clock struct {
	t     *testing.T
	at    time.Time
	slept []time.Duration
	after map[int]string
	err   error
}

func (c *journeyL1Clock) now() time.Time { return c.at }

func (c *journeyL1Clock) sleep(_ context.Context, d time.Duration) error {
	if c.err != nil {
		return c.err
	}
	c.at = c.at.Add(d)
	c.slept = append(c.slept, d)
	if s, ok := c.after[len(c.slept)]; ok {
		c.t.Setenv(fakeKubectlEnv, s)
	}
	return nil
}

// journeyL1Run is one run of the check: the fake kubectl answers from
// scenario, and from after[n] after the n-th sleep; the clock starts start
// after the create call; trim regions are taken off the two of the run.
type journeyL1Run struct {
	scenario string
	after    map[int]string
	start    time.Duration
	trim     int
	sleepErr error
	asked    int // the hours of the create request; 0: 14 where the record holds a pause, -1: not told
}

// journeyL1Exec runs the check the way the runner does, with a limit of four
// hours and a read every hour.
func journeyL1Exec(t *testing.T, cc *CheckContext, run journeyL1Run) (*runner, *journeyL1Clock) {
	t.Helper()
	t.Setenv(fakeKubectlEnv, run.scenario)
	clock := &journeyL1Clock{t: t, at: journeyL1Created.Add(run.start), after: run.after, err: run.sleepErr}
	regions := fakeRegions(t)
	cc.Regions = regions[:len(regions)-run.trim]
	if run.asked == 0 && strings.HasPrefix(run.scenario, "handover-pause") {
		run.asked = 14
	}
	if cc.Deploy != nil && run.asked > 0 {
		cc.Deploy.HoldHours = run.asked
	}
	c := zeroTouchHandoverCheck{now: clock.now, sleep: clock.sleep, limit: 4 * time.Hour, interval: time.Hour}
	r := &runner{out: io.Discard, run: &Run{Mode: "run"}}
	m := &Manifest{Checks: []ManifestCheck{entry(zeroTouchHandoverID, StateExpectedFail)}}
	r.runChecks(context.Background(), m, []Check{c}, cc, true)
	return r, clock
}

// journeyL1Each is format applied to each of the six steps, one per line.
func journeyL1Each(format string) string {
	out := make([]string, 0, len(journeyL1Steps))
	for _, s := range journeyL1Steps {
		out = append(out, fmt.Sprintf(format, s))
	}
	return strings.Join(out, "\n")
}

func TestZeroTouchHandoverCheck_Registered(t *testing.T) {
	c, ok := registry["SOV-G02"].(zeroTouchHandoverCheck)
	if !ok {
		t.Fatalf("check SOV-G02 is not registered as the zero-touch hand-over check: %T", registry["SOV-G02"])
	}
	if c.limit != 4*time.Hour || c.interval != time.Minute || c.now == nil || c.sleep == nil {
		t.Fatalf("the registered check waits %s, reading every %s (clock set: %t, %t); want 4h0m0s and 1m0s",
			c.limit, c.interval, c.now != nil, c.sleep != nil)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := zeroTouchHandoverSleep(ctx, time.Hour); err != context.Canceled {
		t.Fatalf("a sleep of an ended run returned %v, want context.Canceled", err)
	}
	if err := zeroTouchHandoverSleep(context.Background(), 0); err != nil {
		t.Fatalf("a sleep of no time returned %v", err)
	}
}

// The six steps of the check are the chain the chart runs, in its order.
func TestZeroTouchHandoverSteps_AreTheChainOfTheChart(t *testing.T) {
	dir := "../../../../../platform/self-sovereign-cutover/chart/templates"
	files, err := filepath.Glob(filepath.Join(dir, "*.yaml"))
	if err != nil || len(files) == 0 {
		t.Fatalf("no templates under %s: %v", dir, err)
	}
	orderRe := regexp.MustCompile(`(?m)^\s*bp\.openova\.io/cutover-order:\s*"(\d+)"\s*$`)
	nameRe := regexp.MustCompile(`(?m)^\s*stepName:\s*(\S+)\s*$`)
	byOrder := map[int]string{}
	for _, f := range files {
		b, err := os.ReadFile(filepath.Clean(f))
		if err != nil {
			t.Fatal(err)
		}
		orders, names := orderRe.FindAllStringSubmatch(string(b), -1), nameRe.FindAllStringSubmatch(string(b), -1)
		if len(orders) == 0 && len(names) == 0 {
			continue
		}
		if len(orders) != 1 || len(names) != 1 {
			t.Fatalf("%s holds %d cutover-order labels and %d stepName keys, want one of each", f, len(orders), len(names))
		}
		n, _ := strconv.Atoi(orders[0][1])
		if other, dup := byOrder[n]; dup {
			t.Fatalf("cutover-order %d is both %s and %s", n, other, names[0][1])
		}
		byOrder[n] = names[0][1]
	}
	chain := []string{}
	for n := 1; n <= len(byOrder); n++ {
		name, ok := byOrder[n]
		if !ok {
			t.Fatalf("the chart has no step of cutover-order %d: %v", n, byOrder)
		}
		chain = append(chain, name)
	}
	if !reflect.DeepEqual(chain, journeyL1Steps) || !reflect.DeepEqual(zeroTouchHandoverSteps, chain) {
		t.Fatalf("the chart runs %v; the check judges %v", chain, zeroTouchHandoverSteps)
	}
}

func TestZeroTouchHandoverCheck_Passes(t *testing.T) {
	// HandedOver at 08:30 and 09:30, Independent at 10:30; no retry call.
	cc, reads := journeyL1Record(t, http.StatusOK, journeyL1Clean)
	r, clock := journeyL1Exec(t, cc, journeyL1Run{scenario: "handover-handed-over",
		after: map[int]string{2: "handover-independent"}, start: 30 * time.Minute})
	if got := r.run.Checks; len(got) != 1 || got[0].ID != "SOV-G02" || got[0].Status != Pass || got[0].StateAtRun != StateExpectedFail {
		t.Fatalf("want SOV-G02 PASS, got %+v, failed %v", got, failedSteps(r))
	}
	names := []string{
		"the deployment record of the create call answers",
		"the Sovereign is Independent within 4h0m0s of the create call",
		"the hand-over chain is complete",
		"the six hand-over steps succeeded and the egress hold passed in region region-a",
		"the egress hold passed in region region-b",
		"the record holds only the create call: no retry call",
	}
	if len(r.run.Steps) != len(names) {
		t.Fatalf("want %d steps, got %d", len(names), len(r.run.Steps))
	}
	for i, s := range r.run.Steps {
		if s.ID != "SOV-G02."+strconv.Itoa(i+1) || s.Name != names[i] || s.Status != Pass {
			t.Errorf("step %d is %s %q %s, want SOV-G02.%d %q PASS", i+1, s.ID, s.Name, s.Status, i+1, names[i])
		}
	}
	want := []Evidence{
		{"source": "GET /api/v1/deployments/dep", "id": "dep", "startedAt": "2026-12-01T08:00:00Z"},
		{"source": "region region-a catalyst/self-sovereign-cutover-status", "limit_from": "startedAt of the deployment record",
			"deadline": "2026-12-01T12:00:00Z", "reads": 3, "phase": "Independent", "read_at": "2026-12-01T10:30:00Z",
			"cutoverFinishedAt": "2026-12-01T10:15:00Z"},
		{"source": "region region-a catalyst/self-sovereign-cutover-status", "cutoverComplete": "true"},
	}
	success := map[string]string{}
	for _, s := range journeyL1Steps {
		success[s] = "success"
	}
	want = append(want,
		Evidence{"source": "region region-a catalyst/self-sovereign-cutover-status", "region": "region-a", "results": success,
			"step.egress-block-test.region.region-a.result": "success"},
		Evidence{"source": "region region-a catalyst/self-sovereign-cutover-status", "region": "region-b",
			"step.egress-block-test.region.region-b.result": "success"},
		Evidence{"source": "GET /api/v1/deployments/dep (retryCalls)", "retry_calls": []string{}})
	for i, s := range r.run.Steps {
		if !reflect.DeepEqual(s.Evidence, want[i]) {
			t.Errorf("step %d holds evidence %#v, want %#v", i+1, s.Evidence, want[i])
		}
	}
	if !reflect.DeepEqual(clock.slept, []time.Duration{time.Hour, time.Hour}) {
		t.Errorf("the wait slept %v, want two reads apart by the interval", clock.slept)
	}
	if n := reads.Load(); n != 2 {
		t.Errorf("the record was read %d times, want 2: before the wait and after it", n)
	}
}

func TestZeroTouchHandoverCheck_WaitsFromTheCreateCall(t *testing.T) {
	const fromRecord, fromRead = "startedAt of the deployment record", "the first read: the record gave no startedAt"
	for name, c := range map[string]struct {
		record                   bool
		run                      journeyL1Run
		pass                     bool
		reads, sleeps            int
		deadline, from, finished string
	}{
		"read from 08:30, never Independent: five reads, until 12:30": {record: true,
			run: journeyL1Run{scenario: "handover-handed-over", start: 30 * time.Minute}, reads: 5, sleeps: 4,
			deadline: "2026-12-01T12:00:00Z", from: fromRecord},
		"read from 08:00, never Independent: the fifth read is at the deadline and the last": {record: true,
			run: journeyL1Run{scenario: "handover-handed-over"}, reads: 5, sleeps: 4,
			deadline: "2026-12-01T12:00:00Z", from: fromRecord},
		"read from 11:50, never Independent: two reads, the limit counts from the create call": {record: true,
			run: journeyL1Run{scenario: "handover-handed-over", start: 230 * time.Minute}, reads: 2, sleeps: 1,
			deadline: "2026-12-01T12:00:00Z", from: fromRecord},
		"without the record the limit counts from the first read": {
			run: journeyL1Run{scenario: "handover-handed-over", start: 230 * time.Minute}, reads: 5, sleeps: 4,
			deadline: "2026-12-01T15:50:00Z", from: fromRead},
		"read first at 13:00, the hand-over ended at 10:15": {record: true, pass: true,
			run: journeyL1Run{scenario: "handover-independent", start: 5 * time.Hour}, reads: 1,
			deadline: "2026-12-01T12:00:00Z", from: fromRecord, finished: "2026-12-01T10:15:00Z"},
		"the hand-over ended at the deadline": {record: true, pass: true,
			run: journeyL1Run{scenario: "handover-at-deadline", start: 270 * time.Minute}, reads: 1,
			deadline: "2026-12-01T12:00:00Z", from: fromRecord, finished: "2026-12-01T12:00:00Z"},
		"a recorded pause of 14 hours moves the deadline by 14 hours": {record: true, pass: true,
			run: journeyL1Run{scenario: "handover-pause", start: 17 * time.Hour}, reads: 1,
			deadline: "2026-12-02T02:00:00Z", from: fromRecord, finished: "2026-12-02T00:20:00Z"},
		"the hand-over ended at the deadline the pause moved": {record: true, pass: true,
			run: journeyL1Run{scenario: "handover-pause-deadline", start: 20 * time.Hour}, reads: 1,
			deadline: "2026-12-02T02:00:00Z", from: fromRecord, finished: "2026-12-02T02:00:00Z"},
		"held past the four hours, then Independent: the wait goes on through the pause": {record: true, pass: true,
			run: journeyL1Run{scenario: "handover-pause-held", after: map[int]string{13: "handover-pause"}, start: 4 * time.Hour}, reads: 14, sleeps: 13,
			deadline: "2026-12-02T02:00:00Z", from: fromRecord, finished: "2026-12-02T00:20:00Z"},
		"held and never Independent: the wait ends four hours and the pause after the create call": {record: true,
			run: journeyL1Run{scenario: "handover-pause-held", start: 17 * time.Hour}, reads: 2, sleeps: 1,
			deadline: "2026-12-02T02:00:00Z", from: fromRecord},
	} {
		t.Run(name, func(t *testing.T) {
			cc := &CheckContext{}
			if c.record {
				cc, _ = journeyL1Record(t, http.StatusOK, journeyL1Clean)
			}
			r, clock := journeyL1Exec(t, cc, c.run)
			if len(r.run.Steps) < 2 {
				t.Fatalf("want the wait as step 2, got %d steps", len(r.run.Steps))
			}
			wait := r.run.Steps[1]
			if (wait.Status == Pass) != c.pass {
				t.Fatalf("the wait is %s (%s), want pass %t", wait.Status, wait.Error, c.pass)
			}
			ev := wait.Evidence
			if ev["reads"] != c.reads || ev["deadline"] != c.deadline || ev["limit_from"] != c.from || len(clock.slept) != c.sleeps {
				t.Fatalf("the wait read %v times and slept %d times up to %v counted from %v; want %d, %d, %s, %s",
					ev["reads"], len(clock.slept), ev["deadline"], ev["limit_from"], c.reads, c.sleeps, c.deadline, c.from)
			}
			if c.pass && ev["cutoverFinishedAt"] != c.finished {
				t.Fatalf("the wait judged cutoverFinishedAt %v, want %s", ev["cutoverFinishedAt"], c.finished)
			}
		})
	}
}

func TestZeroTouchHandoverCheck_Fails(t *testing.T) {
	record := func(bodies ...string) func(*testing.T) *CheckContext {
		return func(t *testing.T) *CheckContext {
			cc, _ := journeyL1Record(t, http.StatusOK, bodies...)
			return cc
		}
	}
	clean := record(journeyL1Clean)
	late := 230 * time.Minute
	handedOver := `phase is HandedOver, not Independent, 4h0m0s after the create call (current step "egress-block-test", failed step "", last error "")`
	incomplete := `cutoverComplete is "false", not "true"`
	keyA := "step.egress-block-test.region.region-a.result is not recorded"
	keyB := "step.egress-block-test.region.region-b.result is not recorded"
	running := `step.egress-block-test.result is "running", not success` + "\n" + keyA
	neverRead := "not measured: the status record was never read"
	noSession := "not measured: the run has no console session, so the deployment record cannot be read"
	for name, c := range map[string]struct {
		cc    func(*testing.T) *CheckContext
		run   journeyL1Run
		want  []string // the errors of the failed steps, in order
		steps int      // the number of steps; 0 is six
	}{
		"never Independent": {cc: clean, run: journeyL1Run{scenario: "handover-handed-over", start: late},
			want: []string{handedOver, incomplete, running, keyB}},
		"the chain stopped at a failed step": {cc: clean, run: journeyL1Run{scenario: "handover-chain-failed", start: late},
			want: []string{
				`phase is HandedOver, not Independent, 4h0m0s after the create call (current step "upstream-flip", failed step "upstream-flip", last error "job upstream-flip failed")`,
				incomplete,
				"step.upstream-flip.result is \"failed\", not success\nstep.ownership-pivot.result is not recorded\n" +
					"step.parent-release.result is not recorded\nstep.egress-block-test.result is not recorded\n" + keyA,
				keyB}},
		"the hand-over never started": {cc: clean, run: journeyL1Run{scenario: "handover-bootstrapping", start: late},
			want: []string{
				`phase is absent (Bootstrapping), not Independent, 4h0m0s after the create call (current step "", failed step "", last error "")`,
				"the status record holds no cutoverComplete",
				journeyL1Each("step.%s.result is not recorded") + "\n" + keyA,
				keyB}},
		"no status record": {cc: clean, run: journeyL1Run{scenario: "handover-no-record", start: late},
			want: []string{"not measured: the status record was never read within 4h0m0s: the ConfigMap region region-a " +
				"catalyst/self-sovereign-cutover-status does not exist", neverRead, neverRead, neverRead}},
		"a wait for the owner, seen while the hand-over ran": {cc: clean,
			run:  journeyL1Run{scenario: "handover-owner-wait", after: map[int]string{1: "handover-independent"}},
			want: []string{`the hand-over waits for an act of the owner: {"reason":"own-key-required"}`}},
		"Independent but cutoverComplete is false": {cc: clean, run: journeyL1Run{scenario: "handover-incomplete"},
			want: []string{incomplete}},
		"Independent but cutoverComplete is empty": {cc: clean, run: journeyL1Run{scenario: "handover-complete-empty"},
			want: []string{`cutoverComplete is "", not "true"`}},
		"a step of the primary region failed": {cc: clean, run: journeyL1Run{scenario: "handover-primary-step-failed"},
			want: []string{`step.upstream-flip.result is "failed", not success`}},
		"a step result is empty": {cc: clean, run: journeyL1Run{scenario: "handover-empty-result"},
			want: []string{`step.parent-release.result is "", not success`}},
		"the verdict of the second region is not recorded": {cc: clean, run: journeyL1Run{scenario: "handover-region-b-unrecorded"},
			want: []string{keyB}},
		"the verdict of the second region failed": {cc: clean, run: journeyL1Run{scenario: "handover-region-b-failed"},
			want: []string{`step.egress-block-test.region.region-b.result is "failed", not success`}},
		"the verdict of the primary region is not recorded": {cc: clean, run: journeyL1Run{scenario: "handover-region-a-unrecorded"},
			want: []string{keyA}},
		"the verdict of the primary region failed": {cc: clean, run: journeyL1Run{scenario: "handover-region-a-failed"},
			want: []string{`step.egress-block-test.region.region-a.result is "failed", not success`}},
		"the hand-over ended after the deadline": {cc: clean, run: journeyL1Run{scenario: "handover-late", start: 5 * time.Hour},
			want: []string{"the hand-over ended at 2026-12-01T12:30:00Z, after the deadline 2026-12-01T12:00:00Z"}},
		"a pause: the hand-over's own time is over four hours by one second": {cc: clean, run: journeyL1Run{scenario: "handover-pause-late", start: 20 * time.Hour},
			want: []string{"the hand-over ended at 2026-12-02T02:00:01Z, after the deadline 2026-12-02T02:00:00Z"}},
		"a pause longer than requested": {cc: clean, run: journeyL1Run{scenario: "handover-pause-longer", start: 20 * time.Hour},
			want: []string{"the recorded pause of 14h0m1s is longer than the 14h0m0s requested"}},
		"a pause that agrees with its own record and not with the create request": {cc: clean, run: journeyL1Run{scenario: "handover-pause", start: 17 * time.Hour, asked: 8},
			want: []string{"the status record holds a pause of 14h0m0s for 14 requested hours, and the create request asked for 8"}},
		"a pause nobody told the run of": {cc: clean, run: journeyL1Run{scenario: "handover-pause", start: 17 * time.Hour, asked: -1},
			want: []string{"the status record holds a pause of 14h0m0s, and the run names no hours of the create request to hold it against (--hold-hours)"}},
		"a pause that was asked for and is not recorded": {cc: clean, run: journeyL1Run{scenario: "handover-independent", asked: 14},
			want: []string{"the create request asked for a pause of 14 hours, and the status record holds none"}},
		"a pause that was not waited out": {cc: clean, run: journeyL1Run{scenario: "handover-pause-cut-short", start: 3 * time.Hour},
			want: []string{"the hand-over ended at 2026-12-01T10:15:00Z, before its recorded pause was over at 2026-12-01T23:45:00Z: " +
				"somebody ended the pause, or the record is not true"}},
		"a pause of an earlier Sovereign": {cc: clean, run: journeyL1Run{scenario: "handover-pause-earlier", start: 20 * time.Hour},
			want: []string{"the recorded pause began at 2026-12-01T07:59:00Z, before the create call at 2026-12-01T08:00:00Z: " +
				"the status record is of an earlier Sovereign"}},
		"a pause without its end": {cc: clean, run: journeyL1Run{scenario: "handover-pause-no-until", start: 3 * time.Hour},
			want: []string{"the recorded pause is not whole: the status record holds no releaseHold.until"}},
		"held until four hours and the pause were over": {cc: clean, run: journeyL1Run{scenario: "handover-pause-held", start: 18 * time.Hour},
			want: []string{`phase is HandedOver, not Independent, 4h0m0s and the recorded pause of 14h0m0s after the create call ` +
				`(current step "egress-block-test", failed step "", last error "")`, incomplete, running, keyB}},
		"the status record is of an earlier Sovereign": {cc: clean, run: journeyL1Run{scenario: "handover-earlier"},
			want: []string{"the hand-over ended at 2026-11-30T10:00:00Z, not after the create call at 2026-12-01T08:00:00Z: " +
				"the status record is of an earlier Sovereign"}},
		"the hand-over ended at the create call": {cc: clean, run: journeyL1Run{scenario: "handover-at-create"},
			want: []string{"the hand-over ended at 2026-12-01T08:00:00Z, not after the create call at 2026-12-01T08:00:00Z: " +
				"the status record is of an earlier Sovereign"}},
		"Independent without cutoverFinishedAt": {cc: clean, run: journeyL1Run{scenario: "handover-no-finish"},
			want: []string{"not measured: the status record reads phase Independent but holds no cutoverFinishedAt, " +
				"so when the hand-over ended is not known"}},
		"cutoverFinishedAt is not a time": {cc: clean, run: journeyL1Run{scenario: "handover-bad-finish"},
			want: []string{`cutoverFinishedAt of the status record is "soon", not a time`}},
		"a retry call during the wait": {cc: record(journeyL1Clean, journeyL1Retried), run: journeyL1Run{scenario: "handover-independent"},
			want: []string{"1 retry calls: 2026-12-01T09:00:00Z POST /api/v1/deployments/{id}/phases/{phase}/retry " +
				"phase phase1-watch by owner@example.com"}},
		"the record carries no retryCalls list": {
			cc:   record(`{"id":"dep","status":"ready","startedAt":"2026-12-01T08:00:00Z","retryCalls":null}`),
			run:  journeyL1Run{scenario: "handover-independent"},
			want: []string{"not measured: the deployment record carries no retryCalls list, so its engine does not record retry calls"}},
		"the record answers for another deployment": {
			cc:   record(`{"id":"other","status":"ready","startedAt":"2026-12-01T08:00:00Z","retryCalls":[]}`),
			run:  journeyL1Run{scenario: "handover-independent"},
			want: []string{`the record answers for deployment "other", not "dep"`}},
		"startedAt is not a time": {cc: record(`{"id":"dep","status":"ready","startedAt":"yesterday","retryCalls":[]}`),
			run: journeyL1Run{scenario: "handover-independent"}, want: []string{`startedAt of the deployment record is "yesterday", not a time`}},
		"the record has no startedAt": {cc: record(`{"id":"dep","status":"ready","retryCalls":[]}`),
			run: journeyL1Run{scenario: "handover-independent"}, want: []string{`startedAt of the deployment record is "", not a time`}},
		"startedAt is the zero time": {cc: record(`{"id":"dep","status":"ready","startedAt":"0001-01-01T00:00:00Z","retryCalls":[]}`),
			run:  journeyL1Run{scenario: "handover-independent"},
			want: []string{`startedAt of the deployment record is "0001-01-01T00:00:00Z", the zero time, not the time of a create call`}},
		"no console session": {cc: func(*testing.T) *CheckContext { return &CheckContext{} },
			run: journeyL1Run{scenario: "handover-independent"}, want: []string{noSession, noSession}},
		"no deployment": {cc: func(*testing.T) *CheckContext { return &CheckContext{API: api.New("http://127.0.0.1:1", "session")} },
			run:  journeyL1Run{scenario: "handover-independent"},
			want: []string{"not measured: the run names no deployment", "not measured: the run names no deployment"}},
		"one region: its own verdict passes, the second region is not measured": {cc: clean,
			run:  journeyL1Run{scenario: "handover-independent", trim: 1},
			want: []string{"not measured: the run names 1 regions, and journey L1 creates a two-region Sovereign"}},
		"no region": {cc: clean, run: journeyL1Run{scenario: "handover-independent", trim: 2}, steps: 5,
			want: []string{"not measured: the run names no region", neverRead,
				"not measured: the run names 0 regions, and journey L1 creates a two-region Sovereign"}},
		"the run ended during the wait": {cc: clean, run: journeyL1Run{scenario: "handover-handed-over", sleepErr: context.Canceled},
			want: []string{"the wait for phase Independent ended: context canceled", incomplete, running, keyB}},
	} {
		t.Run(name, func(t *testing.T) {
			r, _ := journeyL1Exec(t, c.cc(t), c.run)
			if got := failedSteps(r); !reflect.DeepEqual(got, c.want) {
				t.Fatalf("failed steps:\n%q\nwant:\n%q", got, c.want)
			}
			steps := c.steps
			if steps == 0 {
				steps = 6
			}
			if len(r.run.Steps) != steps {
				t.Fatalf("want %d steps, got %d", steps, len(r.run.Steps))
			}
			for _, s := range r.run.Steps {
				if s.Status == Skip {
					t.Fatalf("step %s is SKIP: an unmeasured clause must fail", s.ID)
				}
			}
			if got := r.run.Checks[0]; got.Status != Fail || got.Reason != c.want[0] {
				t.Fatalf("want SOV-G02 FAIL for %q, got %+v", c.want[0], got)
			}
		})
	}
}

// A pause is subtracted only when the record holds all of it, and never more of it than was requested.
func TestZeroTouchHandoverPause(t *testing.T) {
	whole := journeyL1Pause("09:45", nil)
	with := func(k, v string) map[string]string {
		out := journeyL1Pause("09:45", nil)
		out[k] = v
		return out
	}
	for name, c := range map[string]struct {
		data map[string]string
		want time.Duration
		err  string
	}{
		"no pause":                    {data: map[string]string{"phase": "Independent"}},
		"no record":                   {},
		"14 hours":                    {data: whole, want: 14 * time.Hour},
		"shorter than requested":      {data: with(zeroTouchHoldUntil, "2026-12-01T20:45:00Z"), want: 11 * time.Hour},
		"longer than requested":       {data: with(zeroTouchHoldRequested, "13"), err: "the recorded pause of 14h0m0s is longer than the 13h0m0s requested"},
		"no start":                    {data: with(zeroTouchHoldStarted, ""), err: "holds no releaseHold.startedAt"},
		"no requested hours":          {data: with(zeroTouchHoldRequested, ""), err: "holds no releaseHold.requestedHours"},
		"requested 0":                 {data: with(zeroTouchHoldRequested, "0"), err: `releaseHold.requestedHours is "0", not a whole number of hours from 1 to 24`},
		"requested 25":                {data: with(zeroTouchHoldRequested, "25"), err: `is "25"`},
		"requested 14h":               {data: with(zeroTouchHoldRequested, "14h"), err: `is "14h"`},
		"a start that is not a time":  {data: with(zeroTouchHoldStarted, "soon"), err: `releaseHold.startedAt of the status record is "soon", not a time`},
		"an end that is not a time":   {data: with(zeroTouchHoldUntil, "later"), err: `releaseHold.until of the status record is "later", not a time`},
		"an end that is not after it": {data: with(zeroTouchHoldUntil, "2026-12-01T09:45:00Z"), err: "not after its start"},
	} {
		got, err := zeroTouchHandoverPause(c.data)
		if got != c.want || (err == nil) != (c.err == "") || (err != nil && !strings.Contains(err.Error(), c.err)) {
			t.Errorf("%s: got %s, %v; want %s, %q", name, got, err, c.want, c.err)
		}
	}
}

// The hours of the create request, and a record that is shorter than them.
func TestZeroTouchHoldAsRequested(t *testing.T) {
	for v, want := range map[string]int{"": 0, "1": 1, "24": 24, "0": -1, "25": -1, "14h": -1} {
		if got, err := parseHoldHours(v); (err != nil) != (want < 0) || (err == nil && got != want) {
			t.Errorf("--hold-hours %q: got %d, %v; want %d", v, got, err, want)
		}
	}
	short := journeyL1Pause("09:45", map[string]string{zeroTouchHoldUntil: "2026-12-01T20:45:00Z"})
	if err := zeroTouchHoldAsRequested(short, 14, Evidence{}); err == nil || !strings.Contains(err.Error(), "a pause of 11h0m0s for 14 requested hours") {
		t.Errorf("a pause shorter than its request: %v", err)
	}
	// The hand-over still runs and its pause is not recorded yet: nothing is judged.
	if err := zeroTouchHoldAsRequested(map[string]string{"phase": "HandedOver"}, 14, Evidence{}); err != nil {
		t.Errorf("before the pause: %v", err)
	}
}

func TestZeroTouchHandoverCheck_ReadsThatFail(t *testing.T) {
	const unreachable = `cannot reach "a" for "configmaps" in namespace "catalyst"`
	// Out of reach until the deadline: the status record was never read.
	cc, _ := journeyL1Record(t, http.StatusOK, journeyL1Clean)
	r, _ := journeyL1Exec(t, cc, journeyL1Run{scenario: "handover-unreachable", start: 230 * time.Minute})
	got := failedSteps(r)
	if len(got) != 4 || !strings.HasPrefix(got[0], "not measured: the status record was never read within 4h0m0s: [region-a] kubectl get configmaps") ||
		!strings.Contains(got[0], unreachable) || got[1] != "not measured: the status record was never read" {
		t.Fatalf("out of reach to the deadline: failed steps %q", got)
	}
	// Out of reach at the first read, then Independent: a failed read does not end the wait.
	cc, _ = journeyL1Record(t, http.StatusOK, journeyL1Clean)
	r, clock := journeyL1Exec(t, cc, journeyL1Run{scenario: "handover-unreachable", after: map[int]string{1: "handover-independent"}})
	if r.run.Checks[0].Status != Pass || r.run.Steps[1].Evidence["reads"] != 2 || len(clock.slept) != 1 {
		t.Fatalf("out of reach once, then Independent: want PASS after 2 reads, got %+v, failed %q", r.run.Checks[0], failedSteps(r))
	}
	// HandedOver, then out of reach at the deadline: the phase read last and the failed read are both said.
	cc, _ = journeyL1Record(t, http.StatusOK, journeyL1Clean)
	r, _ = journeyL1Exec(t, cc, journeyL1Run{scenario: "handover-handed-over", after: map[int]string{1: "handover-unreachable"}, start: 230 * time.Minute})
	got = failedSteps(r)
	want := `phase is HandedOver, not Independent, 4h0m0s after the create call (current step "egress-block-test", failed step "", last error "")` +
		"\nthe last read failed: [region-a] kubectl get configmaps"
	if len(got) != 4 || !strings.HasPrefix(got[0], want) || !strings.Contains(got[0], unreachable) {
		t.Fatalf("HandedOver, then out of reach: failed steps %q", got)
	}
	// The record does not answer: the create call and the retry calls are not measured.
	cc, reads := journeyL1Record(t, http.StatusNotFound, "no such deployment")
	r, _ = journeyL1Exec(t, cc, journeyL1Run{scenario: "handover-independent"})
	got = failedSteps(r)
	const notRead = "not measured: the deployment record could not be read: GET /api/v1/deployments/dep: HTTP 404"
	if len(got) != 2 || !strings.HasPrefix(got[0], notRead) || !strings.HasPrefix(got[1], notRead) || reads.Load() != 2 {
		t.Fatalf("the record answers 404: failed steps %q after %d reads", got, reads.Load())
	}
	if ev := r.run.Steps[1].Evidence; ev["limit_from"] != "the first read: the record gave no startedAt" {
		t.Fatalf("without startedAt the limit must count from the first read: %v", ev["limit_from"])
	}
}
