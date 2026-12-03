package main

import "testing"

// act runs with --verbose so that its skip decision reaches the watcher; the rest of its debug
// log is dropped, and its errors are kept for the description of a job that did not run.
func TestKeepDropsTheDebugLogButTheSkip(t *testing.T) {
	w := &watcher{}
	cases := map[string]bool{
		`{"level":"debug","jobID":"a","msg":"evaluating expression"}`:                                 false,
		`{"level":"debug","jobID":"a","jobResult":"skipped","msg":"Skipping job 'a' due to 'false'"}`: true,
		`{"level":"info","jobID":"a","msg":"⭐ Run Main x"}`:                                           true,
		`not json`: true,
		`{"level":"error","msg":"Error while stop job container: context deadline exceeded"}`: true,
	}
	for line, want := range cases {
		if got := w.keep([]byte(line)); got != want {
			t.Errorf("keep(%s) = %v, want %v", line, got, want)
		}
	}
	if w.actErr != "Error while stop job container: context deadline exceeded" {
		t.Errorf("actErr = %q", w.actErr)
	}
}
