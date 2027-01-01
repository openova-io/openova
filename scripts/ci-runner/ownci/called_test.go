package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

// A job that calls a reusable workflow is judged by the jobs act ran under it. The recordings
// calls-*.jsonl are the pinned act's output of calls.yaml, which calls called.yaml twice (copy and
// copy-again) and skips a third call (no-copy); called.yaml has a job of the id "build", as the
// caller has. In calls-failed the job "build" of copy fails in its copy step and "report" (always())
// passes after it; in calls-setup it fails in an "Install ..." step.

const (
	calledStart = "# The jobs of the local reusable workflows this one calls: act prints a called job's lines under"
	calledEnd   = `done > "$run/called-$stem.txt" || {`
)

// calledList runs run-workflow.sh's own list of called jobs for the workflow file of tree, with
// the runner's yq and, where the host has another one (pinned_test.go), with that too: the list
// is the same.
func calledList(t *testing.T, tree, file string) map[string]*workflowCall {
	t.Helper()
	calls := calledListWith(t, os.Getenv("PATH"), tree, file)
	if hostPath != "" {
		if err := exec.Command("/usr/bin/env", "PATH="+hostPath, "yq", "--version").Run(); err == nil { // #nosec G204 -- the host's own yq
			if other := calledListWith(t, hostPath, tree, file); !reflect.DeepEqual(calls, other) {
				t.Errorf("the called jobs of %s differ between the runner's yq and this host's", file)
			}
		}
	}
	return calls
}

func calledListWith(t *testing.T, path, tree, file string) map[string]*workflowCall {
	t.Helper()
	run := t.TempDir()
	cmd := exec.Command("/bin/sh", "-c", "set -eu\n"+scriptPart(t, calledStart, calledEnd)+"\nexit 1\n}") // #nosec G204 -- a part of run-workflow.sh of this tree
	cmd.Env = []string{"PATH=" + path, "run=" + run, "SRC=" + tree, "file=" + file, "stem=w", "wf=w.yaml"}
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("the called jobs of %s: %v\n%s", file, err, out)
	}
	calls, err := readCalled(filepath.Join(run, "called-w.txt"))
	if err != nil {
		t.Fatal(err)
	}
	return calls
}

// callsWatcher watches calls.yaml with the called jobs run-workflow.sh lists.
func callsWatcher(t *testing.T, attempt int) (*watcher, string) {
	t.Helper()
	tree := t.TempDir()
	for _, f := range []string{"calls.yaml", "called.yaml"} {
		writeFiles(t, tree, map[string]string{".github/workflows/" + f: slurp(t, filepath.Join("testdata", "act", f))})
	}
	calls := calledList(t, tree, filepath.Join(tree, ".github", "workflows", "calls.yaml"))
	if len(calls) != 3 {
		t.Fatalf("called jobs of %d callers, want 3", len(calls))
	}
	return newFixtureWatcher(t, attempt,
		&selJob{ID: "build", Name: "build"},
		&selJob{ID: "copy", Name: "copy", Needs: []string{"build"}, calls: calls["copy"]},
		&selJob{ID: "copy-again", Name: "the second call", Needs: []string{"build"}, calls: calls["copy-again"]},
		&selJob{ID: "no-copy", Name: "no-copy", Needs: []string{"build"}, calls: calls["no-copy"]},
		&selJob{ID: "after", Name: "after", Needs: []string{"copy"}})
}

func wantStates(t *testing.T, dir string, want map[string]string) {
	t.Helper()
	for ctx, w := range want {
		s, d := stateOf(t, dir, ctx)
		state, text, _ := strings.Cut(w, " ")
		if s != state || !strings.Contains(d, text) {
			t.Errorf("%s: %s %q, want %s", ctx, s, d, w)
		}
	}
}

func TestACallerPassesWhenTheJobsItCallsPass(t *testing.T) {
	w, dir := callsWatcher(t, 1)
	if err := w.finish(feed(t, w, "calls-ok"), ""); err != nil {
		t.Errorf("finish: %v", err)
	}
	wantStates(t, dir, map[string]string{"build": "success", "copy": "success", "the second call": "success",
		"no-copy": "success skipped", "after": "success"})
	if w.entries["copy"] == nil {
		t.Fatal("the watcher read no line for copy")
	}
	log := slurp(t, w.entries["copy"].logPath)
	if !strings.Contains(log, "copying an-image") || strings.Contains(log, "copying ok") {
		t.Errorf("the log of copy does not hold its own called jobs alone:\n%s", log)
	}
}

// act keeps the result of the last called job: report passed after build had failed.
func TestACallerFailsWhenAJobItCallsFails(t *testing.T) {
	w, dir := callsWatcher(t, 1)
	if err := w.finish(feed(t, w, "calls-failed"), ""); err == nil || errors.Is(err, errRunAgain) {
		t.Errorf("finish: %v, want a failure", err)
	}
	wantStates(t, dir, map[string]string{"build": "success", "copy": "failure build | copy the images",
		"the second call": "success", "after": "error needs copy which failed"})

	// The table holds one row for each of the two calls, with a log of its own.
	rows, err := latestResults(filepath.Join(dir, "results.tsv"))
	if err != nil {
		t.Fatal(err)
	}
	states, logs := map[string][]string{}, map[string]bool{}
	for _, r := range rows {
		if r.Job == "copy" || r.Job == "copy-again" {
			states[r.Job] = append(states[r.Job], r.State)
			logs[r.Log] = true
		}
	}
	if want := map[string][]string{"copy": {"failure"}, "copy-again": {"success"}}; !reflect.DeepEqual(states, want) || len(logs) != 2 {
		t.Errorf("the two calls in the table: %v in %d logs, want %v in 2", states, len(logs), want)
	}
}

func TestACallerThatFailedInASetupStepRunsOnceMore(t *testing.T) {
	w, _ := callsWatcher(t, 1)
	if err := w.finish(feed(t, w, "calls-setup"), ""); !errors.Is(err, errRunAgain) {
		t.Errorf("first attempt: %v, want the run again", err)
	}
	w, dir := callsWatcher(t, 2)
	if err := w.finish(feed(t, w, "calls-setup"), ""); err == nil || errors.Is(err, errRunAgain) {
		t.Errorf("second attempt: %v, want a failure", err)
	}
	wantStates(t, dir, map[string]string{"copy": "failure failed twice in build | Install a tool"})
}

// feedWithout gives the watcher the recording without the lines for which drop is true.
func feedWithout(t *testing.T, w *watcher, name string, drop func(l actLine) bool) {
	t.Helper()
	for _, b := range bytes.Split([]byte(slurp(t, filepath.Join("testdata", "act", name+".jsonl"))), []byte("\n")) {
		var l actLine
		if json.Unmarshal(b, &l) == nil && drop(l) {
			continue
		}
		if w.keep(b) {
			w.handle(b)
		}
	}
}

// A called job without a line, and one without an end, are never green.
func TestACallerIsNotGreenWithoutEveryCalledJobsEnd(t *testing.T) {
	noReport := func(l actLine) bool { return strings.HasPrefix(l.Job, "copy/") && l.JobID == "report" }
	w, _ := callsWatcher(t, 1)
	feedWithout(t, w, "calls-ok", noReport)
	if err := w.finish(0, ""); !errors.Is(err, errRunAgain) {
		t.Errorf("first attempt without report: %v, want the run again", err)
	}
	w, dir := callsWatcher(t, 2)
	feedWithout(t, w, "calls-ok", noReport)
	if err := w.finish(0, ""); err == nil {
		t.Error("second attempt without report: no failure")
	}
	wantStates(t, dir, map[string]string{"copy": "error neither started nor skipped copy / report", "the second call": "success"})

	w, dir = callsWatcher(t, 2)
	feedWithout(t, w, "calls-ok", func(l actLine) bool { return noReport(l) && l.JobResult != "" })
	if err := w.finish(0, ""); err == nil {
		t.Error("report without an end: no failure")
	}
	wantStates(t, dir, map[string]string{"copy": "failure before the job ended"})
}

// A caller has no limit of its own: the called job's timeout-minutes counts, from its own start.
func TestTheLimitOfACalledJobIsItsOwn(t *testing.T) {
	calls := &workflowCall{name: "called", ids: []string{"short", "input"}, limits: map[string]time.Duration{"short": 20 * time.Minute}}
	w, _ := newFixtureWatcher(t, 2, &selJob{ID: "c", Name: "c", calls: calls})
	for _, id := range calls.ids {
		w.handle([]byte(`{"level":"info","jobID":"` + id + `","job":"c/called/` + id + `  ","msg":"⭐ Run Set up job"}`))
	}
	e := w.entries["c"]
	e.start = time.Now().Add(-10 * time.Hour)
	e.called["input"].start = e.start
	if d, late := w.late(e); late {
		t.Errorf("late after %s, though short runs since now and input has no limit of its own", d)
	}
	e.called["short"].start = time.Now().Add(-21 * time.Minute)
	if d, late := w.late(e); !late || d != 20*time.Minute {
		t.Errorf("late %v, limit %s, want the 20 minutes of short", late, d)
	}
}

// Every caller of the repository that calls a local workflow gets that workflow's jobs, and none
// calls a workflow that calls one again (called.go reads one level).
func TestEveryCallerOfTheRepositoryHasItsCalledJobs(t *testing.T) {
	tree, err := filepath.Abs("../../..")
	if err != nil {
		t.Fatal(err)
	}
	files, _ := filepath.Glob(filepath.Join(tree, ".github", "workflows", "*.y*ml"))
	if len(files) == 0 {
		t.Skip("no repository around scripts/ci-runner (the deploy build)")
	}
	n := 0
	for _, f := range files {
		if !strings.Contains(slurp(t, f), "uses: ./.github/workflows/") {
			continue
		}
		calls := calledList(t, tree, f)
		for _, l := range strings.Split(yqOut(t, `.jobs | to_entries[] | select(.value | has("uses")) | .key + " " + .value.uses`, f), "\n") {
			id, uses, _ := strings.Cut(l, " ")
			n++
			if calls[id] == nil || len(calls[id].ids) == 0 {
				t.Errorf("%s: the job %s has no called jobs", filepath.Base(f), id)
			}
			if got := yqOut(t, `[.jobs[] | select(has("uses"))] | length`, filepath.Join(tree, uses)); got != "0" {
				t.Errorf("%s: the job %s calls %s, which calls a workflow again", filepath.Base(f), id, uses)
			}
		}
	}
	if n == 0 {
		t.Error("no caller found: the test reads nothing")
	}
}

// Before the second attempt the containers and volumes of the first one are gone: act gives a
// called job's container the same name in both.
func TestTheSecondAttemptFindsNoContainerOfTheFirst(t *testing.T) {
	bin := t.TempDir()
	put(t, filepath.Join(bin, "docker"), "#!/bin/sh\necho \"docker $*\" >> \"$said\"\n[ \"$1\" != ps ] || echo c1\n", 0o700)
	text := slurp(t, "../run-workflow.sh")
	names, said := filepath.Join(bin, "names"), filepath.Join(bin, "said")
	put(t, names, "act-copy-called-build\n", 0o600)
	script := "set -eu\nplay() { echo play >> \"$said\"; }\nsweep_services() { :; }\nsweep_leftovers() { :; }\nyq() { :; }\n" +
		part(t, text, "remove_containers() {", "}") + "\n" + part(t, text, `if [ "$rc" -eq 75 ]; then`, "fi")
	out, code := runScript(script, bin, "said="+said, "names_file="+names, "label=ownci.run=r-w", "rc=75", "uses_kind=false",
		"wf=w.yaml", "WF_NAME=w", "PR=0", "HEAD_SHA=0000000", "file=w.yaml")
	if code != 0 {
		t.Fatalf("exit %d: %s", code, out)
	}
	want := "docker ps -aq --filter label=ownci.run=r-w\ndocker rm -f -v c1\n" +
		"docker volume rm act-copy-called-build\ndocker volume rm act-copy-called-build-env\nplay\n"
	if got := slurp(t, said); got != want {
		t.Errorf("before the second attempt:\n%s\nwant\n%s", got, want)
	}
}
