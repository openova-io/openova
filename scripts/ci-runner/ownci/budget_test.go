package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// These tests hold that a status refused for GitHub's spent budget is written after the reset, and
// that a low budget leaves out only what the gate does not need.

// No test reads or writes the budget file of the machine it runs on.
func init() { _ = os.Setenv("OWNCI_BUDGET_FILE", "/dev/null/none") }

// refusal is one answer of the forge; the zero value is a call that succeeds.
type refusal struct {
	code   int
	header map[string]string
}

// forge answers the calls in the order of answers, then always with then.
type forge struct {
	mu      sync.Mutex
	answers []refusal
	then    refusal
	posts   []string // "context state" of every status written
	calls   int
}

func (f *forge) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	a := f.then
	if len(f.answers) > 0 {
		a, f.answers = f.answers[0], f.answers[1:]
	}
	for k, v := range a.header {
		w.Header().Set(k, v)
	}
	switch {
	case a.code != 0:
		w.WriteHeader(a.code)
	case r.Method == http.MethodPost:
		var s map[string]string
		_ = json.NewDecoder(r.Body).Decode(&s)
		f.posts = append(f.posts, s["context"]+" "+s["state"])
		w.WriteHeader(http.StatusCreated)
	default:
		_, _ = w.Write([]byte(`{"total_count":1,"statuses":[{"context":"x","state":"success"}]}`))
	}
}

// toForge sends the poster's calls to the test's server.
type toForge struct{ host string }

func (t toForge) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.URL.Scheme, r.URL.Host = "http", t.host
	return http.DefaultTransport.RoundTrip(r)
}

// clock is the time of a test: a wait moves it on and is recorded.
type clock struct {
	mu    sync.Mutex
	now   time.Time
	waits []time.Duration
}

const testJitter = 5 * time.Second

func budgetLab(t *testing.T, f *forge) (*poster, *clock) {
	t.Helper()
	s := httptest.NewServer(f)
	u, err := url.Parse(s.URL)
	if err != nil {
		t.Fatal(err)
	}
	token := filepath.Join(t.TempDir(), "t")
	write(t, token, "none", 0)
	t.Setenv("OWNCI_BUDGET_FILE", filepath.Join(t.TempDir(), "run", "budget"))
	c := &clock{now: time.Unix(1_800_000_000, 0)}
	now, sleep, jitter := budgetNow, budgetSleep, budgetJitter
	t.Cleanup(func() { s.Close(); budgetNow, budgetSleep, budgetJitter = now, sleep, jitter })
	budgetNow = func() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.now }
	budgetSleep = func(d time.Duration, _ func() bool) {
		c.mu.Lock()
		defer c.mu.Unlock()
		c.now, c.waits = c.now.Add(d), append(c.waits, d)
	}
	budgetJitter = func() time.Duration { return testJitter }
	p := newPoster("o/r", "sha", token, false)
	p.client = &http.Client{Transport: toForge{u.Host}}
	return p, c
}

// budget are the headers of an answer that leaves so many calls until the reset.
func budget(left int, reset time.Time) map[string]string {
	return map[string]string{"X-RateLimit-Remaining": strconv.Itoa(left), "X-RateLimit-Reset": strconv.FormatInt(reset.Unix(), 10)}
}

var testStart = time.Unix(1_800_000_000, 0)

func TestAPostRefusedForTheSpentBudgetWaitsForTheReset(t *testing.T) {
	f := &forge{answers: []refusal{{http.StatusForbidden, budget(0, testStart.Add(90*time.Second))}}}
	p, c := budgetLab(t, f)
	if err := p.post("x", "failure", "d", ""); err != nil {
		t.Fatalf("the result is lost: %v", err)
	}
	if len(c.waits) != 1 || c.waits[0] != 90*time.Second+testJitter {
		t.Errorf("waits %v, want one of 1m35s", c.waits)
	}
	if n := p.refused.Load(); n != 0 || len(f.posts) != 1 {
		t.Errorf("refused %d, written %v", n, f.posts)
	}
}

func TestARealRefusalIsNotWaitedFor(t *testing.T) {
	// The last one has calls left: the refusal has another reason than the budget.
	for _, h := range []map[string]string{nil, budget(1200, testStart.Add(time.Hour))} {
		f := &forge{then: refusal{http.StatusForbidden, h}}
		p, c := budgetLab(t, f)
		if err := p.post("x", "failure", "d", ""); err == nil {
			t.Error("posted")
		}
		if len(c.waits) != 0 || f.calls != 1 || p.refused.Load() != 1 {
			t.Errorf("waits %v, calls %d, refused %d", c.waits, f.calls, p.refused.Load())
		}
	}
}

func TestAPostWaitsAsLongAsRetryAfterSays(t *testing.T) {
	for _, code := range []int{http.StatusTooManyRequests, http.StatusForbidden} {
		f := &forge{answers: []refusal{{code, map[string]string{"Retry-After": "30"}}}}
		p, c := budgetLab(t, f)
		if err := p.post("x", "success", "d", ""); err != nil {
			t.Errorf("%d: %v", code, err)
		}
		if len(c.waits) != 1 || c.waits[0] != 30*time.Second+testJitter || p.refused.Load() != 0 {
			t.Errorf("%d: waits %v, refused %d", code, c.waits, p.refused.Load())
		}
	}
}

func TestTheWaitsOfOneCallAreBounded(t *testing.T) {
	f := &forge{then: refusal{http.StatusForbidden, map[string]string{"Retry-After": "600"}}}
	p, c := budgetLab(t, f)
	if err := p.post("x", "success", "d", ""); err == nil {
		t.Error("posted")
	}
	var all time.Duration
	for _, d := range c.waits {
		all += d
	}
	if all != 70*time.Minute || p.refused.Load() != 1 {
		t.Errorf("waited %s in %d waits, refused %d; want 1h10m0s and 1", all, len(c.waits), p.refused.Load())
	}
}

// A caller that must not stand still, as one that holds a lock, switches the waiting off.
func TestAPosterWithoutAWaitIsRefusedAtOnce(t *testing.T) {
	f := &forge{then: refusal{http.StatusForbidden, budget(0, testStart.Add(90*time.Second))}}
	p, c := budgetLab(t, f)
	p.maxWait = 0
	if err := p.post("x", "error", "d", ""); err == nil {
		t.Error("posted")
	}
	if len(c.waits) != 0 || f.calls != 1 || p.refused.Load() != 1 {
		t.Errorf("waits %v, calls %d, refused %d", c.waits, f.calls, p.refused.Load())
	}
}

// More waits than tries: a wait is none of the five.
func TestAWaitIsNoTry(t *testing.T) {
	spent := refusal{http.StatusForbidden, map[string]string{"Retry-After": "30"}}
	f := &forge{answers: []refusal{spent, spent, spent, spent, spent, spent, spent}}
	p, c := budgetLab(t, f)
	if err := p.post("x", "success", "d", ""); err != nil || len(c.waits) != 7 {
		t.Errorf("%v after %d waits", err, len(c.waits))
	}
}

func TestAStoppedRunPostsNothingAfterItsWait(t *testing.T) {
	f := &forge{answers: []refusal{{http.StatusForbidden, budget(0, testStart.Add(time.Minute))}}}
	p, _ := budgetLab(t, f)
	budgetSleep = func(time.Duration, func() bool) { p.cancelled.Store(true) }
	if err := p.post("x", "failure", "d", ""); err != nil {
		t.Error(err)
	}
	if f.calls != 1 || p.refused.Load() != 0 {
		t.Errorf("%d calls, refused %d", f.calls, p.refused.Load())
	}
}

// The real sleep ends when the run is told to stop.
func TestTheWaitEndsWithTheRun(t *testing.T) {
	began := time.Now()
	budgetSleep(time.Hour, func() bool { return time.Since(began) > 10*time.Millisecond })
	if d := time.Since(began); d > 10*time.Second {
		t.Errorf("it slept %s", d)
	}
}

func TestTheReadOfTheStatusesWaitsForTheReset(t *testing.T) {
	f := &forge{answers: []refusal{{http.StatusForbidden, budget(0, testStart.Add(90*time.Second))}}}
	p, c := budgetLab(t, f)
	all, err := p.latest()
	if err != nil || len(all) != 1 {
		t.Fatalf("%v, %v", all, err)
	}
	if len(c.waits) != 1 || c.waits[0] != 90*time.Second+testJitter {
		t.Errorf("waits %v, want one of 1m35s", c.waits)
	}
}

// runX plays job x of w.yaml, or a combination of its matrix, from its start to its end.
func runX(t *testing.T, p *poster, try int, led bool, j *selJob, matrix string) {
	t.Helper()
	w := watcherFor(t, t.TempDir(), "w.yaml", try, try, 100, j)
	w.p, w.began = p, 1000
	if led {
		p.led = ledgerIn(t.TempDir())
	}
	feedLines(w, jobLine("x", matrix, `"msg":"⭐ Run Set up job"`), jobLine("x", matrix, `"msg":"Job succeeded","jobResult":"success"`))
}

func TestALowBudgetLeavesOutOnlyTheRunningNote(t *testing.T) {
	x := func() *selJob { return &selJob{File: "w.yaml", ID: "x", Name: "x"} }
	legs := func() *selJob { return &selJob{File: "w.yaml", ID: "x", Name: "x", MatrixKeys: []string{"k"}} }
	later := testStart.Add(time.Hour)
	for _, c := range []struct {
		name   string
		left   int
		reset  time.Time
		try    int
		led    bool
		job    *selJob
		matrix string
		want   string
	}{
		{"1,999 calls left", 1999, later, 1, true, x(), "{}", "x success"},
		{"2,000 calls left", 2000, later, 1, true, x(), "{}", "x pending,x success"},
		{"unknown", -1, later, 1, true, x(), "{}", "x pending,x success"},
		{"the reset has passed", 5, testStart.Add(-time.Second), 1, true, x(), "{}", "x pending,x success"},
		// What follows is no courtesy: nothing else says that the check goes on.
		{"a run again", 5, later, 2, true, x(), "{}", "x pending,x success"},
		{"the first pending of a combination", 5, later, 1, true, legs(), `{"k":"a"}`, "x (a) pending,x (a) success"},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := &forge{}
			p, _ := budgetLab(t, f)
			if c.left >= 0 {
				h := http.Header{}
				for k, v := range budget(c.left, c.reset) {
					h.Set(k, v)
				}
				rememberBudget(h)
			}
			runX(t, p, c.try, c.led, c.job, c.matrix)
			if got := strings.Join(f.posts, ","); got != c.want {
				t.Errorf("written %q, want %q", got, c.want)
			}
		})
	}
}

func TestWithoutTheLedgerTheRunningNoteIsWrittenAlsoWhenTheBudgetIsLow(t *testing.T) {
	f := &forge{}
	p, _ := budgetLab(t, f)
	b := filepath.Join(t.TempDir(), "b")
	write(t, b, fmt.Sprintf("5 %d\n", testStart.Add(time.Hour).Unix()), 0)
	t.Setenv("OWNCI_BUDGET_FILE", b)
	runX(t, p, 1, false, &selJob{File: "w.yaml", ID: "x", Name: "x"}, "{}")
	if got := strings.Join(f.posts, ","); !strings.Contains(got, "x pending") || !strings.Contains(got, "x success") {
		t.Errorf("written %q", got)
	}
}

func TestAnAnswerIsRememberedForTheOtherProcesses(t *testing.T) {
	f := &forge{then: refusal{header: budget(1999, testStart.Add(time.Hour))}}
	p, _ := budgetLab(t, f)
	if budgetLow() {
		t.Error("an unknown budget is low")
	}
	if err := p.post("x", "success", "d", ""); err != nil {
		t.Fatal(err)
	}
	if !budgetLow() {
		t.Error("the answer's budget is not remembered")
	}
	write(t, budgetFile(), "no number\n", 0)
	if budgetLow() {
		t.Error("an unreadable budget is low")
	}
}

// While a status waits, the watcher goes on reading act's output: the end of the job is seen when it
// comes, and the time limit of a job never counts the wait. The statuses keep their order.
func TestAWaitingStatusDoesNotHoldUpTheReader(t *testing.T) {
	f := &forge{answers: []refusal{{http.StatusForbidden, budget(0, testStart.Add(time.Hour))}}}
	p, _ := budgetLab(t, f)
	reset := make(chan struct{})
	budgetSleep = func(time.Duration, func() bool) { <-reset }
	p.led = ledgerIn(t.TempDir())
	w := watcherFor(t, t.TempDir(), "w.yaml", 2, 2, 100, &selJob{File: "w.yaml", ID: "x", Name: "x"})
	w.p, w.began, w.background = p, 1000, true
	read := make(chan struct{})
	go func() {
		defer close(read)
		feedLines(w, jobLine("x", "{}", `"msg":"⭐ Run Set up job"`), jobLine("x", "{}", `"msg":"Job succeeded","jobResult":"success"`))
	}()
	select {
	case <-read:
	case <-time.After(10 * time.Second):
		t.Error("the reader stands still while a status waits for the budget")
	}
	close(reset)
	<-read
	w.waitPosted()
	if got := strings.Join(f.posts, ","); got != "x pending,x success" {
		t.Errorf("written %q", got)
	}
}
