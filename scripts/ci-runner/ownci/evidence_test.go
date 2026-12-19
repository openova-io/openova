package main

import (
	"bufio"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// The watcher's evidence rules are tested on output the pinned act (versions.env) printed:
// testdata/act/<case>.jsonl, recorded by testdata/act/record.sh from the workflow of the same
// name with the runner's flags (--json --verbose), and cleanup-error.jsonl, fetch-error.jsonl and
// matrix-cleanup-error.jsonl, act's own lines of runs on the runners. No act line here is written by hand.

// stateOf is the status the watcher wrote for a context: its state and description.
func stateOf(t *testing.T, dir, ctx string) (string, string) {
	t.Helper()
	m, _ := filepath.Glob(filepath.Join(dir, "state", fileName(ctx)+"@*"))
	if len(m) == 0 {
		return "(none)", ""
	}
	b, _ := os.ReadFile(m[0])
	s := strings.SplitN(strings.TrimSpace(string(b)), "\t", 2)
	if len(s) < 2 {
		return s[0], ""
	}
	return s[0], s[1]
}

func newFixtureWatcher(t *testing.T, attempt int, jobs ...*selJob) (*watcher, string) {
	t.Helper()
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "state"), 0o750); err != nil {
		t.Fatal(err)
	}
	w := &watcher{p: newPoster("o/r", "sha", "", true), logdir: dir, results: filepath.Join(dir, "results.tsv"), workflow: "w.yaml", runner: "r",
		jobs: map[string]*selJob{}, dupNames: map[string]bool{}, entries: map[string]*entry{}, attempt: attempt, minFree: 5, free: func() float64 { return 100 }}
	for _, j := range jobs {
		w.jobs[j.ID] = j
	}
	return w, dir
}

// feed passes a recorded output through the watcher as runWatch does (keep, then handle) and
// gives act's recorded exit code.
func feed(t *testing.T, w *watcher, name string) int {
	t.Helper()
	f, err := os.Open(filepath.Join("testdata", "act", name+".jsonl")) //nolint:gosec // G304: a recording of this package
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1024*1024), 16*1024*1024)
	for sc.Scan() {
		if w.keep(sc.Bytes()) {
			w.handle(sc.Bytes())
		}
	}
	b, err := os.ReadFile(filepath.Join("testdata", "act", name+".exit")) //nolint:gosec // G304: a recording of this package
	if err != nil {
		t.Fatal(err)
	}
	code, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil {
		t.Fatal(err)
	}
	return code
}

// needs-failed: build fails in an ordinary step; act goes on and skips report, which needs it,
// with "Skipping job 'report' due to 'success()'".
func TestAJobSkippedBecauseItsNeedFailedIsAnError(t *testing.T) {
	w, dir := newFixtureWatcher(t, 2, &selJob{ID: "build", Name: "build"}, &selJob{ID: "report", Name: "report", Needs: []string{"build"}})
	code := feed(t, w, "needs-failed")
	_ = w.finish(code, "")
	if s, _ := stateOf(t, dir, "build"); s != "failure" {
		t.Errorf("build: %s", s)
	}
	if s, d := stateOf(t, dir, "report"); s != "error" || !strings.HasPrefix(d, "not run, needs build which failed") {
		t.Errorf("report: %s %q, want error \"not run, needs build which failed\"", s, d)
	}
}

// matrix: m (a) fails, m (b) passes after it and still ends "🏁  Job failed" with the shared
// result failure; ok (x) and ok (y) pass.
func TestAMatrixCombinationIsJudgedByItsOwnLines(t *testing.T) {
	w, dir := newFixtureWatcher(t, 2, &selJob{ID: "m", Name: "m", MatrixKeys: []string{"p"}}, &selJob{ID: "ok", Name: "ok", MatrixKeys: []string{"p"}})
	code := feed(t, w, "matrix")
	_ = w.finish(code, "")
	want := map[string]string{"m (a)": "failure", "m (b)": "success", "ok (x)": "success", "ok (y)": "success"}
	for ctx, st := range want {
		if s, d := stateOf(t, dir, ctx); s != st {
			t.Errorf("%s: %s %q, want %s", ctx, s, d, st)
		}
	}
}

// if-false: lone runs; act skips gate by its own if (push, not pull_request) and after, which
// needs gate, by success().
func TestASkipByTheJobsOwnIfOrASkippedNeedIsSuccess(t *testing.T) {
	w, dir := newFixtureWatcher(t, 2, &selJob{ID: "lone", Name: "lone"}, &selJob{ID: "gate", Name: "gate"}, &selJob{ID: "after", Name: "after", Needs: []string{"gate"}})
	code := feed(t, w, "if-false")
	if err := w.finish(code, ""); err != nil {
		t.Errorf("finish: %v", err)
	}
	if s, _ := stateOf(t, dir, "lone"); s != "success" {
		t.Errorf("lone: %s", s)
	}
	for _, c := range []string{"gate", "after"} {
		if s, d := stateOf(t, dir, c); s != "success" || !strings.Contains(d, "Skipping job '"+c+"'") {
			t.Errorf("%s: %s %q, want success on act's skip line", c, s, d)
		}
	}
}

// cleanup-error: act could not remove pin-sync-audit's container ("Error while stop job
// container: context deadline exceeded"), stopped the later stages and exited 1:
// manifest-validation and kind-reconciliation never started (pull request 9475, 2c268f821e).
func TestAJobActNeverStartedRunsOnceMoreThenIsAnError(t *testing.T) {
	jobs := []*selJob{
		{ID: "pin-sync-audit", Name: "pin-sync-audit"},
		{ID: "dependency-graph-audit", Name: "dependency-graph-audit"},
		{ID: "manifest-validation", Name: "manifest-validation", Needs: []string{"dependency-graph-audit"}},
		{ID: "kind-reconciliation", Name: "kind-reconciliation", Needs: []string{"manifest-validation"}},
	}
	w, dir := newFixtureWatcher(t, 1, jobs...)
	if err := w.finish(feed(t, w, "cleanup-error"), ""); !errors.Is(err, errRunAgain) {
		t.Errorf("first attempt: %v, want the run again", err)
	}
	if s, _ := stateOf(t, dir, "manifest-validation"); s != "(none)" {
		t.Errorf("manifest-validation is judged by the run again: %s", s)
	}
	w, dir = newFixtureWatcher(t, 2, jobs...)
	if err := w.finish(feed(t, w, "cleanup-error"), ""); err == nil || errors.Is(err, errRunAgain) {
		t.Errorf("second attempt: %v, want a failure", err)
	}
	for _, c := range []string{"pin-sync-audit", "dependency-graph-audit"} {
		if s, _ := stateOf(t, dir, c); s != "success" {
			t.Errorf("%s: %s", c, s)
		}
	}
	for _, c := range []string{"manifest-validation", "kind-reconciliation"} {
		s, d := stateOf(t, dir, c)
		if s != "error" || !strings.HasPrefix(d, "did not run") {
			t.Errorf("%s: %s %q, want error \"did not run\"", c, s, d)
		}
		if strings.Contains(d, "stop job container") {
			t.Errorf("%s quotes the error of another job: %q", c, d)
		}
	}
}

// matrix-cleanup-error.jsonl is two combinations of chart-tests-pr.yaml on pull request 10957
// (f42299310e, ci-runner-2, 18 December): bge fails in its test step; machine-operations passes
// every step after it, then act cannot remove its container within its minute ("failed to
// remove container", "Error while stop job container", step "Complete job") and ends it
// "🏁  Job failed" with the result it keeps for the matrix. The combination is judged by its
// steps: bge failure, machine-operations success.
func TestAContainerCleanupErrorAfterThePassedStepsFailsNoCombination(t *testing.T) {
	job := &selJob{ID: "chart-tests", Name: "chart/tests/*.sh — ${{ matrix.path }}", MatrixKeys: []string{"path"}}
	w, dir := newFixtureWatcher(t, 2, job)
	_ = w.finish(feed(t, w, "matrix-cleanup-error"), "")
	want := map[string]string{"chart/tests/*.sh — platform/bge": "failure", "chart/tests/*.sh — platform/machine-operations": "success"}
	for ctx, st := range want {
		if s, d := stateOf(t, dir, ctx); s != st {
			t.Errorf("%s: %s %q, want %s", ctx, s, d, st)
		}
	}
}

// fetch-error.jsonl is one matrix combination of pull request 11003 on a runner: act's fetch of
// actions/setup-go@v5 got a 503 from github.com, and act printed an error line of the step in
// stage "Pre" but no "❌  Failure - " line. The workflow runs once more; a second time is a
// failure that names the fetch.
func TestAFailedFetchOfAnActionRunsOnceMore(t *testing.T) {
	job := &selJob{ID: "go-modules", Name: "go test — ${{ matrix.module }}", MatrixKeys: []string{"module"}}
	const ctx = "go test — products/fingate/tools"
	w, dir := newFixtureWatcher(t, 1, job)
	if err := w.finish(feed(t, w, "fetch-error"), ""); !errors.Is(err, errRunAgain) {
		t.Errorf("first attempt: %v, want the run again", err)
	}
	if s, _ := stateOf(t, dir, ctx); s == "failure" {
		t.Errorf("first attempt wrote a failure")
	}
	w, dir = newFixtureWatcher(t, 2, job)
	if err := w.finish(feed(t, w, "fetch-error"), ""); errors.Is(err, errRunAgain) {
		t.Errorf("second attempt: %v, want no third run", err)
	}
	if s, d := stateOf(t, dir, ctx); s != "failure" || !strings.Contains(d, "failed twice in fetch actions/setup-go@v5") {
		t.Errorf("second attempt: %s %q, want a failure that names the fetch", s, d)
	}
}
