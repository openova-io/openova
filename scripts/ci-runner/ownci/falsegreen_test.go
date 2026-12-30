package main

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Three ways a red was lost and the head, or a release chain, came out green.

// The first attempt: leg a failed in the check itself (it signed and did not attest), leg b in a
// setup step. What a signed is not listed again, so the second attempt's matrix holds b only.
func TestARealFailureIsNotDroppedByASmallerMatrix(t *testing.T) {
	const (
		a    = `{"ref":"a","digest":"1"}`
		b    = `{"ref":"b","digest":"2"}`
		ok   = `"msg":"Job succeeded","jobResult":"success"`
		fail = `"msg":"Job failed","jobResult":"failure"`
	)
	stage := jobLine("stage", "{}", ok)
	dir := t.TempDir()
	put(t, filepath.Join(dir, "selection.tsv"), "run\tr1-retry.yaml\tstage\tfull\tstage\t-\t-\tx\n"+
		"run\tr1-retry.yaml\tsign\tfull\t"+signName+"\t-\tstage\tx\n", 0o600)
	w := watcherFor(t, dir, "r1-retry.yaml", 1, 1, 100, signJobs()...)
	feedLines(w, stage,
		jobLine("sign", a, `"msg":"  ❌  Failure - Main Sign with the release key and attest [1s]"`), jobLine("sign", a, fail),
		jobLine("sign", b, `"msg":"  ❌  Failure - Main Install oras v1.2.2 [1s]"`), jobLine("sign", b, fail))
	if err := w.finish(1, ""); !errors.Is(err, errRunAgain) {
		t.Fatalf("attempt 1: %v, want the run again", err)
	}
	w = watcherFor(t, dir, "r1-retry.yaml", 2, 2, 100, signJobs()...)
	feedLines(w, stage, jobLine("sign", b, ok))
	if err := w.finish(0, ""); err != nil {
		t.Fatalf("attempt 2: %v", err)
	}
	if err := check(dir); err == nil {
		t.Error("the verdict of run-push.sh passed a combination that failed and never ran again")
	}
	code, out := chainVerdict(t, chainLog(t, chainDone, dir))
	if code != chainRed || !strings.Contains(out, "sign a@1: failure") {
		t.Errorf("chain-judge %d, want %d with the failed combination:\n%s", code, chainRed, out)
	}
	// A later attempt that ran the combination has the word, also when one after it did not.
	w = watcherFor(t, dir, "r1-retry.yaml", 2, 3, 100, signJobs()...)
	feedLines(w, stage, jobLine("sign", a, ok))
	if err := w.finish(0, ""); err != nil {
		t.Fatalf("attempt 3: %v", err)
	}
	w = watcherFor(t, dir, "r1-retry.yaml", 2, 4, 100, signJobs()...)
	feedLines(w, stage, jobLine("sign", b, ok))
	if err := w.finish(0, ""); err != nil {
		t.Fatalf("attempt 4: %v", err)
	}
	if err := check(dir); err != nil {
		t.Errorf("the combination passed in attempt 3: %v", err)
	}
}

// at is a poster to the same commit as p, with this ledger (nil: none).
func at(p *poster, led *ledger) *poster {
	q := newPoster("o/r", "sha", p.tokenFile, false)
	q.client, q.led = p.client, led
	return q
}

func gateOf(t *testing.T, p *poster) string {
	t.Helper()
	all, err := p.latest()
	if err != nil {
		t.Fatal(err)
	}
	s, _ := gateVerdict("ci-gate", all)
	return s
}

// The newer run's watcher does not reach the ledger and still runs: its pending stands at the
// commit only. The end of the older run leaves it, and the newer run's own end replaces it although
// the posting of its red was refused.
func TestAnOlderGreenDoesNotCoverThePendingOfANewerRun(t *testing.T) {
	older, newer := time.Now().Add(-time.Hour), time.Now().Add(-30*time.Minute)
	for name, led := range map[string]*ledger{"with the ledger": ledgerIn(t.TempDir()), "without": nil} {
		c, p := commitWith(t, older, nil)
		a := runOf(t, "", "x.yaml", older.UnixMilli())
		a.p = at(p, led)
		a.report(&entry{context: "x"}, "success", "success; log a.log")
		b := runOf(t, "", "x.yaml", newer.UnixMilli())
		b.p = at(p, nil)
		b.report(&entry{context: "x"}, "pending", "running")
		jobs, res := oneRun(t, "success", older.UnixMilli())
		if err := restate(at(p, led), jobs, res); err != nil {
			t.Fatal(err)
		}
		if g := gateOf(t, p); g != "pending" {
			t.Errorf("%s: the gate says %s while the newer run works", name, g)
		}
		c.refuse["x"] = true
		b.report(&entry{context: "x"}, "failure", "failure; log b.log")
		jobs, res = oneRun(t, "failure", newer.UnixMilli())
		if err := restate(at(p, led), jobs, res); err != nil {
			t.Fatal(err)
		}
		if g := gateOf(t, p); g != "failure" {
			t.Errorf("%s: the newer run failed and ended, the gate says %s", name, g)
		}
	}
}

// The newer run posts its red without the ledger and the older run's green comes after it. At its
// end the newer run reaches the ledger, which then has its red as the newest result.
func TestAGreenThatTheLedgerContradictsIsReplaced(t *testing.T) {
	older, newer := time.Now().Add(-time.Hour), time.Now().Add(-30*time.Minute)
	c, p := commitWith(t, older, nil)
	led := ledgerIn(t.TempDir())
	b := runOf(t, "", "x.yaml", newer.UnixMilli())
	b.p = at(p, nil)
	b.report(&entry{context: "x"}, "failure", "failure; log b.log")
	a := runOf(t, "", "x.yaml", older.UnixMilli())
	a.p = at(p, led)
	a.report(&entry{context: "x"}, "success", "success; log a.log")
	jobs, res := oneRun(t, "failure", newer.UnixMilli())
	for i := 0; i < 2; i++ { // run-pr.sh runs it twice
		if err := restate(at(p, led), jobs, res); err != nil {
			t.Fatal(err)
		}
	}
	if g := gateOf(t, p); g != "failure" {
		t.Errorf("the newest run failed, the gate says %s", g)
	}
	if c.posts["x"] != 3 {
		t.Errorf("%d postings, want the two reports and one repetition", c.posts["x"])
	}
}

// Which pending the result of a try that began at 1000 covers.
func TestAPendingGivesWayToItsOwnTryAndToANewerOne(t *testing.T) {
	long := "failed in the setup step " + strings.Repeat("x", 200)
	for name, c := range map[string]struct {
		desc, posted string
		want         bool
	}{
		"its own":                        {withTry("running", 1000), "2026-01-01T00:00:00Z", true},
		"its own, cut to GitHub's limit": {fitDescription(withTry(long, 1000)), "2026-01-01T00:00:00Z", true},
		"an older one's":                 {withTry("queued", 999), "2026-01-01T00:00:00Z", true},
		"a newer one's":                  {withTry("running", 1001), "1970-01-01T00:00:00Z", false},
		"names no try, posted later":     {"held", "2026-01-01T00:00:00Z", false},
		"names no try, posted before":    {"held", "1970-01-01T00:00:00Z", true},
	} {
		if got := mayCover(commitStatus{State: "pending", Description: c.desc, Updated: c.posted}, true, 1000); got != c.want {
			t.Errorf("%s: covered %v, want %v", name, got, c.want)
		}
	}
}

// A context two workflows share is made from its parts, but not over the pending of a newer run.
func TestASharedContextLeavesThePendingOfANewerRun(t *testing.T) {
	began := time.Now().Add(-time.Hour).UnixMilli()
	for name, c := range map[string]struct {
		try  int64
		want string
	}{"its own": {began, "success"}, "a newer run's": {began + 1000, "pending"}} {
		page, p := commitWith(t, time.Now(), map[string]string{"x": "pending"})
		page.statuses["x"]["description"] = withTry("running", c.try)
		p.led = ledgerIn(t.TempDir())
		_, res := oneRun(t, "success", began)
		write(t, res, slurp(t, res)+strings.Replace(slurp(t, res), "x.yaml", "y.yaml", 1), 0)
		if err := restate(p, []selJob{{ID: "x", File: "x.yaml", Name: "x"}, {ID: "x", File: "y.yaml", Name: "x"}}, res); err != nil {
			t.Fatal(err)
		}
		if got := page.statuses["x"]["state"]; got != c.want {
			t.Errorf("%s: the commit says %s, want %s", name, got, c.want)
		}
	}
}
