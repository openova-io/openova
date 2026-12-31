package main

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// These tests hold what a whole round costs of the login's hourly budget at GitHub, 5,000 calls for
// all machines together.

const (
	// roundLimit is the most calls a round of 47 checks may cost.
	roundLimit = 100
	// runPrReads are the calls run-pr.sh makes itself with gh: the pull request, the repository, and
	// the pull request once more when GitHub's merge commit is of an older main.
	runPrReads = 3
)

// countedPage is a commit at GitHub that counts what is asked of it. A read whose If-None-Match names
// what the page still is gets 304 and costs nothing (measured on 31 December: x-ratelimit-used did
// not move over three of them).
type countedPage struct {
	mu        sync.Mutex
	statuses  map[string]commitStatus
	order     []string            // contexts, in the order they came
	writes    map[string][]string // states written, by context
	reads     int                 // answered 200: each costs a call
	unchanged int                 // answered 304
	noTags    bool                // answers carry no ETag
	next      []refusal           // answers of the next calls; a zero code is an ordinary answer
}

func newCountedPage() *countedPage {
	return &countedPage{statuses: map[string]commitStatus{}, writes: map[string][]string{}}
}

func (c *countedPage) RoundTrip(r *http.Request) (*http.Response, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	answer := func(code int, h map[string]string, body []byte) *http.Response {
		out := &http.Response{StatusCode: code, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(string(body)))}
		for k, v := range h {
			out.Header.Set(k, v)
		}
		return out
	}
	if len(c.next) > 0 {
		a := c.next[0]
		c.next = c.next[1:]
		if a.code != 0 {
			return answer(a.code, a.header, nil), nil
		}
	}
	if r.Method == http.MethodPost {
		var s commitStatus
		if err := json.NewDecoder(r.Body).Decode(&s); err != nil {
			return nil, err
		}
		s.Updated = time.Now().UTC().Format(time.RFC3339)
		c.put(s)
		c.writes[s.Context] = append(c.writes[s.Context], s.State)
		return answer(http.StatusCreated, nil, nil), nil
	}
	list := []commitStatus{}
	for _, n := range c.order {
		list = append(list, c.statuses[n])
	}
	page := 1
	_, _ = fmt.Sscan(r.URL.Query().Get("page"), &page)
	total := len(list)
	list = list[min((page-1)*100, total):min(page*100, total)]
	b, err := json.Marshal(map[string]any{"total_count": total, "statuses": list})
	if err != nil {
		return nil, err
	}
	tag := fmt.Sprintf(`W/"%x"`, sha256.Sum256(b))
	if r.Header.Get("If-None-Match") == tag {
		c.unchanged++
		return answer(http.StatusNotModified, nil, nil), nil
	}
	c.reads++
	h := map[string]string{"ETag": tag}
	if c.noTags {
		h = nil
	}
	return answer(http.StatusOK, h, b), nil
}

func (c *countedPage) put(s commitStatus) {
	if _, ok := c.statuses[s.Context]; !ok {
		c.order = append(c.order, s.Context)
	}
	c.statuses[s.Context] = s
}

// posterOf is a poster of one more process of the run: all of them share the commit, the machine's
// folder and the ledger.
func (c *countedPage) posterOf(t *testing.T, led *ledger) *poster {
	t.Helper()
	token := filepath.Join(t.TempDir(), "t")
	write(t, token, "none", 0)
	p := newPoster("o/r", "sha", token, false)
	p.client, p.led = &http.Client{Transport: c}, led
	return p
}

// runFolder is a run folder with the name run-pr.sh gives it, of a run that began then.
func runFolder(t *testing.T, began time.Time) string {
	t.Helper()
	return runIn(t, t.TempDir(), began)
}

// runIn is runFolder among the other run folders of a head.
func runIn(t *testing.T, work string, began time.Time) string {
	t.Helper()
	run := filepath.Join(work, "run-"+began.UTC().Format("20060102T150405Z")+"-1")
	if err := os.MkdirAll(filepath.Join(run, "state"), 0o750); err != nil {
		t.Fatal(err)
	}
	return run
}

// tryOfRun is the watcher of one try in a run folder, as runWatch makes it.
func tryOfRun(t *testing.T, p *poster, run string, try int, began time.Time, jobs ...*selJob) *watcher {
	t.Helper()
	w := watcherFor(t, run, jobs[0].File, try, try, 100, jobs...)
	w.p, w.began = p, began.UnixMilli()
	w.result("", "", "start", 0, "")
	return w
}

const (
	lineBegins = `"msg":"⭐ Run Set up job"`
	lineGreen  = `"msg":"Job succeeded","jobResult":"success"`
	lineFailed = `"msg":"Job failed","jobResult":"failure"`
	lineSetup  = `"msg":"  ❌  Failure - Main Install oras v1.2.2 [1s]"`
)

// The round of a head as it was counted on 30 December: 47 contexts, of them 34 checks whose names
// are known before they run, 7 combinations of a matrix, 5 jobs act skips, and ci-gate. One workflow
// fails in a setup step and runs once more. That round cost 124 writes and 8 reads of the statuses.
func TestARoundOf47ChecksCostsAtMost100Calls(t *testing.T) {
	t.Setenv("OWNCI_BUDGET_FILE", filepath.Join(t.TempDir(), "run", "budget"))
	c := newCountedPage()
	ledgers := t.TempDir()
	process := func() *poster { return c.posterOf(t, ledgerIn(ledgers)) }
	now := time.Now()
	run := runFolder(t, now.Add(-10*time.Minute))
	var named, skipped []*selJob
	for i := range 34 {
		named = append(named, &selJob{File: fmt.Sprintf("n%02d.yaml", i), ID: "j", Name: fmt.Sprintf("check %02d", i)})
	}
	for i := range 5 {
		skipped = append(skipped, &selJob{File: fmt.Sprintf("s%d.yaml", i), ID: "j", Name: fmt.Sprintf("skipped %d ${{ matrix.k }}", i), MatrixKeys: []string{"k"}})
	}
	legs := &selJob{File: "legs.yaml", ID: "j", Name: "leg", MatrixKeys: []string{"k"}}
	var all []selJob
	for _, j := range slices.Concat(named, skipped, []*selJob{legs}) {
		all = append(all, *j)
	}
	sel := takesOn(t, run, all, all)
	queueAll(process(), all, run, "m", runStart(run))
	if err := process().post("ci-gate", "pending", "waits", ""); err != nil {
		t.Fatal(err)
	}
	for _, j := range named {
		if s := c.writes[j.Name]; !slices.Equal(s, []string{"pending"}) {
			t.Fatalf("before the runs %q has %v, want one pending", j.Name, s)
		}
	}
	play := func(j *selJob, want error, code, try int, lines ...string) {
		t.Helper()
		w := tryOfRun(t, process(), run, try, now.Add(time.Duration(try-5)*time.Minute), j)
		feedLines(w, lines...)
		if err := w.finish(code, ""); !errors.Is(err, want) {
			t.Fatalf("%s: %v, want %v", j.File, err, want)
		}
	}
	for i, j := range named {
		try := 1
		if i == 0 {
			play(j, errRunAgain, 1, 1, jobLine("j", "{}", lineBegins), jobLine("j", "{}", lineSetup), jobLine("j", "{}", lineFailed))
			if s := c.statuses[j.Name]; s.State != "pending" {
				t.Errorf("between its two tries %q is %s", j.Name, s.State)
			}
			try = 2
		}
		play(j, nil, 0, try, jobLine("j", "{}", lineBegins), jobLine("j", "{}", lineGreen))
	}
	for _, j := range skipped {
		play(j, nil, 0, 1, jobLine("j", "{}", `"msg":"skipped","jobResult":"skipped"`))
	}
	var lines []string
	for i := range 7 {
		k := fmt.Sprintf(`{"k":"%d"}`, i)
		lines = append(lines, jobLine("j", k, lineBegins), jobLine("j", k, lineGreen))
	}
	play(legs, nil, 0, 1, lines...)
	for range 2 { // the end of the light workflows, and that of the host workflows
		if err := restate(process(), all, filepath.Join(run, "results.tsv")); err != nil {
			t.Fatal(err)
		}
		if err := postVerdict(process(), "ci-gate", judgeOf(sel, "ci-gate", nil, 0)); err != nil {
			t.Fatal(err)
		}
	}
	first, further, results := 0, 0, 0
	for name, states := range c.writes {
		seen := false
		for _, s := range states {
			switch {
			case s != "pending":
				results++
			case seen:
				further++
			default:
				first, seen = first+1, true
			}
		}
		if s := c.statuses[name]; s.State != "success" {
			t.Errorf("%q ends %s: %s", name, s.State, s.Description)
		}
	}
	calls := first + further + results + c.reads + runPrReads
	t.Logf("%d contexts, %d calls: %d first pendings, %d further pendings, %d results, %d reads of the statuses (and %d that cost none), %d of run-pr.sh",
		len(c.writes), calls, first, further, results, c.reads, c.unchanged, runPrReads)
	if len(c.writes) != 47 {
		t.Errorf("%d contexts, want 47", len(c.writes))
	}
	if calls > roundLimit {
		t.Errorf("the round costs %d calls, want at most %d", calls, roundLimit)
	}
}

// A pending is left out only where the ledger says that the commit shows one of this very run.
func TestAPendingIsWrittenUnlessOneOfThisRunStands(t *testing.T) {
	now := time.Now()
	x := &selJob{File: "w.yaml", ID: "x", Name: "x"}
	at := func(m int) time.Time { return now.Add(time.Duration(-m) * time.Minute) }
	other := func(state string, m int) share {
		return share{"x", "w.yaml", at(m).UnixMilli(), state, "of another run"}
	}
	for name, c := range map[string]struct {
		queued  bool
		between []share
		want    string
	}{
		"queued by this run":                        {true, nil, "pending,success"},
		"nothing is known":                          {false, nil, "pending,success"},
		"a newer run ended green meanwhile":         {true, []share{other("success", 7)}, "pending,pending,success"},
		"a newer run waits meanwhile":               {true, []share{other("pending", 7)}, "pending,pending,success"},
		"an older run ended after the queue did":    {true, []share{other("failure", 20)}, "pending,success"},
		"only a run before has a green":             {false, []share{other("success", 20)}, "pending,success"},
		"only a run that died waiting":              {false, []share{other("pending", 20)}, "pending,success"},
		"another workflow of that name waits first": {false, []share{{"x", "v.yaml", at(10).UnixMilli(), "pending", "d"}}, "pending,pending"},
	} {
		t.Run(name, func(t *testing.T) {
			page, ledgers := newCountedPage(), t.TempDir()
			run := runFolder(t, at(10))
			if c.queued {
				queueAll(page.posterOf(t, ledgerIn(ledgers)), []selJob{*x}, run, "m", runStart(run))
			}
			if _, err := recordParts(ledgers, "sha", c.between); err != nil {
				t.Fatal(err)
			}
			w := tryOfRun(t, page.posterOf(t, ledgerIn(ledgers)), run, 1, at(5), x)
			feedLines(w, jobLine("x", "{}", lineBegins), jobLine("x", "{}", lineGreen))
			if got := strings.Join(page.writes["x"], ","); got != c.want {
				t.Errorf("written %q, want %q", got, c.want)
			}
			b, err := os.ReadFile(filepath.Join(ledgers, "sha.tsv")) //nolint:gosec // G304: a file of the test
			if err != nil || !strings.Contains(string(b), fmt.Sprintf("x\tw.yaml\t%d\tsuccess\t", at(5).UnixMilli())) {
				t.Errorf("the ledger: %v\n%s", err, b)
			}
		})
	}
}

// A check that has started says so, and on which machine, in the ledger, whether or not its commit does.
func TestTheLedgerNamesTheMachineOfARunningCheck(t *testing.T) {
	page, ledgers := newCountedPage(), t.TempDir()
	x := &selJob{File: "w.yaml", ID: "x", Name: "x"}
	run := runFolder(t, time.Now().Add(-time.Minute))
	queueAll(page.posterOf(t, ledgerIn(ledgers)), []selJob{*x}, run, "round-machine", runStart(run))
	w := tryOfRun(t, page.posterOf(t, ledgerIn(ledgers)), run, 1, time.Now(), x)
	w.runner = "its-machine"
	feedLines(w, jobLine("x", "{}", lineBegins))
	b, err := os.ReadFile(filepath.Join(ledgers, "sha.tsv")) //nolint:gosec // G304: a file of the test
	if err != nil || !strings.Contains(string(b), "running on its-machine since ") {
		t.Errorf("the ledger: %v\n%s", err, b)
	}
}

// weave is every order of the events of an older run (first) and of a newer one.
func weave(a, b string) []string {
	if a == "" || b == "" {
		return []string{a + b}
	}
	var out []string
	for _, s := range weave(a[1:], b) {
		out = append(out, a[:1]+s)
	}
	for _, s := range weave(a, b[1:]) {
		out = append(out, b[:1]+s)
	}
	return out
}

// Two runs of a head, each queued (Q, q) before its workflow begins (P, p), in every order in which
// the older workflow begins first, with every pair of results, the ledger reached or not: at the end
// of a run (E, e) the gate is not success while the newest try is red or goes on.
func TestTheGateIsNeverGreenOverAQueuedRunThatGoesOn(t *testing.T) {
	now := time.Now()
	at := func(m int) time.Time { return now.Add(time.Duration(-m) * time.Minute) }
	for _, order := range weave("QPRE", "qpre") {
		if strings.Index(order, "p") < strings.Index(order, "P") {
			continue
		}
		t.Run(order, func(t *testing.T) {
			t.Parallel()
			for bits := range 1 << 6 {
				bit := func(n int) bool { return bits>>n&1 == 1 }
				state := map[bool]string{true: "success", false: "failure"}
				h := newHead(t, "a.yaml")
				older := &headRun{start: at(40).UnixMilli(), parts: map[string]string{"a.yaml": state[bit(0)]}, watch: bit(1), end: bit(2)}
				newer := &headRun{start: at(20).UnixMilli(), parts: map[string]string{"a.yaml": state[bit(3)]}, watch: bit(4), end: bit(5)}
				queuedAt := map[*headRun]time.Time{older: at(60), newer: at(30)}
				if strings.Index(order, "q") < strings.Index(order, "P") {
					queuedAt[newer] = at(50) // the older workflow waited longer for its place
				}
				truth, from := "", int64(0)
				for i, ev := range []byte(order) {
					r, posted := older, at(35)
					if ev >= 'a' {
						r, posted = newer, at(15)
					}
					start := r.start
					if ev|0x20 == 'q' {
						run := runFolder(t, queuedAt[r])
						r.watchers, r.results = map[string]*watcher{}, filepath.Join(run, "results.tsv")
						start = runStart(run)
						queueAll(at2(h, r), []selJob{{ID: "x", File: "a.yaml", Name: "x"}}, run, "m", start)
						if s := h.c.statuses["x"]; s != nil {
							s["updated_at"] = queuedAt[r].UTC().Format(time.RFC3339)
						}
					} else {
						h.do(r, ev|0x20, posted)
					}
					if start >= from {
						from, truth = start, "pending"
						if ev|0x20 == 'r' || ev|0x20 == 'e' {
							truth = r.parts["a.yaml"]
						}
					}
					if ev|0x20 == 'e' && truth != "success" && gateOf(t, h.p) == "success" {
						t.Fatalf("older %v (ledger %v, at its end %v), newer %v (ledger %v, at its end %v): the gate is success after %q, the newest try is %s",
							older.parts, older.watch, older.end, newer.parts, newer.watch, newer.end, order[:i+1], truth)
					}
				}
			}
		})
	}
}

// at2 is the poster of a run's queue: it reaches the ledger when the run's watchers do.
func at2(h *head, r *headRun) *poster { return at(h.p, h.ledger(r.watch)) }

func names(all []commitStatus) string {
	var out []string
	for _, s := range all {
		out = append(out, s.Context+" "+s.State)
	}
	return strings.Join(out, ",")
}

// A read of statuses that did not change costs nothing and says the same; after a change it says the
// new ones. What is kept is never the answer without GitHub's word that nothing changed.
func TestAnUnchangedReadOfTheStatusesIsFree(t *testing.T) {
	c := newCountedPage()
	p := c.posterOf(t, nil)
	t.Setenv("OWNCI_BUDGET_FILE", filepath.Join(t.TempDir(), "run", "budget"))
	read := func(want string, reads, unchanged int) {
		t.Helper()
		all, err := p.latest()
		if err != nil || names(all) != want || c.reads != reads || c.unchanged != unchanged {
			t.Fatalf("%q, %v after %d counted reads and %d free ones; want %q after %d and %d", names(all), err, c.reads, c.unchanged, want, reads, unchanged)
		}
	}
	c.put(commitStatus{Context: "x", State: "pending"})
	read("x pending", 1, 0)
	read("x pending", 1, 1)
	c.put(commitStatus{Context: "x", State: "failure"})
	read("x failure", 2, 1)
	read("x failure", 2, 2)

	// Another commit has a page of its own.
	q := c.posterOf(t, nil)
	q.sha = "other"
	if _, err := q.latest(); err != nil || c.reads != 3 {
		t.Fatalf("%v, %d counted reads", err, c.reads)
	}

	// What is kept and cannot be read is no answer: the page is read as if there were none.
	kept, _ := filepath.Glob(filepath.Join(filepath.Dir(budgetFile()), "github-status-*"))
	if len(kept) != 2 {
		t.Fatalf("kept %v, want two pages", kept)
	}
	for _, f := range kept {
		b, err := os.ReadFile(f) //nolint:gosec // G304: a file of the test
		if err != nil {
			t.Fatal(err)
		}
		write(t, f, string(b[:len(b)/2]), 0)
	}
	read("x failure", 4, 2)

	// A page without a tag is read whole each time.
	c.noTags = true
	c.put(commitStatus{Context: "x", State: "success"})
	read("x success", 5, 2)
	read("x success", 6, 2)
}

// No folder to keep a page in, as for a user without that right: every read is a whole one.
func TestAReadWithoutAPlaceToKeepItIsAWholeOne(t *testing.T) {
	c := newCountedPage()
	p := c.posterOf(t, nil)
	c.put(commitStatus{Context: "x", State: "failure"})
	for n := 1; n < 3; n++ {
		if all, err := p.latest(); err != nil || names(all) != "x failure" || c.reads != n {
			t.Fatalf("read %d: %q, %v, %d counted", n, names(all), err, c.reads)
		}
	}
}

// The budget is spent when a page that is kept is read again: the read waits for the reset, as the
// first one does, and never says what is kept instead.
func TestAConditionalReadWaitsForTheSpentBudget(t *testing.T) {
	f := &forge{}
	p, clk := budgetLab(t, f)
	c := newCountedPage()
	p.client = &http.Client{Transport: c}
	c.put(commitStatus{Context: "x", State: "success"})
	if _, err := p.latest(); err != nil {
		t.Fatal(err)
	}
	c.put(commitStatus{Context: "x", State: "failure"})
	c.next = []refusal{{http.StatusForbidden, budget(0, testStart.Add(90*time.Second))}}
	all, err := p.latest()
	if err != nil || names(all) != "x failure" {
		t.Fatalf("%q, %v", names(all), err)
	}
	if len(clk.waits) != 1 || clk.waits[0] != 90*time.Second+testJitter {
		t.Errorf("waits %v, want one of 1m35s", clk.waits)
	}
}

// The machines get a new program one after another. The line that says what waited is none to a
// program that does not know it, and an answer without such a line leaves nothing out.
func TestMachinesWithTheOlderProgramGoOn(t *testing.T) {
	ledgers := t.TempDir()
	if _, err := recordParts(ledgers, "sha", []share{{"x", "w.yaml", 1, "pending", "queued"}}); err != nil {
		t.Fatal(err)
	}
	got, err := recordParts(ledgers, "sha", []share{{"x", "w.yaml", 2, "pending", "running"}})
	want := []share{{"x", "w.yaml", 2, "pending", "running"}, {"x", "w.yaml", 1, waited, ""}}
	if err != nil || !slices.Equal(got, want) {
		t.Fatalf("%v, %v; want %v", got, err, want)
	}
	if again := readParts(lines(got)); !slices.Equal(again, want) {
		t.Errorf("over ssh: %v, want %v", again, want)
	}
	if n := strings.Count(got[1].line(), "\t"); n != 3 {
		t.Errorf("%d tabs in %q: an older program reads every line of four or more", n, got[1].line())
	}
	page := newCountedPage()
	older := &ledger{exchange: func(ps []share) ([]share, error) {
		all, err := recordParts(ledgers, "new", ps)
		return slices.DeleteFunc(all, func(e share) bool { return e.State == waited }), err
	}}
	x := &selJob{File: "w.yaml", ID: "x", Name: "x"}
	run := runFolder(t, time.Now().Add(-time.Minute))
	queueAll(page.posterOf(t, older), []selJob{*x}, run, "m", runStart(run))
	feedLines(tryOfRun(t, page.posterOf(t, older), run, 1, time.Now(), x), jobLine("x", "{}", lineBegins), jobLine("x", "{}", lineGreen))
	if s := page.writes["x"]; !slices.Equal(s, []string{"pending", "pending", "success"}) {
		t.Errorf("written %v", s)
	}
}
