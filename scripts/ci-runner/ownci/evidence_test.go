package main

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The review of pull request 9492 (comment 7390351177) measured two ways a job that did not run,
// or failed, was written success. Each test below failed on the watcher of that review.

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

func newProbeWatcher(t *testing.T, attempt int) (*watcher, string) {
	t.Helper()
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "state"), 0o750); err != nil {
		t.Fatal(err)
	}
	w := &watcher{p: newPoster("o/r", "sha", "", true), logdir: dir, results: filepath.Join(dir, "results.tsv"), workflow: "w.yaml", runner: "r",
		jobs: map[string]*selJob{}, dupNames: map[string]bool{}, entries: map[string]*entry{}, attempt: attempt, minFree: 5, free: func() float64 { return 100 }}
	return w, dir
}

// lint ran and passed; act never started check (an if it could not evaluate, a job it could not
// build, a container it could not remove: act stops the later stages) nor report, which needs it.
func probeUnseen(w *watcher) {
	w.jobs["lint"] = &selJob{ID: "lint", Name: "lint"}
	w.jobs["check"] = &selJob{ID: "check", Name: "check"}
	w.jobs["report"] = &selJob{ID: "report", Name: "report", Needs: []string{"check"}}
	w.handle([]byte(`{"jobID":"lint","msg":"x"}`))
	w.handle([]byte(`{"jobID":"lint","msg":"🏁  Job succeeded","jobResult":"success"}`))
}

func TestAJobActNeverStartedIsAnErrorNotASuccess(t *testing.T) {
	w, dir := newProbeWatcher(t, 2)
	probeUnseen(w)
	err := w.finish(1, "")
	if err == nil || errors.Is(err, errRunAgain) {
		t.Errorf("finish: %v, want a failure", err)
	}
	if s, _ := stateOf(t, dir, "lint"); s != "success" {
		t.Errorf("lint ran and passed: %s", s)
	}
	for _, c := range []string{"check", "report"} {
		if s, d := stateOf(t, dir, c); s != "error" || !strings.HasPrefix(d, "did not run") {
			t.Errorf("%s never ran: %s %q, want error \"did not run ...\"", c, s, d)
		}
	}
}

func TestAJobActNeverStartedRunsTheWorkflowOnceMore(t *testing.T) {
	w, dir := newProbeWatcher(t, 1)
	probeUnseen(w)
	if err := w.finish(1, ""); !errors.Is(err, errRunAgain) {
		t.Errorf("finish on the first attempt: %v, want the run again", err)
	}
	if s, _ := stateOf(t, dir, "check"); s != "(none)" {
		t.Errorf("check is judged by the run again, not now: %s", s)
	}
}

// A skip is written only on evidence: act's own line that it skipped the job, or a job it needs
// that act skipped, and that second one only when act ended with exit code 0.
func TestASkipIsWrittenOnlyOnEvidence(t *testing.T) {
	for _, code := range []int{0, 1} {
		w, dir := newProbeWatcher(t, 2)
		w.jobs["check"] = &selJob{ID: "check", Name: "check"}
		w.jobs["report"] = &selJob{ID: "report", Name: "report", Needs: []string{"check"}}
		w.handle([]byte(`{"level":"debug","jobID":"check","jobResult":"skipped","msg":"Skipping job 'check' due to 'github.event_name == 'push''"}`))
		_ = w.finish(code, "")
		if s, d := stateOf(t, dir, "check"); s != "success" || !strings.Contains(d, "Skipping job") {
			t.Errorf("exit %d: act skipped check: %s %q", code, s, d)
		}
		want := "success"
		if code != 0 {
			want = "error"
		}
		if s, d := stateOf(t, dir, "report"); s != want {
			t.Errorf("exit %d: report, which needs the skipped check, has no line of its own: %s %q, want %s", code, s, d, want)
		}
	}
}

// act keeps one result for all combinations of a matrix; the message of a combination's end
// ("🏁  Job succeeded" / "🏁  Job failed") is its own.
func TestAFailedMatrixCombinationIsAFailure(t *testing.T) {
	w, dir := newProbeWatcher(t, 2)
	w.jobs["t"] = &selJob{ID: "t", Name: "t", MatrixKeys: []string{"p"}}
	// a: its steps printed Success, act failed it after them (no "Failure - " line).
	w.handle([]byte(`{"jobID":"t","matrix":{"p":"a"},"msg":"  ✅  Success - Main run [1s]"}`))
	w.handle([]byte(`{"jobID":"t","matrix":{"p":"a"},"msg":"🏁  Job failed","jobResult":"failure"}`))
	// b: it succeeded after a failed; act still reports the matrix's "failure".
	w.handle([]byte(`{"jobID":"t","matrix":{"p":"b"},"msg":"  ✅  Success - Main run [1s]"}`))
	w.handle([]byte(`{"jobID":"t","matrix":{"p":"b"},"msg":"🏁  Job succeeded","jobResult":"failure"}`))
	_ = w.finish(1, "")
	if s, _ := stateOf(t, dir, "t (a)"); s != "failure" {
		t.Errorf("t (a), failed by act without a Failure line: %s", s)
	}
	if s, _ := stateOf(t, dir, "t (b)"); s != "success" {
		t.Errorf("t (b), which act ended \"Job succeeded\": %s", s)
	}
}
