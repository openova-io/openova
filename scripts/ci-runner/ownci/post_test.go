package main

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
)

// fakeGitHub stands for api.github.com in http.DefaultTransport, which every poster's client
// uses: it answers a read of the combined status with statuses, and each status post with the
// next of codes, then code, recording the body posted.
type fakeGitHub struct {
	codes    []int
	code     int
	statuses string
	posted   []map[string]string
}

func (f *fakeGitHub) RoundTrip(r *http.Request) (*http.Response, error) {
	body, code := `{"message":"Validation Failed"}`, f.code
	if r.Method != http.MethodGet && len(f.codes) > 0 {
		code, f.codes = f.codes[0], f.codes[1:]
	}
	if r.Method == http.MethodGet {
		body, code = f.statuses, http.StatusOK
	} else {
		b, _ := io.ReadAll(r.Body)
		var m map[string]string
		_ = json.Unmarshal(b, &m)
		f.posted = append(f.posted, m)
	}
	return &http.Response{StatusCode: code, Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{}, Request: r}, nil
}

// withGitHub puts a fakeGitHub that answers each post with code in place for the test, and gives
// a token file for the posters.
func withGitHub(t *testing.T, code int, statuses string) (*fakeGitHub, string) {
	t.Helper()
	f := &fakeGitHub{code: code, statuses: statuses}
	old := http.DefaultTransport
	http.DefaultTransport = f
	t.Cleanup(func() { http.DefaultTransport = old })
	tok := filepath.Join(t.TempDir(), "token")
	writeFile(t, tok, "t\n")
	return f, tok
}

// The fourth review of pull request 9653 (B1): ownci spent printed a failed post and ended 0, and
// its caller then removed the one trigger to write it again; ci-gate stayed pending for ever.
// Every command that posts now tries each of its posts and then exits 1 when one failed (422 here,
// as GitHub refuses a status; a 403 of a rate limit ends the same way), and 0 when all were
// posted: ownci status, gate, restate, supersede, queue and watch, through the commands' own entry
// points. A watcher whose post failed does not exit 75, 76 or 77: run-workflow.sh neither runs the
// workflow once more nor reads a judged result.
func TestAFailedPostEndsEachCommandNonZero(t *testing.T) {
	dir := t.TempDir()
	sel := filepath.Join(dir, "selection.tsv")
	writeFile(t, sel, "run\ta.yaml\tbuild\tlight\tbuild\t-\t-\tx\nrun\tw.yaml\tbuild\tlight\tbuild\t-\t-\tx\nrun\tw.yaml\ttest\tlight\ttest\t-\t-\tx\nrun\tv.yaml\ttest\tlight\ttest\t-\t-\tx\n")
	results := filepath.Join(dir, "results.tsv")
	writeFile(t, results, "a.yaml\tbuild\tsuccess\t1\tx\t1\tbuild\nw.yaml\tbuild\tsuccess\t1\tx\t1\tbuild\nw.yaml\ttest\tfailure\t1\tx\t1\ttest\nv.yaml\ttest\tsuccess\t1\tx\t1\ttest\n")
	two := `{"total_count":2,"statuses":[{"context":"build","state":"pending"},{"context":"test","state":"pending"}]}`
	commands := []struct {
		what  string
		posts int
		run   func(tok string) error
	}{
		{"status", 1, func(tok string) error {
			return runStatus([]string{"-sha", "s", "-context", "build", "-state", "success", "-token-file", tok})
		}},
		{"gate", 1, func(tok string) error { return runGate([]string{"-sha", "s", "-token-file", tok}) }},
		{"restate", 2, func(tok string) error {
			return runRestate([]string{"-select", sel, "-results", results, "-sha", "s", "-token-file", tok})
		}},
		{"supersede", 2, func(tok string) error {
			return runSupersede([]string{"-sha", "s", "-by", "n", "-token-file", tok})
		}},
		{"queue", 4, func(tok string) error {
			return runQueue([]string{"-select", sel, "-logdir", t.TempDir(), "-sha", "s", "-token-file", tok})
		}},
	}
	for _, c := range commands {
		f, tok := withGitHub(t, http.StatusUnprocessableEntity, two)
		if err := c.run(tok); err == nil {
			t.Errorf("ownci %s: every post failed and it ended without an error", c.what)
		}
		if len(f.posted) != c.posts {
			t.Errorf("ownci %s: %d posts tried, want each of its %d", c.what, len(f.posted), c.posts)
		}
		f, tok = withGitHub(t, http.StatusCreated, two)
		if err := c.run(tok); err != nil {
			t.Errorf("ownci %s: every post succeeded and it ended with %v", c.what, err)
		}
		if len(f.posted) != c.posts {
			t.Errorf("ownci %s: %d posts, want %d", c.what, len(f.posted), c.posts)
		}
	}

	// ownci watch -runner-error, as run-workflow.sh runs it (act not run): posted, it exits 77 and
	// the status is the runner's error by value; a post that failed makes it exit 1.
	wsel := filepath.Join(dir, "w-selection.tsv")
	writeFile(t, wsel, "run\tw.yaml\tunit\tlight\tunit\t-\t-\tx\n")
	watch := func(tok string) error {
		return runWatch([]string{"-select", wsel, "-workflow", "w.yaml", "-logdir", t.TempDir(), "-sha", "s", "-token-file", tok,
			"-pr", "9653", "-runner-error", "disk full, containers stayed 120 s"})
	}
	f, tok := withGitHub(t, http.StatusCreated, two)
	if err := watch(tok); !errors.Is(err, errRunnerError) {
		t.Errorf("ownci watch -runner-error, posted: %v, want the runner's error (exit 77)", err)
	}
	want := map[string]string{"context": "unit", "state": "error", "description": "runner error, not the change's: disk full, containers stayed 120 s; by hand: sh /opt/ownci/src/run-pr.sh 9653 w.yaml"}
	if len(f.posted) != 1 || f.posted[0]["context"] != want["context"] || f.posted[0]["state"] != want["state"] || f.posted[0]["description"] != want["description"] {
		t.Errorf("ownci watch -runner-error posted %v, want %v", f.posted, want)
	}
	f, tok = withGitHub(t, http.StatusUnprocessableEntity, two)
	err := watch(tok)
	if err == nil || errors.Is(err, errRunnerError) || !strings.Contains(err.Error(), "the statuses of unit could not be posted") {
		t.Errorf("ownci watch -runner-error, its post failed: %v, want exit 1 naming unit", err)
	}
	if len(f.posted) != 1 {
		t.Errorf("ownci watch -runner-error, its post failed: %d posts tried, want 1", len(f.posted))
	}

	// Only a context whose LAST post failed counts: a pending post that failed, then its result
	// posted, is on GitHub as written; the reverse is not.
	for _, c := range []struct {
		what  string
		codes []int
		ok    bool
	}{
		{"the pending post failed, the result was posted", []int{http.StatusUnprocessableEntity, http.StatusCreated}, true},
		{"the pending post was posted, the result failed", []int{http.StatusCreated, http.StatusUnprocessableEntity}, false},
	} {
		f, tok := withGitHub(t, http.StatusCreated, two)
		f.codes = c.codes
		w, _ := newFixtureWatcher(t, 2, &selJob{ID: "unit", Name: "unit", File: "w.yaml"})
		w.p = newPoster("o/r", "s", tok, false)
		e := &entry{job: w.jobs["unit"], context: "unit"}
		w.report(e, "pending", "running")
		w.report(e, "success", "success in 1s")
		if err := w.posted(nil); (err == nil) != c.ok {
			t.Errorf("%s: posted() = %v, want an error: %v", c.what, err, !c.ok)
		}
	}

	// A watcher of a try that would run once more (75): a post that failed ends it with exit 1.
	_, tok = withGitHub(t, http.StatusUnprocessableEntity, two)
	wdir := t.TempDir()
	w := runFor(t, wdir, 1, 1, chartTestsJobs, detectJobs()...)
	w.p = newPoster("o/r", "s", tok, false)
	err = w.finish(feed(t, w, "cleanup-stop-detect"), "")
	if err == nil || errors.Is(err, errRunAgain) || errors.Is(err, errRunnerError) || errors.Is(err, errDiskFull) {
		t.Errorf("a try whose posts failed: %v, want exit 1, not the run once more", err)
	}
	_, tok = withGitHub(t, http.StatusCreated, two)
	w = runFor(t, t.TempDir(), 1, 1, chartTestsJobs, detectJobs()...)
	w.p = newPoster("o/r", "s", tok, false)
	if err := w.finish(feed(t, w, "cleanup-stop-detect"), ""); !errors.Is(err, errRunAgain) {
		t.Errorf("the same try, posted: %v, want the run once more (75)", err)
	}
}
