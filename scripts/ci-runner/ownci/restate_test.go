package main

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"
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

// A run without a ledger posts again what the commit does not show, and never covers what another
// run of the head posted after this run's try began.
func TestWithoutALedgerALostResultIsPostedAgain(t *testing.T) {
	began := time.Now().Add(-time.Hour)
	for name, c := range map[string]struct {
		at     time.Time
		states map[string]string
		want   string
	}{
		"nothing stands":                 {began, nil, "failure"},
		"its own pending":                {began.Add(time.Minute), map[string]string{"x": "pending"}, "failure"},
		"the result of an earlier try":   {began.Add(-time.Minute), map[string]string{"x": "success"}, "failure"},
		"a result posted after it began": {began.Add(time.Minute), map[string]string{"x": "success"}, ""},
		"the same result":                {began.Add(-time.Minute), map[string]string{"x": "failure"}, ""},
	} {
		page, p := commitWith(t, c.at, c.states)
		if s := page.statuses["x"]; s != nil {
			s["description"] = withTry("running", began.UnixMilli())
		}
		_, res := oneRun(t, "failure", began.UnixMilli())
		rs, err := latestResults(res)
		if err != nil {
			t.Fatal(err)
		}
		if got := lostResults(rs, nil, p.standing())["x"]; got[0] != c.want {
			t.Errorf("%s: posted again %q, want %q", name, got[0], c.want)
		}
	}
}

// The end of a run posts it, through the command run-pr.sh calls.
func TestRestateWithoutALedgerRepeatsAFailedPosting(t *testing.T) {
	began := time.Now().Add(-time.Minute)
	c, p := commitWith(t, began, map[string]string{"x": "pending"})
	c.statuses["x"]["description"] = withTry("running", began.UnixMilli())
	jobs, res := oneRun(t, "success", began.UnixMilli())
	if err := restate(p, jobs, res); err != nil {
		t.Fatal(err)
	}
	if got := c.statuses["x"]["state"]; got != "success" {
		t.Errorf("the commit says %s, want success", got)
	}
}

// A matrix job that was never expanded has a line without a name in the table; its failed posting
// is repeated too, under the template it is posted under.
func TestRestateWithoutALedgerRepeatsAnUnexpandedMatrixJob(t *testing.T) {
	const report = "report ${{ matrix.p }}"
	began := time.Now().Add(-time.Minute)
	c, p := commitWith(t, began, map[string]string{report: "pending"})
	c.statuses[report]["description"] = withTry("running", began.UnixMilli())
	res := filepath.Join(t.TempDir(), "results.tsv")
	write(t, res, fmt.Sprintf("x.yaml\t\terror\t0\tx.log\t1\treport\t%d\n", began.UnixMilli()), 0)
	if err := restate(p, []selJob{{ID: "report", File: "x.yaml", Name: report}}, res); err != nil {
		t.Fatal(err)
	}
	if got := c.statuses[report]["state"]; got != "error" {
		t.Errorf("the commit says %s, want error", got)
	}
}

// Matrix jobs of two workflows may have one name; no selection line tells that they share it. The
// worst of their results is posted, whatever the order they are read in.
func TestWithoutALedgerTheWorstResultOfAContextIsPostedAgain(t *testing.T) {
	rs := []result{
		{Workflow: "a.yaml", Context: "x", State: "failure", Log: "a.log", Start: 1000},
		{Workflow: "b.yaml", Context: "x", State: "success", Log: "b.log", Start: 1000},
	}
	for i := 0; i < 2; i++ {
		rs[0], rs[1] = rs[1], rs[0]
		if got := lostResults(rs, nil, map[string]commitStatus{})["x"]; got[0] != "failure" {
			t.Errorf("posted again %q, want failure", got)
		}
	}
}
