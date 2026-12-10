package main

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// The third review of pull request 9492 (comment 7391978031) showed, on act's real output, a
// reader of results.tsv judging an older try: ownci restate wrote a shared context success over
// a full-disk error, and run-push.sh stopped a release chain on the first attempt of a run that
// passed on the second. Its workflows are in testdata/act (r1-retry, s1-shared, s2-shared), and
// record.sh records them.

// watcherFor is a watcher of one workflow of a run folder: its logdir and results.tsv shared
// with the other workflows of the run, as run-workflow.sh gives them.
func watcherFor(t *testing.T, dir, wf string, attempt, try int, free float64, jobs ...*selJob) *watcher {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(dir, "state"), 0o750); err != nil {
		t.Fatal(err)
	}
	w := &watcher{p: newPoster("o/r", "sha", "", true), logdir: dir, results: filepath.Join(dir, "results.tsv"), workflow: wf, runner: "r",
		jobs: map[string]*selJob{}, dupNames: map[string]bool{}, entries: map[string]*entry{}, attempt: attempt, try: try, minFree: 5,
		free: func() float64 { return free }}
	for _, j := range jobs {
		w.jobs[j.ID] = j
	}
	w.result("", "", "start", 0, "")
	return w
}

// s1-shared.yaml (test, x) and s2-shared.yaml (test) share "test". Round 1 of s1: test passes,
// x fails while the disk is full (queued again). Round 4 (the last requeue, try 7): test fails
// while the disk is full, x passes. s2: test passes. The shared "test" is error, never success.
func TestASharedContextIsTheWorstOfTheLatestTries(t *testing.T) {
	dir := t.TempDir()
	s1 := []*selJob{{File: "s1-shared.yaml", ID: "test", Name: "test"}, {File: "s1-shared.yaml", ID: "x", Name: "x"}}
	s2 := []*selJob{{File: "s2-shared.yaml", ID: "test", Name: "test"}}
	w := watcherFor(t, dir, "s1-shared.yaml", 1, 1, 0, s1...)
	if err := w.finish(feed(t, w, "shared-s1-round1"), ""); !errors.Is(err, errDiskFull) {
		t.Fatalf("round 1: %v, want the full disk", err)
	}
	w = watcherFor(t, dir, "s2-shared.yaml", 2, 1, 100, s2...)
	if err := w.finish(feed(t, w, "shared-s2"), ""); err != nil {
		t.Fatalf("s2: %v", err)
	}
	w = watcherFor(t, dir, "s1-shared.yaml", 1, 7, 0, s1...)
	if err := w.finish(feed(t, w, "shared-s1-round4"), ""); !errors.Is(err, errDiskFull) {
		t.Fatalf("round 4: %v, want the full disk", err)
	}
	all := append(append([]selJob{}, *s1[0], *s1[1]), *s2[0])
	st, err := restated(all, nil, filepath.Join(dir, "results.tsv"), "", "")
	if err != nil {
		t.Fatal(err)
	}
	if st["test"][0] != "error" {
		t.Errorf("restate writes test %q, want error (s1's latest try ended error)", st["test"])
	}
	if err := runResults([]string{"-file", filepath.Join(dir, "results.tsv"), "-check"}); err == nil {
		t.Error("ownci results -check passed a run whose latest try of s1's test is error")
	}
}

// r1-retry.yaml: build fails in a setup step ("Install deps") on attempt 1, report needs it; on
// attempt 2 both pass. The run of the workflow passed: run-push.sh's verdict reads the latest try.
func TestARunAgainThatPassedIsAPass(t *testing.T) {
	dir := t.TempDir()
	jobs := []*selJob{{File: "r1-retry.yaml", ID: "build", Name: "build"}, {File: "r1-retry.yaml", ID: "report", Name: "report", Needs: []string{"build"}}}
	w := watcherFor(t, dir, "r1-retry.yaml", 1, 1, 100, jobs...)
	if err := w.finish(feed(t, w, "retry-attempt1"), ""); !errors.Is(err, errRunAgain) {
		t.Fatalf("attempt 1: %v, want the run again", err)
	}
	if s, d := stateOf(t, dir, "report"); s != "(none)" {
		t.Errorf("attempt 1 judged report, whose need waits for the run again: %s %q", s, d)
	}
	w = watcherFor(t, dir, "r1-retry.yaml", 2, 2, 100, jobs...)
	if err := w.finish(feed(t, w, "retry-attempt2"), ""); err != nil {
		t.Fatalf("attempt 2: %v", err)
	}
	if err := runResults([]string{"-file", filepath.Join(dir, "results.tsv"), "-workflow", "r1-retry.yaml", "-check"}); err != nil {
		t.Errorf("the verdict of run-push.sh: %v, want passed", err)
	}
	rs, _ := latestResults(filepath.Join(dir, "results.tsv"))
	for _, r := range rs {
		if r.Try != 2 || r.State != "success" {
			t.Errorf("%s %s: %s (try %d), want success of try 2", r.Workflow, r.Context, r.State, r.Try)
		}
	}
}

// A context with no line of its workflow's latest try is pending; a line of try 0 (written before
// tries were numbered) is history once a later try starts.
func TestLatestResultsJudgeTheLatestTryOnly(t *testing.T) {
	p := filepath.Join(t.TempDir(), "results.tsv")
	lines := "a.yaml\tjob\tsuccess\t1\tl\n" + // try 0
		"a.yaml\t\tstart\t0\tl\t3\n" +
		"b.yaml\tjob\tfailure\t1\tl\t1\n" +
		"b.yaml\tjob\tsuccess\t1\tl\t2\n"
	if err := os.WriteFile(p, []byte(lines), 0o600); err != nil {
		t.Fatal(err)
	}
	rs, err := latestResults(p)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"a.yaml": "pending", "b.yaml": "success"}
	if len(rs) != 2 {
		t.Fatalf("%v", rs)
	}
	for _, r := range rs {
		if r.State != want[r.Workflow] {
			t.Errorf("%s %s: %s, want %s", r.Workflow, r.Context, r.State, want[r.Workflow])
		}
	}
}

// c7b-matrix-soft: ms (b) fails only a continue-on-error step; c7c-matrix-annotation: ma (b)
// prints an ::error:: annotation. Both passed; their a combinations failed.
func TestAMatrixCombinationWithASoftFailureOrAnAnnotationPassed(t *testing.T) {
	for _, c := range []struct{ rec, job string }{{"matrix-soft", "ms"}, {"matrix-annotation", "ma"}} {
		w, dir := newFixtureWatcher(t, 2, &selJob{ID: c.job, Name: c.job, MatrixKeys: []string{"p"}})
		_ = w.finish(feed(t, w, c.rec), "")
		if s, d := stateOf(t, dir, c.job+" (a)"); s != "failure" {
			t.Errorf("%s (a): %s %q", c.job, s, d)
		}
		if s, d := stateOf(t, dir, c.job+" (b)"); s != "success" {
			t.Errorf("%s (b): %s %q, want success", c.job, s, d)
		}
	}
}
