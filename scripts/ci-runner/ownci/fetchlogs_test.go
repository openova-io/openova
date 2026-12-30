package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

func write(t *testing.T, path, s string, age time.Duration) {
	t.Helper()
	if err := os.WriteFile(path, []byte(s), 0o644); err != nil { //nolint:gosec // G306: a test file
		t.Fatal(err)
	}
	if age > 0 {
		at := time.Now().Add(-age)
		if err := os.Chtimes(path, at, at); err != nil {
			t.Fatal(err)
		}
	}
}

func read(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path) //nolint:gosec // G304: a test file
	if err != nil {
		return "<" + err.Error() + ">"
	}
	return string(b)
}

func needRsync(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("rsync"); err != nil {
		t.Fatal("rsync is not installed: the runner copies its logs with it (install.sh installs it)")
	}
}

// 19 December, ci-runner-1: the job "build, prove and publish the worker image" wrote its log
// here; ci-runner-2 had copied that live log at 12:55:47 UTC, and at 12:56:04 UTC that copy was
// copied back here by rsync -a, which renamed it over the live file. The job went on writing into
// the replaced file: its build output, its error line and its result line are lost. A copy of the
// head folder from another machine never replaces a file that is newer here.
func TestACopyNeverReplacesANewerFileAJobHoldsOpen(t *testing.T) {
	needRsync(t)
	there, here := t.TempDir(), t.TempDir()
	name := "build_prove_and_publish_the_worker_image.2.log"
	job, err := os.OpenFile(filepath.Join(here, name), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644) //nolint:gosec // G304: a test file
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = job.Close() }()
	_, _ = job.WriteString("checkout\n")
	// The other machine's copy of it, as it was 18 s ago.
	write(t, filepath.Join(there, name), "checkout\n", 18*time.Second)
	_, _ = job.WriteString("build: step 1 of 4\n")
	// A log only the other machine has comes here.
	write(t, filepath.Join(there, "vet_and_test_vm-migration.1.log"), "vet ok\n", time.Minute)
	if err := fetchLogs(there, here, "", nil); err != nil {
		t.Fatal(err)
	}
	_, _ = job.WriteString("result failure\n")
	if got := read(t, filepath.Join(here, name)); got != "checkout\nbuild: step 1 of 4\nresult failure\n" {
		t.Errorf("the live log after the copy reads %q: the copy replaced the file the job writes", got)
	}
	if got := read(t, filepath.Join(here, "vet_and_test_vm-migration.1.log")); got != "vet ok\n" {
		t.Errorf("the other machine's own log did not come: %q", got)
	}
}

// A light workflow that ran on another machine brings back its own files, by the names its
// results lines give (its job logs and act's log), and nothing else of the head folder there:
// not another run's log that is still being written there, and not that machine's stale copy of
// a log being written here.
func TestALightWorkflowBringsBackOnlyItsOwnFiles(t *testing.T) {
	needRsync(t)
	there, here := t.TempDir(), t.TempDir()
	lintLog := "lint.run-20261219T125403Z-3764390.ci-runner-1.1.log"
	actLog := "act-go-lint.run-20261219T125403Z-3764390.ci-runner-1.1.jsonl"
	write(t, filepath.Join(there, lintLog), "lint ok\n", time.Minute)
	write(t, filepath.Join(there, actLog), "{}\n", time.Minute)
	// There: another workflow's log that is still being written, and a stale copy of a log of here.
	write(t, filepath.Join(there, "build.run-20261219T125403Z-3764390.ci-runner-1.1.log"), "apt\n", 0)
	live := "build.run-20261219T125357Z-3176779.ci-runner-2.1.log"
	write(t, filepath.Join(there, live), "apt\n", 0)
	write(t, filepath.Join(here, live), "apt\nnbdkit 4/4\n", time.Minute)
	lines := "go-lint.yaml\t\tstart\t0\t" + filepath.Join(here, actLog) + "\t1\t\n" +
		"go-lint.yaml\tlint\tsuccess\t31\t" + filepath.Join(here, lintLog) + "\t1\tlint\n" +
		"go-lint.yaml\tlint\tsuccess\t31\t/somewhere/else.log\t1\tlint\n"
	files := logsOfLines(lines, here)
	if len(files) != 2 {
		t.Fatalf("the files of the lines: %q", files)
	}
	if err := fetchLogs(there, here, "", files); err != nil {
		t.Fatal(err)
	}
	if got := read(t, filepath.Join(here, lintLog)); got != "lint ok\n" {
		t.Errorf("its job log: %q", got)
	}
	if got := read(t, filepath.Join(here, actLog)); got != "{}\n" {
		t.Errorf("act's log: %q", got)
	}
	if _, err := os.Stat(filepath.Join(here, "build.run-20261219T125403Z-3764390.ci-runner-1.1.log")); err == nil {
		t.Error("a log of another workflow, still being written there, was copied")
	}
	if got := read(t, filepath.Join(here, live)); got != "apt\nnbdkit 4/4\n" {
		t.Errorf("a log being written here was replaced: %q", got)
	}
}
