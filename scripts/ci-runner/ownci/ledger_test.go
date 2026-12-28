package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"
)

// These tests hold what a commit's status must say when two runs of one head write it: a workflow
// was run again by name and ended green while the head's whole run still went on, and the whole
// run's end posted its own older error over it. The result of the try that started last counts.

const sharedName = "validate + fmt + test"

// ledgerIn is a ledger in a folder of the test, as the home machine's.
func ledgerIn(dir string) *ledger {
	return &ledger{pause: time.Minute, exchange: func(ps []share) ([]share, error) { return recordParts(dir, "sha", ps) }}
}

// runOf is a watcher of workflow wf in a run folder of its own, on the ledger in dir. shared are
// the workflows that have a job of that name.
func runOf(t *testing.T, dir, wf string, began int64, shared ...string) *watcher {
	t.Helper()
	w, _ := newFixtureWatcher(t, 1)
	w.workflow, w.began, w.p.led = wf, began, ledgerIn(dir)
	if len(shared) > 0 {
		w.shared = map[string][]string{sharedName: shared}
	}
	return w
}

func say(w *watcher, state string) {
	w.report(&entry{context: sharedName}, state, w.workflow+" of "+fmt.Sprint(w.began)+" "+state)
}

func wantPosted(t *testing.T, w *watcher, state string) {
	t.Helper()
	if got := w.p.lastPosted(sharedName); !strings.HasPrefix(got, state+": ") {
		t.Fatalf("posted %q, want %s", got, state)
	}
}

func TestAnOlderErrorDoesNotCoverTheNewerResult(t *testing.T) {
	dir := t.TempDir()
	whole, again := runOf(t, dir, "a.yaml", 1000), runOf(t, dir, "a.yaml", 2000)
	say(whole, "pending")
	say(again, "pending")
	say(again, "success")
	wantPosted(t, again, "success")
	say(whole, "error") // the whole run ends last
	wantPosted(t, whole, "success")
	third := runOf(t, dir, "a.yaml", 3000)
	say(third, "failure") // a newer failure counts, as a newer success does
	wantPosted(t, third, "failure")
}

func TestANewerSuccessDoesNotCoverAnotherWorkflowsPart(t *testing.T) {
	dir := t.TempDir()
	shared := []string{"a.yaml", "b.yaml"}
	b := runOf(t, dir, "b.yaml", 1000, shared...)
	again := runOf(t, dir, "a.yaml", 2000, shared...)
	say(again, "success") // nothing is known of b.yaml yet
	wantPosted(t, again, "pending")
	say(b, "failure")
	wantPosted(t, b, "failure")
	say(again, "success")
	wantPosted(t, again, "failure")
	say(runOf(t, dir, "b.yaml", 3000, shared...), "success")
	say(again, "success")
	wantPosted(t, again, "success")
}

func TestWhichResultIsTheNewer(t *testing.T) {
	for _, c := range []struct {
		name      string
		old, next share
		want      bool
	}{
		{"a later result", share{Start: 1, State: "error"}, share{Start: 2, State: "success"}, true},
		{"an older result", share{Start: 2, State: "success"}, share{Start: 1, State: "error"}, false},
		{"the same try again", share{Start: 1, State: "success"}, share{Start: 1, State: "failure"}, true},
		{"pending of a later try", share{Start: 1, State: "error"}, share{Start: 2, State: "pending"}, true},
		{"pending of the same try", share{Start: 1, State: "error"}, share{Start: 1, State: "pending"}, false},
		{"a result over a later try that only waits", share{Start: 2, State: "pending"}, share{Start: 1, State: "error"}, false},
		{"the result of the try that waits", share{Start: 1, State: "pending"}, share{Start: 1, State: "error"}, true},
	} {
		shown := shownParts(mergeParts([]share{c.old}, []share{c.next}))
		want := c.old
		if c.want {
			want = c.next
		}
		if len(shown) != 1 || shown[0] != want {
			t.Errorf("%s: %v counts, want %v", c.name, shown, want)
		}
	}
}

func notPosted(t *testing.T, w *watcher, state string) {
	t.Helper()
	if got := w.p.lastPosted(sharedName); strings.HasPrefix(got, state+": ") {
		t.Fatalf("posted %q", got)
	}
}

// The whole run still goes on, its re-run ended red, a second re-run waits: the older green of
// the whole run must not come out, neither now nor when the second re-run has ended.
func TestAnOlderGreenDoesNotCoverANewerRedBehindAWaitingTry(t *testing.T) {
	dir := t.TempDir()
	whole, second, third := runOf(t, dir, "a.yaml", 1000), runOf(t, dir, "a.yaml", 2000), runOf(t, dir, "a.yaml", 3000)
	say(whole, "pending")
	say(second, "pending")
	say(second, "failure")
	say(third, "pending")
	say(whole, "success")
	notPosted(t, whole, "success")
	wantPosted(t, whole, "pending") // the third try goes on
	say(third, "failure")
	say(whole, "success")
	wantPosted(t, whole, "failure")
}

// The end of the whole run (ownci restate, directly before ownci gate) of a context two workflows
// share brings no old green back.
func TestRestateBringsNoOldGreenBack(t *testing.T) {
	dir := t.TempDir()
	both := []string{"a.yaml", "b.yaml"}
	say(runOf(t, dir, "a.yaml", 1000, both...), "success")
	say(runOf(t, dir, "b.yaml", 1000, both...), "success")
	say(runOf(t, dir, "a.yaml", 2000, both...), "failure")
	say(runOf(t, dir, "a.yaml", 3000, both...), "pending")
	jobs := []selJob{{ID: "a", File: "a.yaml", Name: sharedName}, {ID: "b", File: "b.yaml", Name: sharedName}}
	res := filepath.Join(t.TempDir(), "results.tsv")
	write(t, res, "a.yaml\t"+sharedName+"\tsuccess\t1\tl\t1\ta\t1000\nb.yaml\t"+sharedName+"\tsuccess\t1\tl\t1\tb\t1000\n", 0)
	p := newPoster("o/r", "sha", "", true)
	p.led = ledgerIn(dir)
	if !restateNewest(p, jobs, res) {
		t.Fatal("not restated from the ledger")
	}
	if got := p.lastPosted(sharedName); !strings.HasPrefix(got, "pending: ") {
		t.Errorf("posted %q, want pending: a later try goes on", got)
	}
}

// A second writer moves the ledger between this one's look and its post: it posts once more.
func TestAPostThatWasOvertakenIsRepeated(t *testing.T) {
	dir := t.TempDir()
	w := runOf(t, dir, "a.yaml", 1000)
	n := 0
	w.p.led.exchange = func(ps []share) ([]share, error) {
		got, err := recordParts(dir, "sha", ps)
		if n++; n == 1 && err == nil {
			_, err = recordParts(dir, "sha", []share{{sharedName, "a.yaml", 2000, "success", "the run again"}})
		}
		return got, err
	}
	say(w, "error")
	wantPosted(t, w, "success")
}

func TestALedgerThatDoesNotAnswerStopsNoStatus(t *testing.T) {
	w := runOf(t, "", "a.yaml", 1000)
	n := 0
	w.p.led.exchange = func([]share) ([]share, error) { n++; return nil, errors.New("no answer") }
	say(w, "pending")
	say(w, "failure")
	wantPosted(t, w, "failure")
	if n != 1 {
		t.Errorf("a ledger that does not answer was asked %d times in a minute", n)
	}
}

func TestTheEndOfARunRepairsAStalePost(t *testing.T) {
	dir := t.TempDir()
	say(runOf(t, dir, "a.yaml", 2000), "success")
	jobs := []selJob{{ID: "a", File: "a.yaml", Name: sharedName}, {ID: "x", File: "x.yaml", Name: "x"}}
	res := filepath.Join(t.TempDir(), "results.tsv")
	write(t, res, "a.yaml\t"+sharedName+"\terror\t1\tl\t1\ta\t1000\nx.yaml\tx\tsuccess\t1\tl\t1\tx\t1000\n", 0)
	p := newPoster("o/r", "sha", "", true)
	p.led = ledgerIn(dir)
	if !restateNewest(p, jobs, res) {
		t.Fatal("not restated from the ledger")
	}
	if got := p.lastPosted(sharedName); !strings.HasPrefix(got, "success: ") {
		t.Errorf("posted %q, want the newer success", got)
	}
	if got := p.lastPosted("x"); got != "" {
		t.Errorf("a context that is right was posted again: %q", got)
	}
}

// The end of a run records what the latest try says, with that try's start: a combination only the
// first try had is no waiting part once the second ended green, and is one while it goes on; a
// matrix job that was never expanded is recorded under the template it is posted under.
func TestTheEndOfARunRecordsWhatTheLatestTrySays(t *testing.T) {
	jobs := []selJob{{ID: "sign", File: "a.yaml", Name: signName}, {ID: "report", File: "a.yaml", Name: "report ${{ matrix.p }}"}}
	lines := "a.yaml\t\tstart\t0\t\t1\t\t1000\na.yaml\tsign a\tsuccess\t1\tl\t1\tsign\t1000\n" +
		"a.yaml\tsign b\tpending\t1\tl\t1\tsign\t1000\na.yaml\t\tskipped\t0\tl\t1\treport\t1000\n" +
		"a.yaml\t\tstart\t0\t\t2\t\t2000\na.yaml\tsign b\tsuccess\t1\tl\t2\tsign\t2000\n"
	const report = "report ${{ matrix.p }}"
	for more, want := range map[string]string{
		"": report + " pending 2000, sign a pending 2000, sign b success 2000",
		"a.yaml\t\tsuccess\t0\tl\t2\treport\t2000\na.yaml\t\tend\t0\t\t2\t\t2000\n": report + " success 2000, sign b success 2000",
	} {
		dir := t.TempDir()
		res := filepath.Join(t.TempDir(), "results.tsv")
		write(t, res, lines+more, 0)
		p := newPoster("o/r", "sha", "", true)
		p.led = ledgerIn(dir)
		if !restateNewest(p, jobs, res) {
			t.Fatal("not restated from the ledger")
		}
		parts, err := changeLedger(dir, "sha", func(have []share) []share { return have })
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, e := range parts {
			got = append(got, fmt.Sprintf("%s %s %d", e.Context, e.State, e.Start))
		}
		sort.Strings(got)
		if strings.Join(got, ", ") != want {
			t.Errorf("after %q the ledger holds %s\nwant %s", more, strings.Join(got, ", "), want)
		}
	}
}

func TestAResultLineCarriesTheStartOfItsTry(t *testing.T) {
	w, dir := newFixtureWatcher(t, 1)
	w.began, w.try = 1234, 2
	w.result("", "", "start", 0, "")
	started, try, began, err := triesOf(filepath.Join(dir, "results.tsv"), "w.yaml")
	if err != nil || !started || try != 2 || began != 1234 {
		t.Errorf("started %v try %d began %d %v", started, try, began, err)
	}
	if got := runStart("/x/run-20261227T101112Z-77"); got != time.Date(2026, 12, 27, 10, 11, 12, 0, time.UTC).UnixMilli() {
		t.Errorf("the run's start: %d", got)
	}
}

func TestOldLedgersAreSwept(t *testing.T) {
	dir := t.TempDir()
	old := filepath.Join(dir, "old.tsv")
	write(t, old, "", 2*ledgerKeep)
	if _, err := recordParts(dir, "new", []share{{"c", "a.yaml", 1, "success", "d"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(old); !os.IsNotExist(err) {
		t.Error("the ledger of a commit nobody wrote for two months is still there")
	}
}
