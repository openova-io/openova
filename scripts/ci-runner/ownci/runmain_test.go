package main

import (
	"os"
	"path/filepath"
	"testing"
)

// run-main.sh runs every workflow it names on main, whether its path filter matches or not: on
// 2e6765b77b test-mesh-hermetic.yaml ran nothing ("no selected job").
func TestAWorkflowNamedByRunMainRunsWhateverItsPaths(t *testing.T) {
	defer func() { pathsNotApplied = map[string]bool{} }()
	got, _ := selectWorkflow("x.yaml", []byte(wfPaths), []string{"docs/a.md"}, "main", "synchronize", nil)
	if len(got) != 1 || got[0].Decision != "skip" {
		t.Fatalf("no changed path matches: %+v", got)
	}
	pathsNotApplied = map[string]bool{"x.yaml": true}
	got, _ = selectWorkflow("x.yaml", []byte(wfPaths), []string{"docs/a.md"}, "main", "synchronize", nil)
	if len(got) != 2 || got[0].Decision != "run" || got[1].Decision != "run" {
		t.Errorf("named by run-main.sh: %+v", got)
	}
	got, _ = selectWorkflow("y.yaml", []byte(wfPaths), []string{"docs/a.md"}, "main", "synchronize", nil)
	if len(got) != 1 || got[0].Decision != "skip" {
		t.Errorf("a workflow not named keeps its path filter: %+v", got)
	}
}

// ownci results -check with the run's selection: a workflow whose only try died before it judged
// its jobs has no line of them (here only its start line), and does not pass.
func TestResultsCheckKnowsTheSelectedJobs(t *testing.T) {
	dir := t.TempDir()
	sel := filepath.Join(dir, "selection.tsv")
	res := filepath.Join(dir, "results.tsv")
	if err := os.WriteFile(sel, []byte("run\ta.yaml\tj\tlight\tj\t-\t-\tx\n"+
		"run\tb.yaml\tk\tlight\tk\t-\t-\tx\n"+
		"run\tb.yaml\tm\tlight\tm ${{ matrix.p }}\tp\t-\tx\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(res, []byte("a.yaml\t\tstart\t0\tl\t1\na.yaml\tj\tsuccess\t1\tl\t1\nb.yaml\t\tstart\t0\tl\t1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := runResults([]string{"-file", res, "-workflow", "a.yaml", "-select", sel, "-check"}); err != nil {
		t.Errorf("a.yaml judged its one job: %v", err)
	}
	if err := runResults([]string{"-file", res, "-workflow", "b.yaml", "-check"}); err != nil {
		t.Errorf("without the selection the check knows no job of b.yaml: %v", err)
	}
	if err := runResults([]string{"-file", res, "-workflow", "b.yaml", "-select", sel, "-check"}); err == nil {
		t.Error("b.yaml's try died before it judged k and m: the check passed")
	}
	f, err := os.OpenFile(res, os.O_APPEND|os.O_WRONLY, 0o600) //nolint:gosec // G304: the test's own file
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.WriteString("b.yaml\tk\tsuccess\t1\tl\t1\nb.yaml\tm 1\tsuccess\t1\tl\t1\n")
	_ = f.Close()
	if err := runResults([]string{"-file", res, "-select", sel, "-check"}); err != nil {
		t.Errorf("every selected job has a passing line: %v", err)
	}
}
