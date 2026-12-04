package main

import (
	"os"
	"path/filepath"
	"testing"
)

// blueprint-release.yaml's build job takes its matrix from an expression (fromJSON of detect's
// output): ownci select lists no matrix keys for it, and its lines are "build (<chart>)". The
// selection and the results are those of a real push run on ci-runner-1 (d021c02f, 3 December),
// whose lines were written before job ids were.
func TestResultsCheckOfARealChartRelease(t *testing.T) {
	sel := filepath.Join("testdata", "results", "blueprint-release.selection.tsv")
	if err := runResults([]string{"-file", filepath.Join("testdata", "results", "blueprint-release.passed.tsv"),
		"-workflow", "blueprint-release.yaml", "-select", sel, "-check"}); err != nil {
		t.Errorf("every job of the release passed: %v", err)
	}
	if err := runResults([]string{"-file", filepath.Join("testdata", "results", "blueprint-release.no-build.tsv"),
		"-workflow", "blueprint-release.yaml", "-select", sel, "-check"}); err == nil {
		t.Error("the build job has no line: the check passed")
	}
}

// A line that names its job's id counts for that job whatever its context; with ids, a line of
// another job of a similar name does not.
func TestResultsCheckMatchesLinesByJobID(t *testing.T) {
	dir := t.TempDir()
	sel := filepath.Join(dir, "selection.tsv")
	res := filepath.Join(dir, "results.tsv")
	if err := os.WriteFile(sel, []byte("run\tw.yaml\tbuild\tlight\tbuild\t-\t-\tx\nrun\tw.yaml\tbuild-docs\tlight\tbuild docs\t-\t-\tx\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	lines := "w.yaml\t\tstart\t0\tl\t1\t\n" +
		"w.yaml\tbuild (platform/cilium)\tsuccess\t1\tl\t1\tbuild\n" +
		"w.yaml\tbuild (products/catalyst)\tsuccess\t1\tl\t1\tbuild\n"
	if err := os.WriteFile(res, []byte(lines), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := runResults([]string{"-file", res, "-select", sel, "-check"}); err == nil {
		t.Error("build docs has no line: the check passed on build's lines")
	}
	if err := os.WriteFile(res, []byte(lines+"w.yaml\tbuild docs\tsuccess\t1\tl\t1\tbuild-docs\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := runResults([]string{"-file", res, "-select", sel, "-check"}); err != nil {
		t.Errorf("every job has a passing line: %v", err)
	}
	if err := os.WriteFile(res, []byte(lines+"w.yaml\tbuild docs\tsuccess\t1\tl\t1\tbuild-docs\nw.yaml\tbuild (platform/x)\tfailure\t1\tl\t1\tbuild\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := runResults([]string{"-file", res, "-select", sel, "-check"}); err == nil {
		t.Error("a combination of build failed: the check passed")
	}
}
