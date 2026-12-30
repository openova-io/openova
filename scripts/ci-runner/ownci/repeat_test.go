package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// These tests hold that every result reaches its commit: a ledger out of reach costs a run little,
// and a posting that failed is repeated.

// commitPage is the commit at the forge: it keeps the newest status of each context and refuses
// the next posting of a context in refuse.
type commitPage struct {
	statuses map[string]map[string]string
	refuse   map[string]bool
	posts    map[string]int // postings of each context, refused ones too
}

func (c *commitPage) RoundTrip(r *http.Request) (*http.Response, error) {
	code, out := http.StatusOK, any(nil)
	if r.Method == http.MethodPost {
		var s map[string]string
		if err := json.NewDecoder(r.Body).Decode(&s); err != nil {
			return nil, err
		}
		name := s["context"]
		c.posts[name]++
		if code = http.StatusCreated; c.refuse[name] {
			delete(c.refuse, name)
			code = http.StatusForbidden
		} else {
			s["updated_at"] = time.Now().UTC().Format(time.RFC3339)
			c.statuses[name] = s
		}
	} else {
		list := []map[string]string{}
		for _, s := range c.statuses {
			list = append(list, s)
		}
		out = map[string]any{"total_count": len(list), "statuses": list}
	}
	b, err := json.Marshal(out)
	return &http.Response{StatusCode: code, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(string(b)))}, err
}

// commitWith is a commit with these states, posted at that time, and a poster that posts to it.
func commitWith(t *testing.T, at time.Time, states map[string]string) (*commitPage, *poster) {
	t.Helper()
	c := &commitPage{statuses: map[string]map[string]string{}, refuse: map[string]bool{}, posts: map[string]int{}}
	for name, s := range states {
		c.statuses[name] = map[string]string{"context": name, "state": s, "updated_at": at.UTC().Format(time.RFC3339)}
	}
	token := filepath.Join(t.TempDir(), "t")
	write(t, token, "none", 0)
	p := newPoster("o/r", "sha", token, false)
	p.client = &http.Client{Transport: c}
	return c, p
}

func TestALedgerOutOfReachIsAskedOnceAndShortly(t *testing.T) {
	bin := t.TempDir()
	asked := filepath.Join(bin, "asked")
	ssh := "#!/bin/sh\necho x >> " + asked + "\nexec sleep 30\n"
	if err := os.WriteFile(filepath.Join(bin, "ssh"), []byte(ssh), 0o700); err != nil { //nolint:gosec // G306: a program of the test
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	machines := filepath.Join(bin, "machines")
	write(t, machines, "another-machine nowhere.invalid\n", 0)
	w := runOf(t, "", "a.yaml", 1000)
	w.p.led = newLedger(machines, "none", "sha")
	began := time.Now()
	say(w, "pending")
	say(w, "failure")
	if d := time.Since(began); d > 12*time.Second {
		t.Errorf("two reports waited %s for a ledger that does not answer", d.Round(time.Second))
	}
	wantPosted(t, w, "failure")
	if b, _ := os.ReadFile(asked); string(b) != "x\n" { //nolint:gosec // G304: a file of the test
		t.Errorf("it was asked %d times", len(b)/2)
	}
}

func TestALedgerOutOfReachIsLeftAloneForTheRestOfTheRun(t *testing.T) {
	w := runOf(t, "", "a.yaml", 1000)
	n := 0
	w.p.led = &ledger{exchange: func([]share) ([]share, error) { n++; return nil, errors.New("no answer") }}
	for i := 0; i < 3; i++ {
		say(w, "pending")
	}
	if n != 1 {
		t.Errorf("asked %d times", n)
	}
}

// oneRun is a run of x.yaml whose job x ended with the state, begun at that time.
func oneRun(t *testing.T, state string, began int64) ([]selJob, string) {
	t.Helper()
	res := filepath.Join(t.TempDir(), "results.tsv")
	write(t, res, fmt.Sprintf("x.yaml\tx\t%s\t1\tx.log\t1\tx\t%d\n", state, began), 0)
	return []selJob{{ID: "x", File: "x.yaml", Name: "x"}}, res
}

func TestAFailedPostingIsRepeatedAtTheEndOfTheRun(t *testing.T) {
	began := time.Now().Add(-time.Minute)
	c, p := commitWith(t, began, map[string]string{"x": "pending"})
	c.statuses["x"]["description"] = withTry("running", began.UnixMilli())
	c.refuse["x"] = true
	p.led = ledgerIn(t.TempDir())
	w := runOf(t, "", "x.yaml", began.UnixMilli())
	w.p = p
	w.report(&entry{context: "x"}, "failure", "failure in 1s; log x.log")
	if got := c.statuses["x"]["state"]; got != "pending" {
		t.Fatalf("the refused posting stands: %s", got)
	}
	jobs, res := oneRun(t, "failure", began.UnixMilli())
	for i := 0; i < 2; i++ { // run-pr.sh runs it twice
		if !restateNewest(p, jobs, res) {
			t.Fatal("not restated from the ledger")
		}
	}
	if s := c.statuses["x"]; s["state"] != "failure" || !strings.Contains(s["description"], "x.log") {
		t.Errorf("the commit says %v, want the failure with its log", s)
	}
	if c.posts["x"] != 2 {
		t.Errorf("%d postings, want the refused one and its repetition", c.posts["x"])
	}
}

// Two runs of one head, and the newer one does not reach the ledger: its red stands at the commit
// only. The end of the older run finds its own green in the ledger and leaves the red, and the
// gate stays red, also after the newer run has ended.
func TestAnOlderGreenInTheLedgerDoesNotCoverTheRedOfARunWithoutIt(t *testing.T) {
	older, newer := time.Now().Add(-time.Hour), time.Now().Add(-30*time.Minute)
	c, p := commitWith(t, older, nil)
	p.led = ledgerIn(t.TempDir())
	w := runOf(t, "", "x.yaml", older.UnixMilli())
	w.p = p
	w.report(&entry{context: "x"}, "success", "success in 1s; log x.log")
	alone := newPoster("o/r", "sha", p.tokenFile, false)
	alone.client = p.client
	again := runOf(t, "", "x.yaml", newer.UnixMilli())
	again.p = alone
	again.report(&entry{context: "x"}, "failure", "failure in 1s; log x-again.log")
	wantRed := func(when string) {
		t.Helper()
		if got := c.statuses["x"]["state"]; got != "failure" {
			t.Errorf("%s: the commit says %s, want the newer failure", when, got)
		}
		all, err := p.latest()
		if err != nil {
			t.Fatal(err)
		}
		if got, _ := gateVerdict("ci-gate", all); got != "failure" {
			t.Errorf("%s: the gate says %s, want failure", when, got)
		}
	}
	wantRed("before the older run ends")
	jobs, res := oneRun(t, "success", older.UnixMilli())
	if err := restate(p, jobs, res); err != nil {
		t.Fatal(err)
	}
	wantRed("the older run has ended")
	jobs, res = oneRun(t, "failure", newer.UnixMilli())
	if err := restate(alone, jobs, res); err != nil {
		t.Fatal(err)
	}
	wantRed("the newer run has ended")
}

// What the end of a run posts from the ledger over what stands at the commit. The run's try began
// an hour ago; again is the state of a try the ledger has that began half an hour ago.
func TestWhatTheEndOfARunPostsFromTheLedger(t *testing.T) {
	began := time.Now().Add(-time.Hour)
	again := began.Add(30 * time.Minute)
	for name, c := range map[string]struct {
		mine, again, stands string
		at                  time.Time
		want                string
	}{
		"nothing stands":                       {"success", "", "", began, "success"},
		"the result of an earlier try":         {"success", "", "failure", began.Add(-time.Minute), "success"},
		"a result of nobody in the ledger":     {"success", "", "failure", began.Add(time.Minute), "failure"},
		"this run's stale post over the newer": {"failure", "success", "failure", again.Add(time.Minute), "success"},
		"a third run's red over the newer":     {"success", "success", "failure", again.Add(time.Minute), "failure"},
	} {
		states := map[string]string{}
		if c.stands != "" {
			states["x"] = c.stands
		}
		page, p := commitWith(t, c.at, states)
		p.led = ledgerIn(t.TempDir())
		if c.again != "" {
			if _, ok := p.led.record([]share{{"x", "x.yaml", again.UnixMilli(), c.again, "the run again"}}); !ok {
				t.Fatal("not recorded")
			}
		}
		jobs, res := oneRun(t, c.mine, began.UnixMilli())
		if !restateNewest(p, jobs, res) {
			t.Fatal("not restated from the ledger")
		}
		if got := page.statuses["x"]["state"]; got != c.want {
			t.Errorf("%s: the commit says %s, want %s", name, got, c.want)
		}
	}
}
