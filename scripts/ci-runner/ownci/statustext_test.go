package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The status of a job names its log. With the run and the machine in the names, 23 of the 35
// statuses of one head that named a log were cut inside the name at GitHub's 140 characters
// (review of pull request 11059). Every status text the watcher writes with a log keeps the
// log's name whole and stays within 140 characters: each way a job can end, with the longest
// names a job, a workflow and a shared context give.
func TestEveryStatusTextKeepsItsLogNameWhole(t *testing.T) {
	jobs := []*selJob{
		{File: "w.yaml", ID: "live", Mode: "light", Name: "live gate run on ${{ inputs.env || github.event_name == 'schedule' && vars.GATE_NIGHTLY_ENV || '' }}"},
		{File: "w.yaml", ID: "build", Mode: "light", Name: "build, prove and publish the worker image"},
		{File: "w.yaml", ID: "lint", Mode: "light", Name: "lint"},
	}
	cases := []struct {
		name, res, note, step, needs string
		free                         float64
		attempt                      int
	}{
		{"success", "success", "", "", "", 100, 2},
		{"failure", "failure", "", "Build the image of the worker with its proof and the publication of it", "", 100, 2},
		{"timed out", "timedout", "", "", "", 100, 2},
		{"ended", "ended", "", "", "", 100, 2},
		{"did not run", "notrun", "; act: listen tcp 127.0.0.1:39328: bind: address already in use (and the rest of act's error)", "", "", 100, 2},
		{"needs failed", "needsfailed", "", "", "a-very-long-job-id-of-the-workflow, another-very-long-job-id", 100, 2},
		{"disk full", "failure", "", "Build", "", 1, 2},
		{"failed twice in a setup step", "failure", "", "Set up job", "", 100, 2},
	}
	for _, j := range jobs {
		for _, c := range cases {
			w, _ := newFixtureWatcher(t, c.attempt, j)
			w.workflow = "foundation-gate-and-every-other-check-of-the-head.yaml"
			j.File = w.workflow
			w.tag = attemptTag("run-20261219T125357Z-3176779", "ci-runner-1")
			w.dupNames[j.Name] = true
			w.shared = map[string][]string{j.Name: {w.workflow, "another-workflow-with-a-job-of-that-name.yaml"}}
			free := c.free
			w.free = func() float64 { return free }
			e := w.entryOf(j, nil, false)
			e.failedStep, e.needsFailed = c.step, c.needs
			w.complete(e, c.res, c.note)
			got := w.p.lastPosted(j.Name)
			desc := got[strings.Index(got, ": ")+2:]
			name := filepath.Base(e.logPath)
			if n := len([]rune(desc)); n > maxDescription {
				t.Errorf("%s, %s: %d characters: %q", j.ID, c.name, n, desc)
			}
			if !strings.HasSuffix(desc, "; log "+name) {
				t.Errorf("%s, %s: the status does not name the log %s whole: %q", j.ID, c.name, name, desc)
			}
		}
	}
}

// ownci watch names its logs by the run folder of -results (run-workflow.sh passes
// -results <run folder>/results.tsv and no -run) and by the machine.
func TestRunWatchNamesItsLogsByTheRunFolderAndTheMachine(t *testing.T) {
	head := t.TempDir()
	run := filepath.Join(head, "run-20261219T125357Z-3176779")
	if err := os.MkdirAll(run, 0o750); err != nil {
		t.Fatal(err)
	}
	sel := filepath.Join(run, "selection.tsv")
	if err := os.WriteFile(sel, []byte("run\tif-false.yaml\tlone\tlight\tlone\t-\t-\tx\n"+
		"run\tif-false.yaml\tgate\tlight\tgate\t-\t-\tx\n"+
		"run\tif-false.yaml\tafter\tlight\tafter\t-\tgate\tx\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	fixture, err := filepath.Abs(filepath.Join("testdata", "act", "if-false.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if err := runWatch([]string{"-select", sel, "-workflow", "if-false.yaml", "-logdir", head,
		"-results", filepath.Join(run, "results.tsv"), "-sha", "fe62044d1e", "-dry", "-runner", "ci-runner-3",
		"-min-free-gb", "0", "--", "cat", fixture}); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"lone.20261219T125357Z-3176779.ci-runner-3.1.log", "act-if-false.20261219T125357Z-3176779.ci-runner-3.1.jsonl"} {
		if _, err := os.Stat(filepath.Join(head, want)); err != nil {
			m, _ := filepath.Glob(filepath.Join(head, "*.*"))
			t.Errorf("no %s: %v (the folder: %q)", want, err, m)
		}
	}
}
