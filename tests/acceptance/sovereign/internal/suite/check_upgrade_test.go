package suite

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/api"
)

const (
	upgradeTestPrevious  = "20261210T080000Z-1a2b3c4"
	upgradeTestCandidate = "20261218T093000Z-5d6e7f8"
)

// upgradeFake is catalyst-api's release route and window route over two
// regions. A move starts with an accepted request of a new release; each GET
// during the move counts as one read, and the regions are applied at the
// requested release at the read moveReads.
type upgradeFake struct {
	mu        sync.Mutex
	calls     []string // <method> <path> <body> of every call, with the session checked
	at        string   // the release every region is applied at
	from      string   // the release before the move: the only one a rollback goes to
	open      bool     // a maintenance window is open
	until     string   // the end of the window the check asked for
	target    string   // the requested release; empty when no move runs
	head      int      // the head commit's number
	reads     int      // GETs since the move started
	moveReads int      // the read at which the regions are applied
	downReads int      // the first reads of the move answer 503: catalyst-api rolls
	failReads int      // the next reads report region-b failed; negative: forever
	notReady  int      // DELETEs that answer not-ready first; negative: forever
	// What a test changes in the routes.
	windowRefuse string // POST of the window answers 409 with this code
	refusePut    string // a PUT of a new release answers 409 with this code
	newCommit    bool   // the same request makes a second commit
	noMoveGuard  bool   // a request during the move is accepted
	mixed        bool   // region-b is applied at another release
	regionError  string // region-b cannot be read
	regionsJSON  string // the regions member of GET, as it is
	closedCode   string // a PUT with no window answers 409 with this code, not window-closed
	startPhase   string // the phase of the regions before any move, not applied
	stuck        bool   // during the move region-b stays applied at the release before it
}

func newUpgradeFake() *upgradeFake {
	return &upgradeFake{at: upgradeTestPrevious, moveReads: 3}
}

func (f *upgradeFake) server(t *testing.T) *httptest.Server {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		b, _ := io.ReadAll(req.Body)
		f.calls = append(f.calls, strings.TrimSpace(strings.Join([]string{req.Method, req.URL.Path, string(b)}, " ")))
		if c, err := req.Cookie("catalyst_session"); err != nil || c.Value != "owner" {
			upgradeAnswer(w, http.StatusUnauthorized, map[string]any{"error": "no-session"})
			return
		}
		switch {
		case req.URL.Path == upgradeRoute && req.Method == http.MethodGet:
			f.get(w)
		case req.URL.Path == upgradeRoute && req.Method == http.MethodPut:
			f.put(w, b)
		case req.URL.Path == upgradeWindow && req.Method == http.MethodPost:
			f.openWindow(w, b)
		case req.URL.Path == upgradeWindow && req.Method == http.MethodDelete:
			f.closeWindow(w)
		default:
			http.NotFound(w, req)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func upgradeAnswer(w http.ResponseWriter, code int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(body)
}

func (f *upgradeFake) get(w http.ResponseWriter) {
	if f.target != "" {
		f.reads++
		if f.reads <= f.downReads {
			upgradeAnswer(w, http.StatusServiceUnavailable, map[string]any{"error": "rolling"})
			return
		}
	}
	if f.regionsJSON != "" {
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, `{"version": "x", "regions": `+f.regionsJSON+`}`)
		return
	}
	if f.stuck && f.target != "" {
		upgradeAnswer(w, http.StatusOK, map[string]any{"version": f.target, "regions": []any{
			map[string]any{"region": "region-a", "committedTag": f.target, "phase": upgradeApplied, "running": f.target},
			map[string]any{"region": "region-b", "committedTag": f.from, "phase": upgradeApplied, "running": f.from},
		}})
		return
	}
	phaseB, tag := upgradeApplied, f.at
	if f.target == "" && f.startPhase != "" {
		phaseB = f.startPhase
	}
	if f.target != "" {
		tag = f.target
		n := f.reads - f.downReads
		switch {
		case f.failReads < 0 || n <= f.failReads:
			phaseB = upgradeFailed
		case n < f.moveReads:
			phaseB = "moving"
		default:
			f.at, f.target = f.target, ""
		}
	}
	phaseA := phaseB
	if phaseA == upgradeFailed {
		phaseA = "moving"
	}
	b := map[string]any{"region": "region-b", "committedTag": tag, "phase": phaseB, "running": tag,
		"catalog": map[string]any{"ready": "True"}, "kit": map[string]any{"ready": "False", "reason": "InstallFailed", "message": "the kit failed"}}
	if f.mixed {
		b["committedTag"] = "20261201T000000Z-0000000"
	}
	if f.regionError != "" {
		b["error"] = f.regionError
	}
	upgradeAnswer(w, http.StatusOK, map[string]any{"version": tag, "regions": []any{
		map[string]any{"region": "region-a", "committedTag": tag, "phase": phaseA, "running": tag,
			"catalog": map[string]any{"ready": "True"}, "kit": map[string]any{"ready": "True"}},
		b,
	}})
}

func (f *upgradeFake) put(w http.ResponseWriter, b []byte) {
	var req struct {
		Version  string `json:"version"`
		Rollback bool   `json:"rollback"`
	}
	if err := json.Unmarshal(b, &req); err != nil {
		upgradeAnswer(w, http.StatusBadRequest, map[string]any{"error": "bad-body"})
		return
	}
	commit := func() {
		upgradeAnswer(w, http.StatusAccepted, map[string]any{"commit": fmt.Sprintf("commit-%d", f.head), "paths": []string{"release.yaml"}})
	}
	switch {
	case !f.open:
		code := "window-closed"
		if f.closedCode != "" {
			code = f.closedCode
		}
		upgradeAnswer(w, http.StatusConflict, map[string]any{"error": code})
	case req.Rollback && (f.target == "" || req.Version != f.from):
		upgradeAnswer(w, http.StatusConflict, map[string]any{"error": "rollback-refused"})
	case req.Rollback:
		f.target, f.at = "", req.Version
		f.head++
		commit()
	case f.refusePut != "":
		upgradeAnswer(w, http.StatusConflict, map[string]any{"error": f.refusePut})
	case f.target != "" && req.Version == f.target && !f.newCommit:
		commit()
	case f.target != "" && req.Version != f.target && !f.noMoveGuard:
		upgradeAnswer(w, http.StatusConflict, map[string]any{"error": "release-moving"})
	default:
		if f.target == "" {
			f.from = f.at
		}
		f.target, f.reads = req.Version, 0
		f.head++
		commit()
	}
}

func (f *upgradeFake) openWindow(w http.ResponseWriter, b []byte) {
	if f.windowRefuse != "" {
		upgradeAnswer(w, http.StatusConflict, map[string]any{"error": f.windowRefuse})
		return
	}
	var req struct {
		Until string `json:"until"`
	}
	if err := json.Unmarshal(b, &req); err != nil {
		upgradeAnswer(w, http.StatusBadRequest, map[string]any{"error": "bad-until"})
		return
	}
	f.open, f.until = true, req.Until
	upgradeAnswer(w, http.StatusAccepted, map[string]any{"commit": "window"})
}

func (f *upgradeFake) closeWindow(w http.ResponseWriter) {
	switch {
	case !f.open:
		upgradeAnswer(w, http.StatusConflict, map[string]any{"error": "no-window"})
	case f.notReady != 0:
		f.notReady--
		upgradeAnswer(w, http.StatusConflict, map[string]any{"error": upgradeNotReady})
	default:
		f.open = false
		upgradeAnswer(w, http.StatusAccepted, map[string]any{"commit": "closed"})
	}
}

// upgradeRun runs the check against the fake with a fake clock and returns
// the result, the steps and the time the clock moved.
func upgradeRun(t *testing.T, f *upgradeFake, candidate string, withAPI bool) (CheckResult, []*Step, time.Duration) {
	t.Helper()
	start := time.Date(2026, 12, 18, 10, 0, 0, 0, time.UTC)
	clock := start
	c := upgradeCheck{wait: 10 * time.Minute, poll: 30 * time.Second, settle: 2 * time.Minute, window: 3 * time.Hour,
		now: func() time.Time { return clock }, sleep: func(_ context.Context, d time.Duration) error { clock = clock.Add(d); return nil }}
	cc := &CheckContext{Regions: twoRegions(), Candidate: Candidate{ID: candidate}}
	if withAPI {
		cc.API = api.New(f.server(t).URL, "owner")
	}
	r := &runner{out: io.Discard, run: &Run{Mode: "run"}}
	r.runChecks(context.Background(), &Manifest{Checks: []ManifestCheck{entry(c.ID(), StateRequired)}}, []Check{c}, cc, true)
	return r.run.Checks[0], r.run.Steps, clock.Sub(start)
}

// upgradeCalls is the calls of the fake, without the GETs.
func (f *upgradeFake) upgradeCalls() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, c := range f.calls {
		if !strings.HasPrefix(c, http.MethodGet) {
			out = append(out, c)
		}
	}
	return out
}

func TestUpgradePasses(t *testing.T) {
	t.Parallel()
	f := newUpgradeFake()
	res, steps, _ := upgradeRun(t, f, upgradeTestCandidate, true)
	if res.Status != Pass {
		t.Fatalf("status %s, want PASS: %s", res.Status, res.Reason)
	}
	want := []string{
		`PUT ` + upgradeRoute + ` {"version":"` + upgradeTestCandidate + `"}`,
		`POST ` + upgradeWindow + ` {"until":"2026-12-18T13:00:00Z"}`,
		`PUT ` + upgradeRoute + ` {"version":"` + upgradeTestCandidate + `"}`,
		`PUT ` + upgradeRoute + ` {"version":"` + upgradeTestCandidate + `"}`,
		`PUT ` + upgradeRoute + ` {"version":"` + upgradeTestPrevious + `"}`,
		`DELETE ` + upgradeWindow,
	}
	if got := f.upgradeCalls(); strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("calls:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if len(steps) != 8 {
		t.Fatalf("%d steps, want 8", len(steps))
	}
	if got := steps[0].Evidence["previous"]; got != upgradeTestPrevious {
		t.Fatalf("previous %v, want %s", got, upgradeTestPrevious)
	}
	if got := steps[6].Evidence["polls"]; got != 3 {
		t.Fatalf("polls %v, want 3", got)
	}
	if f.at != upgradeTestCandidate || f.open {
		t.Fatalf("the regions are at %s with the window open %v, want %s closed", f.at, f.open, upgradeTestCandidate)
	}
}

func TestUpgradeFails(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, reason string
		set          func(f *upgradeFake)
		last         string // the last call that is not a GET; empty: no such call
	}{
		{"a window is open before the check opens one", `answered 202 "", want 409 "window-closed"`, func(f *upgradeFake) { f.open = true },
			`PUT ` + upgradeRoute + ` {"version":"` + upgradeTestCandidate + `"}`},
		{"a request with no window is refused for another reason", `answered 409 "release-moving", want 409 "window-closed"`,
			func(f *upgradeFake) { f.closedCode = "release-moving" }, `PUT ` + upgradeRoute + ` {"version":"` + upgradeTestCandidate + `"}`},
		{"a region stays applied at the previous release", "after 10m0s the regions have not converged at " + upgradeTestCandidate + ": region region-b is applied at " + upgradeTestPrevious,
			func(f *upgradeFake) { f.stuck = true }, `DELETE ` + upgradeWindow},
		{"the regions are not applied before the move", "region region-a is moving at " + upgradeTestPrevious + ", want applied",
			func(f *upgradeFake) { f.startPhase = "moving" }, ""},
		{"the window is refused", `POST ` + upgradeWindow + ` answered 409 "no-inputs", want 202`, func(f *upgradeFake) { f.windowRefuse = "no-inputs" },
			`POST ` + upgradeWindow + ` {"until":"2026-12-18T13:00:00Z"}`},
		{"the candidate is not signed", `answered 409 "release-not-signed", want 202`, func(f *upgradeFake) { f.refusePut = "release-not-signed" },
			`DELETE ` + upgradeWindow},
		{"the same request makes a second commit", "answered the commit commit-2, want commit-1", func(f *upgradeFake) { f.newCommit = true },
			`DELETE ` + upgradeWindow},
		{"a request during the move is accepted", `answered 202 "", want 409 "release-moving"`, func(f *upgradeFake) { f.noMoveGuard = true },
			`DELETE ` + upgradeWindow},
		{"the regions never converge", "after 10m0s the regions have not converged at " + upgradeTestCandidate + ": region region-a is moving",
			func(f *upgradeFake) { f.moveReads = 1000 }, `DELETE ` + upgradeWindow},
		{"catalyst-api never answers again", `after 10m0s the regions have not converged at ` + upgradeTestCandidate + `: GET ` + upgradeRoute + ` answered 503 "rolling"`,
			func(f *upgradeFake) { f.downReads = 1000 }, `DELETE ` + upgradeWindow},
		{"the window never closes", "after 10m0s DELETE " + upgradeWindow + " still answers 409 not-ready", func(f *upgradeFake) { f.notReady = -1 },
			`DELETE ` + upgradeWindow},
		{"the regions are at the candidate already", "applied at the candidate " + upgradeTestCandidate + " already", func(f *upgradeFake) { f.at = upgradeTestCandidate }, ""},
		{"the regions are at a later candidate", "later than the candidate", func(f *upgradeFake) { f.at = "20991231T000000Z-abcdef0" }, ""},
		{"the regions are at a release without a catalog", "applied at 1.4.2, not a candidate", func(f *upgradeFake) { f.at = "1.4.2" }, ""},
		{"the regions are at different releases", "applied at different releases: 20261201T000000Z-0000000, " + upgradeTestPrevious, func(f *upgradeFake) { f.mixed = true }, ""},
		{"a region cannot be read", "region region-b cannot be read: kustomization not found", func(f *upgradeFake) { f.regionError = "kustomization not found" }, ""},
		{"the regions cannot be listed", "could not list the regions: no-region", func(f *upgradeFake) { f.regionsJSON = `{"error": "no-region"}` }, ""},
		{"the answer has no regions", "has no regions", func(f *upgradeFake) { f.regionsJSON = `null` }, ""},
		{"the answer lists no region", "lists no region", func(f *upgradeFake) { f.regionsJSON = `[]` }, ""},
		{"the regions are no list", "are not a list", func(f *upgradeFake) { f.regionsJSON = `"a"` }, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newUpgradeFake()
			tc.set(f)
			res, _, _ := upgradeRun(t, f, upgradeTestCandidate, true)
			if res.Status != Fail || !strings.Contains(res.Reason, tc.reason) {
				t.Fatalf("status %s %q, want FAIL with %q", res.Status, res.Reason, tc.reason)
			}
			calls := f.upgradeCalls()
			last := ""
			if len(calls) > 0 {
				last = calls[len(calls)-1]
			}
			if last != tc.last {
				t.Fatalf("the last call %q, want %q", last, tc.last)
			}
		})
	}
}

// A region that stays failed for the settle time fails the convergence, and
// the check rolls the failed kit back to the previous release, then closes
// the window.
func TestUpgradeRollsBackAFailedKit(t *testing.T) {
	t.Parallel()
	f := newUpgradeFake()
	f.failReads = -1
	res, steps, moved := upgradeRun(t, f, upgradeTestCandidate, true)
	if res.Status != Fail || !strings.Contains(res.Reason, "region region-b has been failed for 2m0s: catalog ready=True") ||
		!strings.Contains(res.Reason, "kit ready=False InstallFailed the kit failed") {
		t.Fatalf("status %s %q, want FAIL for region-b failed 2m0s", res.Status, res.Reason)
	}
	calls := f.upgradeCalls()
	want := []string{
		`PUT ` + upgradeRoute + ` {"rollback":true,"version":"` + upgradeTestPrevious + `"}`,
		`DELETE ` + upgradeWindow,
	}
	if len(calls) < 2 || strings.Join(calls[len(calls)-2:], "\n") != strings.Join(want, "\n") {
		t.Fatalf("calls:\n%s\nwant last:\n%s", strings.Join(calls, "\n"), strings.Join(want, "\n"))
	}
	if len(steps) != 9 || steps[7].Status != Pass {
		t.Fatalf("%d steps, the rollback %v, want 9 with the rollback passed", len(steps), steps)
	}
	if moved != 2*time.Minute || f.at != upgradeTestPrevious {
		t.Fatalf("the clock moved %s and the regions are at %s, want 2m0s and %s", moved, f.at, upgradeTestPrevious)
	}
}

// A region failed for less than the settle time, the reads that get no
// answer while catalyst-api rolls, and the window's apply still running are
// all waited out.
func TestUpgradeWaitsOut(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		set   func(f *upgradeFake)
		polls int
		tries int
	}{
		{"a region failed for a while", func(f *upgradeFake) { f.failReads, f.moveReads = 3, 5 }, 5, 1},
		{"catalyst-api rolls", func(f *upgradeFake) { f.downReads = 4 }, 7, 1},
		{"the base Workspace applies", func(f *upgradeFake) { f.notReady = 2 }, 3, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newUpgradeFake()
			tc.set(f)
			res, steps, _ := upgradeRun(t, f, upgradeTestCandidate, true)
			if res.Status != Pass {
				t.Fatalf("status %s, want PASS: %s", res.Status, res.Reason)
			}
			if got, want := fmt.Sprint(steps[6].Evidence["polls"], " ", steps[7].Evidence["tries"]), fmt.Sprint(tc.polls, " ", tc.tries); got != want {
				t.Fatalf("polls and tries %s, want %s", got, want)
			}
		})
	}
}

func TestUpgradeCannotRun(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, candidate, reason string
		withAPI                 bool
	}{
		{"no console address", upgradeTestCandidate, "the run has no console address", false},
		{"no candidate", "", `the run's candidate "" is not a candidate id`, true},
		{"a release, not a candidate", "1.4.2", `the run's candidate "1.4.2" is not a candidate id`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newUpgradeFake()
			res, _, _ := upgradeRun(t, f, tc.candidate, tc.withAPI)
			if res.Status != Fail || res.Reason != tc.reason {
				t.Fatalf("status %s %q, want FAIL %q", res.Status, res.Reason, tc.reason)
			}
			if calls := f.upgradeCalls(); len(calls) != 0 {
				t.Fatalf("calls %v, want none", calls)
			}
		})
	}
}

func TestUpgradeSleepEndsWithItsContext(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := upgradeSleep(ctx, time.Hour); err != context.Canceled {
		t.Fatalf("upgradeSleep %v, want %v", err, context.Canceled)
	}
	if err := upgradeSleep(context.Background(), time.Nanosecond); err != nil {
		t.Fatalf("upgradeSleep %v, want nil", err)
	}
}
