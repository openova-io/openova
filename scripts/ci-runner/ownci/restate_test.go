package main

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// 9553: test-bootstrap-api.yaml and test-provisioning-service.yaml both have a job "test".
func TestASharedContextIsWrittenFromEveryPart(t *testing.T) {
	all := []selJob{
		{File: "test-bootstrap-api.yaml", ID: "test", Name: "test"},
		{File: "test-provisioning-service.yaml", ID: "test", Name: "test"},
		{File: "other.yaml", ID: "lint", Name: "lint"},
	}
	shared := sharedContexts(all)
	if len(shared) != 1 || len(shared["test"]) != 2 {
		t.Fatalf("shared = %v", shared)
	}
	cases := []struct {
		results map[string]string
		want    string
	}{
		{map[string]string{"test-bootstrap-api.yaml\ttest": "success"}, "pending"},
		{map[string]string{"test-bootstrap-api.yaml\ttest": "success", "test-provisioning-service.yaml\ttest": "success"}, "success"},
		{map[string]string{"test-bootstrap-api.yaml\ttest": "success", "test-provisioning-service.yaml\ttest": "failure"}, "failure"},
	}
	for _, c := range cases {
		st, d := aggregate("test", shared["test"], c.results)
		if st != c.want || !strings.Contains(d, "test-provisioning-service") {
			t.Errorf("%v: %s %q, want %s", c.results, st, d, c.want)
		}
	}
}

// A watcher that knows one part only (the other ran on another machine) writes pending.
func TestAWatcherWithOnePartOfASharedContextWritesPending(t *testing.T) {
	w, dir := newFixtureWatcher(t, 2, &selJob{ID: "test", Name: "test", File: "w.yaml"})
	w.shared = map[string][]string{"test": {"w.yaml", "other.yaml"}}
	w.report(&entry{job: w.jobs["test"], context: "test"}, "success", "success in 1s")
	// The poster is dry: what it would post is the aggregate; the state file keeps this part's own.
	if s, _ := stateOf(t, dir, "test"); s != "success" {
		t.Errorf("own part: %s", s)
	}
	if got := w.p.lastPosted("test"); !strings.HasPrefix(got, "pending") {
		t.Errorf("posted %q, want pending", got)
	}
}

// writeFile writes a test file, its folder made.
func writeFile(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

// captureStderr gives what f writes to the standard error (a dry poster's statuses).
func captureStderr(t *testing.T, f func()) string {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	old := os.Stderr
	os.Stderr = w
	done := make(chan string)
	go func() {
		b, _ := io.ReadAll(r)
		done <- string(b)
	}()
	f()
	os.Stderr = old
	_ = w.Close()
	return <-done
}

// The second review of pull request 9653 (finding 1): a run of some of a head's workflows (then
// the poll's, now one started by hand: run-pr.sh <pr> <workflow>) runs only those, so a context
// they share with another workflow of the head ("build" of a.yaml and w.yaml) was combined from
// the part run again alone: success although w's part had failed, and ci-gate green on a red
// change; or from the machine's stale state files, pending for ever. In such a run, every part
// the head's selection names counts: a.yaml's from this run, w's from the head's earlier run
// (ownci earlier), error when that gives none; and ci-gate ends.
func TestARunByHandOfOnePartOfASharedContextReadsEveryPart(t *testing.T) {
	head := []selJob{{File: "a.yaml", ID: "build", Name: "build"}, {File: "w.yaml", ID: "build", Name: "build"}, {File: "w.yaml", ID: "lint", Name: "lint"},
		{File: "t1.yaml", ID: "test", Name: "test"}, {File: "t2.yaml", ID: "test", Name: "test"}}
	run := []selJob{head[0]}
	for _, c := range []struct {
		what, wBuild, want, gate string
	}{
		{"w's part failed earlier", "failure", "failure", "failure"},
		{"w's part succeeded earlier", "success", "success", "success"},
		{"w's part has no result", "", "error", "failure"},
	} {
		dir := t.TempDir()
		// The head's full run: a's build met the runner's error, w's ended.
		first := "a.yaml\t\tstart\t0\tact-a.1.jsonl\t1\nw.yaml\t\tstart\t0\tact-w.1.jsonl\t1\na.yaml\tbuild\terror\t60\tbuild--a.1.log\t1\tbuild\n" +
			"w.yaml\tlint\tsuccess\t5\tlint.1.log\t1\tlint\nt1.yaml\ttest\tsuccess\t5\tt.1.log\t1\ttest\nt2.yaml\ttest\tsuccess\t5\tt.2.log\t1\ttest\n"
		if c.wBuild != "" {
			first += "w.yaml\tbuild\t" + c.wBuild + "\t9\tbuild--w.1.log\t1\tbuild\n"
		}
		writeFile(t, filepath.Join(dir, "run-20261204T100000Z-100", "results.tsv"), first)
		// The run of a.yaml started by hand: its build now passes.
		handRun := filepath.Join(dir, "run-20261204T110000Z-200")
		writeFile(t, filepath.Join(handRun, "results.tsv"), "a.yaml\t\tstart\t0\tact-a.2.jsonl\t1\na.yaml\tbuild\tsuccess\t30\tbuild--a.2.log\t1\tbuild\n")
		lines, err := earlierLines(dir, handRun, []string{"w.yaml", "t1.yaml", "t2.yaml"})
		if err != nil {
			t.Fatal(err)
		}
		earlier := filepath.Join(handRun, "earlier.tsv")
		writeFile(t, earlier, strings.Join(lines, "\n")+"\n")
		// The selections as run-pr.sh writes them: the head's whole one, and this run's.
		headSel, runSel := filepath.Join(handRun, "selection-head.tsv"), filepath.Join(handRun, "selection.tsv")
		var sel strings.Builder
		for _, j := range head {
			sel.WriteString("run\t" + j.File + "\t" + j.ID + "\tlight\t" + j.Name + "\t-\t-\tx\n")
		}
		writeFile(t, headSel, sel.String())
		writeFile(t, runSel, strings.SplitAfter(sel.String(), "\n")[0])
		st, err := restated(run, head, filepath.Join(handRun, "results.tsv"), earlier, "")
		if err != nil {
			t.Fatal(err)
		}
		if st["build"][0] != c.want || !strings.Contains(st["build"][1], "w ") {
			t.Errorf("restate, %s: build %q, want %s naming w's part", c.what, st["build"], c.want)
		}
		if _, ok := st["test"]; ok {
			t.Errorf("restate, %s: wrote test %q, which has no part in this run", c.what, st["test"])
		}
		// ownci restate as run-pr.sh runs it posts the same.
		posted := captureStderr(t, func() {
			if err := runRestate([]string{"-select", runSel, "-head-select", headSel, "-earlier", earlier, "-results", filepath.Join(handRun, "results.tsv"), "-sha", "s", "-dry"}); err != nil {
				t.Error(err)
			}
		})
		if !strings.Contains(posted, "status build "+c.want+": ") {
			t.Errorf("ownci restate, %s: posted %q, want build %s", c.what, posted, c.want)
		}
		// ci-gate reads the statuses: lint as the full run posted it, build as restate wrote it.
		if v, d := gateVerdict("ci-gate", []commitStatus{{Context: "lint", State: "success"}, {Context: "build", State: st["build"][0], Description: st["build"][1]}}); v != c.gate {
			t.Errorf("ci-gate, %s: %s %q, want %s (it ends)", c.what, v, d, c.gate)
		}
		// The watcher of a.yaml run by hand writes the same, whatever this machine's state files
		// of w hold (a stale "pending queued", or a success of an older run of the head).
		// It reads the head's selection as run-workflow.sh hands it (-head-select, -earlier: setHead).
		for _, stale := range []string{"pending\tqueued on r since 10:55 UTC (w.yaml)", "success\tsuccess in 9s"} {
			w, wdir := newFixtureWatcher(t, 2, &selJob{ID: "build", Name: "build", File: "a.yaml"})
			w.workflow = "a.yaml"
			if err := w.setHead(run, headSel, earlier); err != nil {
				t.Fatal(err)
			}
			writeFile(t, filepath.Join(wdir, "state", "build@w"), stale+"\n")
			w.report(&entry{job: w.jobs["build"], context: "build"}, "success", "success in 30s")
			if got := w.p.lastPosted("build"); !strings.HasPrefix(got, c.want+": ") {
				t.Errorf("watcher, %s, a state file of w %q: posted %q, want %s", c.what, stale, got, c.want)
			}
		}
	}
	// No file of the earlier results (ownci earlier could not read them): error, never success.
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "results.tsv"), "a.yaml\tbuild\tsuccess\t30\tx.log\t1\tbuild\n")
	st, err := restated(run, head, filepath.Join(dir, "results.tsv"), filepath.Join(dir, "earlier.tsv"), "")
	if err != nil {
		t.Fatal(err)
	}
	if st["build"][0] != "error" || !strings.Contains(st["build"][1], "no result of w for this head") {
		t.Errorf("no earlier results: build %q, want error naming the part with no result", st["build"])
	}
	keepsRunnersError(t, "no earlier results", st["build"][1], "sh /opt/ownci/src/run-main.sh w.yaml")
}

// ownci earlier takes each workflow from the newest earlier run of the head that ran it (an
// earlier run of it by hand wins over the full run), never from this run's own folder.
func TestEarlierTakesTheNewestRunThatRanTheWorkflow(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "run-20261204T100000Z-100", "results.tsv"), "w.yaml\tbuild\terror\t60\tb.1.log\t1\tbuild\nv.yaml\tx\tfailure\t1\tx.1.log\t1\tx\n")
	writeFile(t, filepath.Join(dir, "run-20261204T110000Z-200", "results.tsv"), "w.yaml\tbuild\tsuccess\t9\tb.2.log\t1\tbuild\n")
	this := filepath.Join(dir, "run-20261204T120000Z-300")
	writeFile(t, filepath.Join(this, "results.tsv"), "w.yaml\tbuild\tfailure\t9\tb.3.log\t1\tbuild\nv.yaml\tx\tsuccess\t1\tx.3.log\t1\tx\n")
	lines, err := earlierLines(dir, this, []string{"w.yaml", "v.yaml"})
	if err != nil {
		t.Fatal(err)
	}
	got := strings.Join(lines, "\n")
	if !strings.Contains(got, "w.yaml\tbuild\tsuccess") || strings.Contains(got, "w.yaml\tbuild\terror") || !strings.Contains(got, "v.yaml\tx\tfailure") || strings.Contains(got, "b.3.log") {
		t.Errorf("earlier lines:\n%s", got)
	}
}
