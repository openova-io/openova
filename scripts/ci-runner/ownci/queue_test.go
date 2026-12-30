package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A run queues its jobs some minutes after it began (the mirror, the merge, the selection). The
// error of a workflow that ends before it starts is as old as the run (runStart), so the queue
// entry of the same run must not be newer: the head would stay pending until ownci settle.
func TestTheErrorOfAWorkflowThatDidNotStartEndsItsOwnQueueEntry(t *testing.T) {
	first, logdir := unrunRound(t, "", busyOutput)
	began := time.Now().UTC().Add(-95 * time.Minute)
	run := filepath.Join(logdir, "run-"+began.Format("20060102T150405Z")+"-1")
	if err := os.Rename(first, run); err != nil {
		t.Fatal(err)
	}
	all, err := readSelection(filepath.Join(run, "selection.tsv"))
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	// An earlier run of the head was green: the new run covers it from its queue entry on.
	if _, err := recordParts(dir, "sha", []share{{"one", "w.yaml", began.Add(-time.Hour).UnixMilli(), "success", "of the run before"}}); err != nil {
		t.Fatal(err)
	}
	p := newPoster("o/r", "sha", "", true)
	p.led = ledgerIn(dir)

	if err := os.MkdirAll(filepath.Join(logdir, "state"), 0o750); err != nil {
		t.Fatal(err)
	}
	before := time.Now().UTC()
	queueAll(p, all, logdir, "r", runStart(run))
	after := time.Now().UTC()
	for ctx, wf := range map[string]string{"one": "w.yaml", "two": "w.yaml", "other": "v.yaml"} {
		// The time shown is the time it was queued, not the start of the run.
		got := p.lastPosted(ctx)
		if a, b := withTry(queuedText(before, wf), runStart(run)), withTry(queuedText(after, wf), runStart(run)); got != a && got != b {
			t.Errorf("%s: %q, want %q", ctx, got, a)
		}
	}

	if err := unrun(p, run, "w.yaml", "r", 1); err == nil {
		t.Error("the round's log does not say that the workflow failed")
	}
	want := "error: the workflow did not run: /opt/ownci/src/run-workflow.sh: 55: yq: Text file busy"
	for _, ctx := range []string{"one", "two"} {
		if got := p.lastPosted(ctx); got != want {
			t.Errorf("%s: %q, want %q", ctx, got, want)
		}
	}
	// The ledger, which the gate reads: no wait of w.yaml is left, the one of v.yaml stands.
	for _, e := range readParts(slurp(t, filepath.Join(dir, "sha.tsv"))) {
		if waits(e) != (e.Workflow == "v.yaml") {
			t.Errorf("the ledger has %+v", e)
		}
	}
	if got := p.lastPosted("other"); !strings.HasPrefix(got, "pending: queued since ") {
		t.Errorf("other: %q", got)
	}
}

func queuedText(at time.Time, wf string) string {
	return fmt.Sprintf("pending: queued since %s UTC, round on r (%s)", at.Format("15:04"), wf)
}

// A folder whose name has no time (a run folder made by hand): now, never zero. An entry that
// starts at zero would be hidden by every result and ended by the first ownci settle.
func TestARunWithoutATimeInItsNameBeganNow(t *testing.T) {
	for _, run := range []string{"/x/run-1", "/x/run-20261327T101112Z-7", "/x/run", ".", ""} {
		before := time.Now().UnixMilli()
		if got := runStart(run); got < before || got > time.Now().UnixMilli() {
			t.Errorf("%q: %d is not now", run, got)
		}
	}
}
