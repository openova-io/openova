package main

import (
	"path/filepath"
	"testing"
)

// A job that did not run is green at GitHub and is written "skipped" in results.tsv: a run in
// which every job was skipped is told from a run in which a job passed. if-false: lone runs, gate
// is skipped by its own if, after because gate was. The check of the run still passes.
func TestASkippedJobIsRecordedSkipped(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "results.tsv")
	jobs := []*selJob{{File: "if-false.yaml", ID: "lone", Name: "lone"}, {File: "if-false.yaml", ID: "gate", Name: "gate"},
		{File: "if-false.yaml", ID: "after", Name: "after", Needs: []string{"gate"}}}
	w := watcherFor(t, dir, "if-false.yaml", 1, 1, 100, jobs...)
	if err := w.finish(feed(t, w, "if-false"), ""); err != nil {
		t.Fatal(err)
	}
	rs, err := latestResults(file)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, r := range rs {
		got[r.Context] = r.State
	}
	for ctx, want := range map[string]string{"lone": "success", "gate": "skipped", "after": "skipped"} {
		if got[ctx] != want {
			t.Errorf("results.tsv says %q for %s, want %q", got[ctx], ctx, want)
		}
		if s, _ := stateOf(t, dir, ctx); s != "success" {
			t.Errorf("the status of %s is %q, want success", ctx, s)
		}
	}
	if err := runResults([]string{"-file", file, "-check"}); err != nil {
		t.Errorf("ownci results -check fails a run with skipped jobs: %v", err)
	}

	// A second workflow has a job named gate too, and it ran: the shared status stays success.
	other := &selJob{File: "other.yaml", ID: "gate", Name: "gate"}
	w = watcherFor(t, dir, "other.yaml", 1, 1, 100, other)
	w.complete(w.entryOf(other, nil, false), "success", "")
	st, err := restated([]selJob{*jobs[0], *jobs[1], *jobs[2], *other}, file)
	if err != nil {
		t.Fatal(err)
	}
	if st["gate"][0] != "success" {
		t.Errorf("the shared status of gate is %q, want success", st["gate"])
	}
}
