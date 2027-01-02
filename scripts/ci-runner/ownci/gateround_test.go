package main

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// These tests hold that ci-gate judges the jobs selected for a head, not the statuses that happen to
// stand there.

// selectionOf is the selection of these jobs as ownci select prints it.
func selectionOf(jobs []selJob) string {
	or := func(l []string) string {
		if len(l) == 0 {
			return "-"
		}
		return strings.Join(l, ",")
	}
	var b strings.Builder
	for _, j := range jobs {
		fmt.Fprintf(&b, "run\t%s\t%s\tlight\t%s\t%s\t%s\tx\n", j.File, j.ID, j.Name, or(j.MatrixKeys), or(j.Needs))
	}
	return b.String()
}

// ended is the list with the end that ownci select -all gives it.
func ended(list string) string {
	return list + fmt.Sprintf("%s%d\n", listEnd, strings.Count(list, "\n"))
}

// takesOn writes what run-pr.sh writes into a run folder before it runs anything: the selection of the
// head, the part this run takes on, and the event. It is the path the gate is given.
func takesOn(t *testing.T, run string, all, own []selJob) string {
	t.Helper()
	write(t, filepath.Join(run, "selection-all.tsv"), ended("skip\tother.yaml\tj\tlight\tnot selected\t-\t-\tx\n"+selectionOf(all)), 0)
	write(t, filepath.Join(run, "selection.tsv"), selectionOf(own), 0)
	write(t, filepath.Join(run, "event.json"), "{}", 0)
	return filepath.Join(run, "selection-all.tsv")
}

// judgedBy is what ownci gate posts for this selection.
func judgedBy(t *testing.T, p *poster, selection string) (state, desc string) {
	t.Helper()
	all, err := p.latest()
	if err != nil {
		t.Fatal(err)
	}
	return judgeOf(selection, "ci-gate", time.Now().Add(-waitLimit).UnixMilli())(all)
}

// refused answers every status of one context with an error, for good.
type refused struct {
	next    http.RoundTripper
	context string
}

func (r refused) RoundTrip(q *http.Request) (*http.Response, error) {
	if q.Method == http.MethodPost {
		b, err := io.ReadAll(q.Body)
		if err != nil {
			return nil, err
		}
		if bytes.Contains(b, []byte(`"context":"`+r.context+`"`)) {
			return &http.Response{StatusCode: http.StatusForbidden, Header: http.Header{}, Body: io.NopCloser(strings.NewReader("{}"))}, nil
		}
		q.Body = io.NopCloser(bytes.NewReader(b))
	}
	return r.next.RoundTrip(q)
}

// The light workflows have ended green and the host check has no result: refused at the queue, it has no
// status at the head, or the green of an earlier round. Started or not, the gate waits for it.
func TestTheGateWaitsForASelectedCheckWithoutAStatusOfThisRound(t *testing.T) {
	now := time.Now()
	jobs := []selJob{{ID: "host", File: "host.yaml", Name: "host"}, {ID: "light", File: "light.yaml", Name: "light"}}
	green := func(j *selJob) []string {
		return []string{jobLine(j.ID, "{}", lineBegins), jobLine(j.ID, "{}", lineGreen)}
	}
	for _, old := range []bool{false, true} {
		for _, started := range []bool{false, true} {
			for _, end := range []string{lineGreen, lineFailed} {
				t.Run(fmt.Sprintf("an earlier green %v, started %v, ends %s", old, started, end[len(end)-9:]), func(t *testing.T) {
					page, ledgers, work := newCountedPage(), t.TempDir(), t.TempDir()
					process := func() *poster { return page.posterOf(t, ledgerIn(ledgers)) }
					if old {
						run := runIn(t, work, now.Add(-2*time.Hour))
						takesOn(t, run, jobs, jobs)
						queueAll(process(), jobs, run, "m", runStart(run))
						for i := range jobs {
							feedLines(tryOfRun(t, process(), run, 1, now.Add(-110*time.Minute), &jobs[i]), green(&jobs[i])...)
						}
						if s, d := judgedBy(t, process(), filepath.Join(run, "selection-all.tsv")); s != "success" {
							t.Fatalf("the earlier round: %s: %s", s, d)
						}
					}
					run := runIn(t, work, now.Add(-30*time.Minute))
					sel := takesOn(t, run, jobs, jobs)
					queue := process()
					queue.client = &http.Client{Transport: refused{page, "host"}}
					queueAll(queue, jobs, run, "m", runStart(run))
					if s := page.statuses["host"].State; s != map[bool]string{true: "success"}[old] {
						t.Fatalf("the pending was not refused: the host check says %q", s)
					}
					feedLines(tryOfRun(t, process(), run, 1, now.Add(-20*time.Minute), &jobs[1]), green(&jobs[1])...)
					var host *watcher
					if started {
						host = tryOfRun(t, process(), run, 1, now.Add(-20*time.Minute), &jobs[0])
						feedLines(host, jobLine("host", "{}", lineBegins))
					}
					results := filepath.Join(run, "results.tsv")
					if err := restate(process(), jobs, results); err != nil {
						t.Fatal(err)
					}
					if s, d := judgedBy(t, process(), sel); s != "pending" || !strings.Contains(d, "host") {
						t.Errorf("the host check has no result, the gate says %s: %s", s, d)
					}
					if !started {
						host = tryOfRun(t, process(), run, 1, now.Add(-10*time.Minute), &jobs[0])
						feedLines(host, jobLine("host", "{}", lineBegins))
					}
					feedLines(host, jobLine("host", "{}", end))
					if err := restate(process(), jobs, results); err != nil {
						t.Fatal(err)
					}
					want := map[string]string{lineGreen: "success", lineFailed: "failure"}[end]
					if s, d := judgedBy(t, process(), sel); s != want {
						t.Errorf("the host check has ended, the gate says %s: %s; want %s", s, d, want)
					}
				})
			}
		}
	}
}

// ranIn writes a run folder with results: "<file> <state>" of the job of each file ("": none yet).
func ranIn(t *testing.T, work string, began time.Time, all []selJob, states map[string]string) string {
	t.Helper()
	run := runIn(t, work, began)
	var own []selJob
	var rs strings.Builder
	for _, j := range all {
		s, ok := states[j.File]
		if !ok {
			continue
		}
		own = append(own, j)
		fmt.Fprintf(&rs, "%s\t\tstart\t0\t\t1\t\t%d\n", j.File, began.UnixMilli())
		if s != "" {
			fmt.Fprintf(&rs, "%s\t%s\t%s\t1\tx.log\t1\t%s\t%d\n", j.File, j.Name, s, j.ID, began.UnixMilli())
		}
	}
	write(t, filepath.Join(run, "results.tsv"), rs.String(), 0)
	return takesOn(t, run, all, own)
}

// A workflow's result counts from the newest run folder that took the workflow on: a run by name (a held
// install, relight.sh) completes the head's round, and its own gate judges the whole round too.
func TestTheGateTakesAResultFromTheRunThatHasTheWorkflow(t *testing.T) {
	now := time.Now()
	all := []selJob{{ID: "a", File: "a.yaml", Name: "a"}, {ID: "b", File: "b.yaml", Name: "b"}}
	type ran struct {
		ago    time.Duration
		states map[string]string
	}
	whole := func(a, b string) ran { return ran{2 * time.Hour, map[string]string{"a.yaml": a, "b.yaml": b}} }
	byName := func(b string) ran { return ran{time.Hour, map[string]string{"b.yaml": b}} }
	lost := ran{13 * time.Hour, map[string]string{"b.yaml": ""}}
	for name, c := range map[string]struct {
		runs   []ran
		listed bool // a newer folder that only listed the selection
		want   string
	}{
		"the whole run": {[]ran{whole("success", "success")}, false, "success"},
		"a folder that only listed the selection":   {[]ran{whole("success", "success")}, true, "success"},
		"the whole run has no result of b":          {[]ran{whole("success", "")}, false, "pending"},
		"a run by name has it":                      {[]ran{whole("success", ""), byName("success")}, false, "success"},
		"a run by name works on it":                 {[]ran{whole("success", "success"), byName("")}, false, "pending"},
		"a run by name passed what failed":          {[]ran{whole("success", "failure"), byName("success")}, false, "success"},
		"a result of an unknown name":               {[]ran{whole("success", "cancelled")}, false, "failure"},
		"a run by name failed what passed":          {[]ran{whole("success", "success"), byName("failure")}, false, "failure"},
		"a run by name, and no whole run here":      {[]ran{byName("success")}, false, "pending"},
		"a run by name was lost, the one before":    {[]ran{{14 * time.Hour, whole("success", "success").states}, lost}, false, "success"},
		"a run by name was lost, none before":       {[]ran{{14 * time.Hour, map[string]string{"a.yaml": "success"}}, lost}, false, "pending"},
		"a run by name was lost, a red one before":  {[]ran{{14 * time.Hour, whole("success", "failure").states}, lost}, false, "failure"},
		"no run here took anything on, only listed": {nil, true, "pending"},
	} {
		t.Run(name, func(t *testing.T) {
			page, work := newCountedPage(), t.TempDir()
			for _, j := range all { // a green stands for each, whoever wrote it
				page.put(commitStatus{Context: j.Name, State: "success"})
			}
			var sels []string
			for _, r := range c.runs {
				sels = append(sels, ranIn(t, work, now.Add(-r.ago), all, r.states))
			}
			if c.listed {
				sel := ranIn(t, work, now, all, whole("", "").states)
				if err := os.Remove(filepath.Join(filepath.Dir(sel), "event.json")); err != nil {
					t.Fatal(err)
				}
				sels = append(sels, sel)
			}
			for _, sel := range sels {
				if s, d := judgedBy(t, page.posterOf(t, nil), sel); s != c.want {
					t.Errorf("asked by %s: %s: %s; want %s", filepath.Base(filepath.Dir(sel)), s, d, c.want)
				}
			}
		})
	}
}

// Statuses of no selected job make the gate neither green nor red; the runner's own words do count.
func TestAStatusOfNoSelectedJobDecidesNothing(t *testing.T) {
	all := []selJob{
		{ID: "a", File: "a.yaml", Name: "a"}, {ID: "in", File: "in.yaml", Name: "install"},
		{ID: "leg", File: "m.yaml", Name: "leg ${{ matrix.k }}", MatrixKeys: []string{"k"}},
	}
	const leg = "leg 1"
	for name, c := range map[string]struct {
		statuses   map[string]string
		want, says string
	}{
		"all selected are green":       {map[string]string{"a": "success", leg: "success"}, "success", "all 2 "},
		"a stranger is red":            {map[string]string{"a": "success", leg: "success", "old": "failure"}, "success", "not selected: old failure"},
		"a stranger waits":             {map[string]string{"a": "success", leg: "success", "old": "pending"}, "success", "not selected: old pending"},
		"a stranger is green":          {map[string]string{leg: "success", "old": "success"}, "pending", "1 of 2 not ended: a"},
		"a combination has no status":  {map[string]string{"a": "success"}, "pending", "1 of 2 not ended: " + leg},
		"the install is red":           {map[string]string{"a": "success", leg: "success", "install": "failure"}, "success", "install: install failure"},
		"a selected one is red":        {map[string]string{"a": "error", leg: "success"}, "failure", "1 of 2 red: a"},
		"a secret was seen in a log":   {map[string]string{"a": "success", leg: "success", "ownci secret-leak": "failure"}, "failure", "ownci secret-leak"},
		"results are not in a ledger":  {map[string]string{"a": "success", leg: "success", markContext("a.yaml"): "error"}, "failure", markContext("a.yaml")},
		"a try works without a ledger": {map[string]string{"a": "success", leg: "success", markContext("a.yaml"): "pending"}, "pending", markContext("a.yaml")},
		"nothing stands at the commit": {nil, "pending", "2 of 2 not ended: a, " + leg},
	} {
		t.Run(name, func(t *testing.T) {
			page := newCountedPage()
			page.put(commitStatus{Context: "ci-gate", State: "failure"})
			for n, s := range c.statuses {
				page.put(commitStatus{Context: n, State: s})
			}
			sel := ranIn(t, t.TempDir(), time.Now(), all, map[string]string{"a.yaml": "success", "in.yaml": ""})
			run := filepath.Dir(sel)
			write(t, filepath.Join(run, "selection.tsv"), selectionOf([]selJob{all[0], all[2]}), 0)
			write(t, filepath.Join(run, skippedFile), selectionOf(all[1:2]), 0)
			write(t, filepath.Join(run, "results.tsv"), slurp(t, filepath.Join(run, "results.tsv"))+"m.yaml\t"+leg+"\tsuccess\t1\tx.log\t1\tleg\t1\n", 0)
			if s, d := judgedBy(t, page.posterOf(t, nil), sel); s != c.want || !strings.Contains(d, c.says) {
				t.Errorf("%s: %s; want %s with %q", s, d, c.want, c.says)
			}
		})
	}
}

// Without the selection nobody knows whether a check is missing: a red is a red, a green is none.
func TestWithoutTheSelectionTheGateIsNeverGreen(t *testing.T) {
	work := t.TempDir()
	cut := ranIn(t, work, time.Now(), []selJob{{ID: "a", File: "a.yaml", Name: "a"}}, map[string]string{"a.yaml": "success"})
	if err := os.Remove(filepath.Join(filepath.Dir(cut), "selection.tsv")); err != nil {
		t.Fatal(err)
	}
	empty := filepath.Join(work, "selection-all.tsv")
	write(t, empty, "", 0)
	for name, sel := range map[string]string{"none given": "", "no such file": filepath.Join(work, "run-x", "gone.tsv"), "a run's own is missing": cut} {
		for at, want := range map[string]string{"success": "pending", "pending": "pending", "failure": "failure"} {
			page := newCountedPage()
			page.put(commitStatus{Context: "a", State: at})
			if s, d := judgedBy(t, page.posterOf(t, nil), sel); s != want {
				t.Errorf("%s, a check is %s: the gate says %s: %s; want %s", name, at, s, d, want)
			}
		}
	}
	page := newCountedPage()
	page.put(commitStatus{Context: "a", State: "success"})
	if s, d := judgedBy(t, page.posterOf(t, nil), empty); s != "failure" {
		t.Errorf("nothing was selected: %s: %s; want failure, nothing was measured", s, d)
	}
}

// Both gates of a round are given its whole selection.
func TestRunPrGivesTheGateTheSelection(t *testing.T) {
	n := 0
	for _, l := range strings.Split(slurp(t, filepath.Join("..", "run-pr.sh")), "\n") {
		if !strings.HasPrefix(l, "ownci gate ") {
			continue
		}
		n++
		if !strings.Contains(l, `-select "$run/selection-all.tsv"`) {
			t.Errorf("a gate without the selection: %s", l)
		}
	}
	if n != 2 {
		t.Errorf("%d gates in run-pr.sh, want 2", n)
	}
}

// Job a is green in the first try and the workflow runs again, as another of its jobs failed in a setup
// step: while the second try works on a, the commit does not show the green of the first.
func TestTheGreenOfAnEarlierTryDoesNotStandWhileTheNextWorks(t *testing.T) {
	now := time.Now()
	page, ledgers := newCountedPage(), t.TempDir()
	a := &selJob{ID: "a", File: "w.yaml", Name: "a"}
	run := runFolder(t, now.Add(-30*time.Minute))
	queueAll(page.posterOf(t, ledgerIn(ledgers)), []selJob{*a}, run, "m", runStart(run))
	feedLines(tryOfRun(t, page.posterOf(t, ledgerIn(ledgers)), run, 1, now.Add(-20*time.Minute), a), jobLine("a", "{}", lineBegins), jobLine("a", "{}", lineGreen))
	feedLines(tryOfRun(t, page.posterOf(t, ledgerIn(ledgers)), run, 2, now.Add(-10*time.Minute), a), jobLine("a", "{}", lineBegins))
	if s := page.writes["a"]; !slices.Equal(s, []string{"pending", "success", "pending"}) {
		t.Errorf("written %v", s)
	}
}

// Two workflows share a check. The other one fails between this one's entry in the ledger and its post,
// which then covers the red with a pending: the look after the post writes the red again, although
// the ledger also says that a try of this run waited.
func TestTheLookAfterAPostWritesWhatAnotherRunChanged(t *testing.T) {
	now := time.Now()
	page, ledgers := newCountedPage(), t.TempDir()
	x := &selJob{ID: "x", File: "w.yaml", Name: "x"}
	n := 0
	led := &ledger{exchange: func(ps []share) ([]share, error) {
		got, err := recordParts(ledgers, "sha", ps)
		if n++; n == 1 && err == nil {
			_, err = recordParts(ledgers, "sha", []share{{"x", "v.yaml", now.UnixMilli(), "failure", "red"}})
			page.put(commitStatus{Context: "x", State: "failure"})
		}
		return got, err
	}}
	w := tryOfRun(t, page.posterOf(t, led), runFolder(t, now.Add(-time.Minute)), 1, now, x)
	w.shared = map[string][]string{"x": {"w.yaml", "v.yaml"}}
	feedLines(w, jobLine("x", "{}", lineBegins))
	if s := page.statuses["x"]; s.State != "failure" {
		t.Errorf("the other workflow is red, the commit says %s: %s", s.State, s.Description)
	}
}

// A head with more than a hundred statuses: a change on either page of them is seen.
func TestAChangeOnAnyPageOfTheStatusesIsSeen(t *testing.T) {
	t.Setenv("OWNCI_BUDGET_FILE", filepath.Join(t.TempDir(), "run", "budget"))
	page := newCountedPage()
	p := page.posterOf(t, nil)
	for i := range 130 {
		page.put(commitStatus{Context: fmt.Sprintf("c%03d", i), State: "success"})
	}
	for _, c := range []struct{ context, state, want string }{
		{"c120", "success", "success"}, {"c120", "failure", "failure"}, {"c120", "success", "success"}, {"c003", "pending", "pending"},
	} {
		page.put(commitStatus{Context: c.context, State: c.state})
		if g := gateOf(t, p); g != c.want {
			t.Errorf("%s is %s: %s, want %s", c.context, c.state, g, c.want)
		}
	}
	if page.unchanged == 0 {
		t.Error("no page was answered as unchanged")
	}
}
