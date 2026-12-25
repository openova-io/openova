package main

import (
	"os"
	"path/filepath"
	"testing"
)

// 19 December, head fe62044d1e of pull request 11011: two runs of the head ran at once, and the
// log numbers were chosen per machine: build_and_publish_the_controller_image.1.log on ci-runner-1
// held ci-runner-3's log of the OTHER run once the folders were copied. The name of a job's log
// carries the run (run-<time>-<pid>) and the machine that writes it: two runs, or two machines,
// never write the same file; the tries of one run on one machine are numbered, and the link
// <name>.log names the newest.
func TestTwoRunsOfOneHeadNeverShareALogName(t *testing.T) {
	m1, m3 := t.TempDir(), t.TempDir() // the head folder on ci-runner-1 and on ci-runner-3
	runA, runB := "run-20261219T125357Z-3176779", "run-20261219T125403Z-3764390"
	const job = "build_and_publish_the_controller_image"
	_, a, err := createAttempt(m3, job, attemptTag(runA, "ci-runner-3"), ".log")
	if err != nil {
		t.Fatal(err)
	}
	_, b, err := createAttempt(m1, job, attemptTag(runB, "ci-runner-1"), ".log")
	if err != nil {
		t.Fatal(err)
	}
	if filepath.Base(a) == filepath.Base(b) {
		t.Fatalf("two runs of one head on two machines write the same log name %s", filepath.Base(a))
	}
	// Two runs of the head on ONE machine.
	_, c, err := createAttempt(m1, job, attemptTag(runA, "ci-runner-1"), ".log")
	if err != nil {
		t.Fatal(err)
	}
	if filepath.Base(c) == filepath.Base(b) {
		t.Fatalf("two runs on one machine write the same log name %s", filepath.Base(c))
	}
	// The next try of run B on ci-runner-1 gets the next number; the link names the newest.
	_, b2, err := createAttempt(m1, job, attemptTag(runB, "ci-runner-1"), ".log")
	if err != nil {
		t.Fatal(err)
	}
	if want := job + ".20261219T125403Z-3764390.ci-runner-1.2.log"; filepath.Base(b2) != want {
		t.Errorf("the second try: %s, want %s", filepath.Base(b2), want)
	}
	if l, _ := os.Readlink(filepath.Join(m1, job+".log")); l != filepath.Base(b2) {
		t.Errorf("the link %s.log names %q, not the newest %s", job, l, filepath.Base(b2))
	}
}
