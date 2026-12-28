package main

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A try that was killed while it waited holds its context pending: the wait ends after a limit,
// and the newest result behind it counts again, a red one as much as a green one.

const killedStart, limitTime = 3000, 5000 // the killed try began before the time the limit gives

func settleIn(t *testing.T, dir string, shared map[string][]string, keep map[string]bool, gate func() error) *poster {
	t.Helper()
	p := newPoster("o/r", "sha", "", true)
	if err := settle(p, dir, shared, keep, limitTime, gate); err != nil {
		t.Fatal(err)
	}
	return p
}

func partsIn(t *testing.T, dir string, parts ...share) {
	t.Helper()
	if _, err := recordParts(dir, "sha", parts); err != nil {
		t.Fatal(err)
	}
}

func TestAKilledTryDoesNotHoldTheGateForEver(t *testing.T) {
	waiting := share{sharedName, "a.yaml", killedStart, "pending", "waits"}
	both := map[string][]string{sharedName: {"a.yaml", "b.yaml"}}
	for _, c := range []struct {
		name   string
		parts  []share
		shared map[string][]string
		keep   map[string]bool
		want   string // "": nothing is posted
	}{
		{"the newest result behind it is red, an older one was green",
			[]share{{sharedName, "a.yaml", 2000, "failure", "red"}, {sharedName, "a.yaml", 1000, "success", "green"}, waiting}, nil, nil, "failure: "},
		{"the newest result behind it is green", []share{{sharedName, "a.yaml", 2000, "success", "green"}, waiting}, nil, nil, "success: "},
		{"no result behind it", []share{waiting}, nil, nil, "error: "},
		{"it waits not that long yet", []share{{sharedName, "a.yaml", 2000, "success", "green"}, {sharedName, "a.yaml", limitTime, "pending", "waits"}}, nil, nil, ""},
		{"an install check, which the gate does not judge", []share{waiting}, nil, map[string]bool{sharedName: true}, ""},
		{"the other workflow of a shared context has no entry",
			[]share{{sharedName, "a.yaml", 2000, "success", "green"}, waiting}, both, nil, "pending: "},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir, gates := t.TempDir(), 0
			partsIn(t, dir, c.parts...)
			gate := func() error { gates++; return nil }
			p := settleIn(t, dir, c.shared, c.keep, gate)
			got := p.lastPosted(sharedName)
			if c.want == "" && got != "" || !strings.HasPrefix(got, c.want) {
				t.Errorf("posted %q, want %q", got, c.want)
			}
			if (c.want != "") != (gates == 1) {
				t.Errorf("the gate was judged %d times", gates)
			}
			// The next poll finds nothing to do.
			if got := settleIn(t, dir, c.shared, c.keep, gate).lastPosted(sharedName); got != "" {
				t.Errorf("the next poll posted %q", got)
			}
		})
	}
}

func TestATryThatWasAliveAfterAllStillCounts(t *testing.T) {
	dir := t.TempDir()
	try := runOf(t, dir, "a.yaml", killedStart)
	say(try, "pending")
	settleIn(t, dir, nil, nil, func() error { return nil })
	say(try, "success")
	wantPosted(t, try, "success")
}

func TestASettleThatCouldNotPostIsDoneAgain(t *testing.T) {
	dir := t.TempDir()
	partsIn(t, dir, share{sharedName, "a.yaml", killedStart, "pending", "waits"})
	path := filepath.Join(dir, "sha.tsv")
	before, err := os.ReadFile(path) //nolint:gosec // G304: a file of this test
	if err != nil {
		t.Fatal(err)
	}
	noToken := newPoster("o/r", "sha", filepath.Join(dir, "missing"), false)
	noGate := newPoster("o/r", "sha", "", true)
	for name, err := range map[string]error{
		"the status": settle(noToken, dir, nil, nil, limitTime, func() error { return nil }),
		"the gate":   settle(noGate, dir, nil, nil, limitTime, func() error { return errors.New("no answer") }),
	} {
		if err == nil {
			t.Errorf("%s was not posted and nobody hears of it", name)
		}
	}
	if after, _ := os.ReadFile(path); string(after) != string(before) { //nolint:gosec // G304: a file of this test
		t.Errorf("the wait left the ledger although nothing was posted: %q", after)
	}
}

// A second re-run begins between the settle's look and its write: it goes on, so its wait shows.
func TestATryThatBeginsMeanwhileIsNotSettled(t *testing.T) {
	dir := t.TempDir()
	partsIn(t, dir, share{sharedName, "a.yaml", 2000, "success", "green"}, share{sharedName, "a.yaml", killedStart, "pending", "waits"})
	n := 0
	p := settleIn(t, dir, nil, nil, func() error {
		if n++; n == 1 {
			partsIn(t, dir, share{sharedName, "a.yaml", limitTime + 1, "pending", "again"})
		}
		return nil
	})
	if got := p.lastPosted(sharedName); !strings.HasPrefix(got, "pending: ") {
		t.Errorf("posted %q, want pending", got)
	}
}
