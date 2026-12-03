package main

import (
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
