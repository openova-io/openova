package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// poll.sh calls ownci supersede and ownci settle itself, one after another: with GitHub's budget
// spent they are refused at once, or that machine starts no run until the budget returns.

// asDefault answers, as the forge, every client that names no transport of its own (newPoster's).
type asDefault struct{ f *forge }

func (a asDefault) RoundTrip(r *http.Request) (*http.Response, error) {
	rec := httptest.NewRecorder()
	a.f.ServeHTTP(rec, r)
	return rec.Result(), nil
}

// spentLab: GitHub refuses the first call for its spent budget, which returns in an hour.
func spentLab(t *testing.T) (*forge, *clock, string) {
	t.Helper()
	f := &forge{answers: []refusal{{http.StatusForbidden, budget(0, testStart.Add(time.Hour))}}}
	p, c := budgetLab(t, f)
	before := http.DefaultTransport
	http.DefaultTransport = asDefault{f}
	t.Cleanup(func() { http.DefaultTransport = before })
	return f, c, p.tokenFile
}

func wantRefusedAtOnce(t *testing.T, err error, f *forge, c *clock) {
	t.Helper()
	if err == nil {
		t.Error("the refused status is no error: the poller hears nothing of it")
	}
	if len(c.waits) != 0 || f.calls != 1 || len(f.posts) != 0 {
		t.Errorf("waits %v, calls %d, written %v; want no wait and one call", c.waits, f.calls, f.posts)
	}
}

func TestSupersedeDoesNotWaitForASpentBudget(t *testing.T) {
	f, c, token := spentLab(t)
	err := runSupersede([]string{"-repo", "o/r", "-sha", "old", "-by", "new", "-token-file", token})
	wantRefusedAtOnce(t, err, f, c)
}

func TestSettleDoesNotWaitForASpentBudget(t *testing.T) {
	f, c, token := spentLab(t)
	dir := t.TempDir()
	partsIn(t, dir, share{sharedName, "a.yaml", killedStart, "pending", "waits"})
	sel, led := filepath.Join(t.TempDir(), "selection.tsv"), filepath.Join(dir, "sha.tsv")
	write(t, sel, "", 0)
	before, err := os.ReadFile(led) //nolint:gosec // G304: a file of this test
	if err != nil {
		t.Fatal(err)
	}
	err = runSettle([]string{"-repo", "o/r", "-sha", "sha", "-select", sel, "-dir", dir, "-token-file", token})
	wantRefusedAtOnce(t, err, f, c)
	// The wait is still in the ledger, so the next poll settles it.
	if after, _ := os.ReadFile(led); string(after) != string(before) { //nolint:gosec // G304: a file of this test
		t.Errorf("the ledger changed although nothing was posted: %q", after)
	}
}

// Every other caller keeps what newPoster gives: its status is late, never lost.
func TestAPosterAsMadeWaitsForASpentBudget(t *testing.T) {
	f, c, token := spentLab(t)
	if err := newPoster("o/r", "sha", token, false).post("x", "success", "d", ""); err != nil {
		t.Fatal(err)
	}
	if len(c.waits) != 1 || c.waits[0] != time.Hour+testJitter || len(f.posts) != 1 {
		t.Errorf("waits %v, written %v; want one wait of 1h0m5s and one status", c.waits, f.posts)
	}
}
