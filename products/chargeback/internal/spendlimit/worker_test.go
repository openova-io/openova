package spendlimit

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/openova-io/openova/products/chargeback/internal/budget"
	"github.com/openova-io/openova/products/chargeback/internal/store"
)

// fakeEval records every evaluation: the customers it was asked for, nil
// for every customer.
type fakeEval struct {
	mu      sync.Mutex
	calls   [][]string
	unknown map[string]string // customer → why its standing is not known
	err     error
}

func (f *fakeEval) Evaluate(_ context.Context, ids []string) ([]Unknown, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if ids == nil {
		f.calls = append(f.calls, nil)
	} else {
		f.calls = append(f.calls, append([]string{}, ids...))
	}
	if f.err != nil {
		return nil, f.err
	}
	var out []Unknown
	for c, why := range f.unknown {
		if ids == nil || contains(ids, c) {
			out = append(out, Unknown{CustomerID: c, Reason: why})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CustomerID < out[j].CustomerID })
	return out, nil
}

func (f *fakeEval) took() [][]string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([][]string{}, f.calls...)
}

func contains(ids []string, id string) bool {
	for _, x := range ids {
		if x == id {
			return true
		}
	}
	return false
}

// fakeSources maps Sources to customers: src-a1 and src-a2 are Acme's,
// src-b1 Sohar's, src-free no customer's; any other Source does not exist.
type fakeSources struct {
	err   error
	asked int
}

func (f *fakeSources) Customers(_ context.Context, ids []string) (map[string]string, error) {
	f.asked++
	if f.err != nil {
		return nil, f.err
	}
	all := map[string]string{"src-a1": "acme", "src-a2": "acme", "src-b1": "sohar", "src-free": ""}
	out := map[string]string{}
	for _, id := range ids {
		if c, ok := all[id]; ok {
			out[id] = c
		}
	}
	return out, nil
}

var t0 = time.Date(2026, 11, 20, 10, 0, 0, 0, time.UTC)

func at(d time.Duration) time.Time { return t0.Add(d) }

// newWorker is a Worker on a test clock: the test writes with UsageWritten
// and moves time with step. No start sweep unless the row asks for one.
func newWorker(cs *fakeSources, ev *fakeEval) *Worker {
	w := &Worker{Customers: cs.Customers, Evaluate: ev.Evaluate, Debounce: time.Minute, RetryMin: time.Minute, RetryMax: 4 * time.Minute, SafetyTick: 24 * time.Hour}
	w.init()
	return w
}

func want(t *testing.T, ev *fakeEval, calls ...[]string) {
	t.Helper()
	if got := ev.took(); !reflect.DeepEqual(got, calls) && (len(got) != 0 || len(calls) != 0) {
		t.Fatalf("evaluations = %q, want %q", got, calls)
	}
}

func wantNext(t *testing.T, got, next time.Time) {
	t.Helper()
	if !got.Equal(next) {
		t.Fatalf("next wake = %v, want %v", got, next)
	}
}

// THE CASES of the evaluation on ledger write, one row each. The rows that
// need the database (the hook fires after COMMIT and not on a rollback; the
// stop is recorded within the debounce; a restart before the debounce) are
// worker_integration_test.go.
func TestWorkerCases(t *testing.T) {
	ctx := context.Background()
	acme, sohar := []string{"acme"}, []string{"sohar"}
	rows := []struct {
		name string
		run  func(t *testing.T, w *Worker, cs *fakeSources, ev *fakeEval)
	}{
		{"a write is evaluated one debounce after it, not before", func(t *testing.T, w *Worker, _ *fakeSources, ev *fakeEval) {
			w.UsageWritten([]string{"src-a1"})
			wantNext(t, w.step(ctx, at(0)), at(time.Minute))
			w.step(ctx, at(59*time.Second))
			want(t, ev)
			wantNext(t, w.step(ctx, at(time.Minute)), time.Time{})
			want(t, ev, acme)
		}},
		{"two writes of one customer in one window give ONE evaluation over both", func(t *testing.T, w *Worker, _ *fakeSources, ev *fakeEval) {
			w.UsageWritten([]string{"src-a1"})
			w.step(ctx, at(0))
			w.UsageWritten([]string{"src-a2", "src-a1"})
			w.step(ctx, at(30*time.Second))
			w.step(ctx, at(time.Minute))
			w.step(ctx, at(3*time.Minute))
			want(t, ev, acme)
		}},
		{"a later write joins the window without moving it", func(t *testing.T, w *Worker, _ *fakeSources, ev *fakeEval) {
			w.UsageWritten([]string{"src-a1"})
			w.step(ctx, at(0))
			w.UsageWritten([]string{"src-a2"})
			wantNext(t, w.step(ctx, at(50*time.Second)), at(time.Minute))
			w.step(ctx, at(time.Minute))
			want(t, ev, acme)
		}},
		{"two customers each have their own window", func(t *testing.T, w *Worker, _ *fakeSources, ev *fakeEval) {
			w.UsageWritten([]string{"src-a1"})
			w.step(ctx, at(0))
			w.UsageWritten([]string{"src-b1"})
			w.step(ctx, at(30*time.Second))
			wantNext(t, w.step(ctx, at(time.Minute)), at(90*time.Second))
			want(t, ev, acme)
			w.step(ctx, at(90*time.Second))
			want(t, ev, acme, sohar)
		}},
		{"a write after the evaluation opens a new window", func(t *testing.T, w *Worker, _ *fakeSources, ev *fakeEval) {
			w.UsageWritten([]string{"src-a1"})
			w.step(ctx, at(0))
			w.step(ctx, at(time.Minute))
			w.UsageWritten([]string{"src-a1"})
			wantNext(t, w.step(ctx, at(2*time.Minute)), at(3*time.Minute))
			w.step(ctx, at(3*time.Minute))
			want(t, ev, acme, acme)
		}},
		{"not known is evaluated again, the backoff doubling up to its cap", func(t *testing.T, w *Worker, _ *fakeSources, ev *fakeEval) {
			ev.unknown = map[string]string{"acme": "no rate for the usage above the package: vcpu"}
			w.UsageWritten([]string{"src-a1"})
			w.step(ctx, at(0))
			wantNext(t, w.step(ctx, at(time.Minute)), at(2*time.Minute))    // 1 min
			wantNext(t, w.step(ctx, at(2*time.Minute)), at(4*time.Minute))  // 2 min
			wantNext(t, w.step(ctx, at(4*time.Minute)), at(8*time.Minute))  // 4 min
			wantNext(t, w.step(ctx, at(8*time.Minute)), at(12*time.Minute)) // capped at 4
			if e := w.pending["acme"]; e == nil || e.tries != 4 || !strings.Contains(e.reason, "no rate") {
				t.Fatalf("pending acme = %+v, want 4 tries with the reason", e)
			}
			ev.unknown = nil
			wantNext(t, w.step(ctx, at(12*time.Minute)), time.Time{})
			want(t, ev, acme, acme, acme, acme, acme)
		}},
		{"the database does not say whose the Source is: the write is kept and asked again", func(t *testing.T, w *Worker, cs *fakeSources, ev *fakeEval) {
			cs.err = errors.New("connection refused")
			w.UsageWritten([]string{"src-a1"})
			w.step(ctx, at(0))
			wantNext(t, w.step(ctx, at(time.Minute)), at(2*time.Minute))
			want(t, ev)
			cs.err = nil
			wantNext(t, w.step(ctx, at(2*time.Minute)), time.Time{})
			want(t, ev, acme)
		}},
		{"the evaluation cannot run: every customer of the batch is evaluated again", func(t *testing.T, w *Worker, _ *fakeSources, ev *fakeEval) {
			ev.err = errors.New("database is shutting down")
			w.UsageWritten([]string{"src-b1", "src-a1"})
			w.step(ctx, at(0))
			wantNext(t, w.step(ctx, at(time.Minute)), at(2*time.Minute))
			ev.err = nil
			wantNext(t, w.step(ctx, at(2*time.Minute)), time.Time{})
			want(t, ev, []string{"acme", "sohar"}, []string{"acme", "sohar"})
		}},
		{"a burst of writes costs one read of whose the Sources are", func(t *testing.T, w *Worker, cs *fakeSources, ev *fakeEval) {
			for i := 0; i < 50; i++ {
				w.UsageWritten([]string{"src-a1", "src-b1"})
				w.step(ctx, at(time.Duration(i)*time.Second))
			}
			w.step(ctx, at(time.Minute))
			if cs.asked != 1 {
				t.Fatalf("asked whose the Sources are %d times, want once", cs.asked)
			}
			want(t, ev, []string{"acme", "sohar"})
		}},
		{"a Source with no customer, or one that no longer exists, moves the global budgets", func(t *testing.T, w *Worker, _ *fakeSources, ev *fakeEval) {
			w.UsageWritten([]string{"src-gone"})
			w.step(ctx, at(0))
			w.step(ctx, at(time.Minute))
			want(t, ev, []string{""})
			w.UsageWritten([]string{"src-free"})
			w.step(ctx, at(2*time.Minute))
			w.step(ctx, at(3*time.Minute))
			want(t, ev, []string{""}, []string{""})
		}},
		{"restart: the pending write is not carried over, the start sweep rebuilds it from the ledger", func(t *testing.T, w *Worker, cs *fakeSources, ev *fakeEval) {
			w.UsageWritten([]string{"src-a1"})
			w.step(ctx, at(0)) // the process ends before the debounce
			want(t, ev)
			again := newWorker(cs, ev)
			again.StartSweep = time.Minute
			again.begin(at(10 * time.Second))
			wantNext(t, again.step(ctx, at(10*time.Second)), at(70*time.Second))
			want(t, ev)
			wantNext(t, again.step(ctx, at(70*time.Second)), time.Time{})
			want(t, ev, nil)
		}},
		{"the safety tick evaluates every customer and covers what was pending", func(t *testing.T, w *Worker, _ *fakeSources, ev *fakeEval) {
			w.UsageWritten([]string{"src-a1"})
			w.step(ctx, at(0))
			w.step(ctx, at(time.Minute)) // resolved: acme due now
			w.UsageWritten([]string{"src-b1"})
			w.step(ctx, at(61*time.Second))
			w.step(ctx, at(2*time.Minute+time.Second))
			want(t, ev, acme, sohar)
			w.UsageWritten([]string{"src-a1"})
			w.step(ctx, at(3*time.Minute))
			w.UsageWritten([]string{"src-b1"})
			w.step(ctx, at(3*time.Minute+30*time.Second))
			w.sweepBy(at(4 * time.Minute)) // the tick
			w.step(ctx, at(4*time.Minute)) // resolves acme, sweeps
			wantNext(t, w.step(ctx, at(4*time.Minute+30*time.Second)), time.Time{})
			want(t, ev, acme, sohar, nil)
		}},
		{"a sweep that cannot run is retried with backoff, the pending kept", func(t *testing.T, w *Worker, _ *fakeSources, ev *fakeEval) {
			ev.err = errors.New("connection refused")
			w.sweepBy(at(0))
			wantNext(t, w.step(ctx, at(0)), at(time.Minute))
			wantNext(t, w.step(ctx, at(time.Minute)), at(3*time.Minute))
			ev.err = nil
			wantNext(t, w.step(ctx, at(3*time.Minute)), time.Time{})
			want(t, ev, nil, nil, nil)
		}},
		{"a sweep leaves the customers it did not know pending", func(t *testing.T, w *Worker, _ *fakeSources, ev *fakeEval) {
			ev.unknown = map[string]string{"sohar": "no exchange rate for EUR"}
			w.sweepBy(at(0))
			wantNext(t, w.step(ctx, at(0)), at(time.Minute))
			ev.unknown = nil
			w.step(ctx, at(time.Minute))
			want(t, ev, nil, sohar)
		}},
		{"a full queue never blocks the writer: the write is counted and every customer evaluated one debounce later", func(t *testing.T, _ *Worker, cs *fakeSources, ev *fakeEval) {
			w := &Worker{Customers: cs.Customers, Evaluate: ev.Evaluate, Debounce: time.Minute, Buffer: 1}
			w.UsageWritten([]string{"src-a1"})
			w.UsageWritten([]string{"src-b1"})
			w.UsageWritten([]string{"src-b1"})
			if w.Dropped() != 2 {
				t.Fatalf("dropped = %d, want 2", w.Dropped())
			}
			wantNext(t, w.step(ctx, at(0)), at(time.Minute))
			wantNext(t, w.step(ctx, at(time.Minute)), time.Time{})
			want(t, ev, nil)
		}},
	}
	for _, r := range rows {
		t.Run(r.name, func(t *testing.T) {
			cs, ev := &fakeSources{}, &fakeEval{}
			r.run(t, newWorker(cs, ev), cs, ev)
		})
	}
}

// Run evaluates a write on its own clock one debounce later — not at the
// start sweep, not at the tick — and returns when the context ends.
func TestWorkerRunEvaluatesWithinTheDebounce(t *testing.T) {
	cs := &fakeSources{}
	done := make(chan []string, 4)
	w := &Worker{Customers: cs.Customers, Debounce: 50 * time.Millisecond, StartSweep: time.Hour, SafetyTick: time.Hour,
		Evaluate: func(_ context.Context, ids []string) ([]Unknown, error) { done <- ids; return nil, nil }}
	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan struct{})
	go func() { w.Run(ctx); close(stopped) }()
	start := time.Now()
	w.UsageWritten([]string{"src-a1"})
	select {
	case ids := <-done:
		if el := time.Since(start); !reflect.DeepEqual(ids, []string{"acme"}) || el < 50*time.Millisecond || el > 2*time.Second {
			t.Fatalf("evaluated %q after %v, want acme after the 50ms debounce", ids, el)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the write was not evaluated")
	}
	cancel()
	select {
	case <-stopped:
	case <-time.After(2 * time.Second):
		t.Fatal("Run did not return after the context ended")
	}
}

// Run's own clocks: the start sweep StartSweep after start, then the safety
// tick every SafetyTick, each an evaluation of every customer (nil).
func TestWorkerRunSweepsAtStartAndOnTheSafetyTick(t *testing.T) {
	sweeps := make(chan time.Duration, 8)
	start := time.Now()
	w := &Worker{Customers: (&fakeSources{}).Customers, StartSweep: 10 * time.Millisecond, SafetyTick: 400 * time.Millisecond,
		Evaluate: func(_ context.Context, ids []string) ([]Unknown, error) {
			if ids == nil {
				select {
				case sweeps <- time.Since(start):
				default:
				}
			}
			return nil, nil
		}}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go w.Run(ctx)
	var got []time.Duration
	for len(got) < 3 {
		select {
		case d := <-sweeps:
			got = append(got, d)
		case <-time.After(5 * time.Second):
			t.Fatalf("sweeps after %v, want the start sweep and two safety ticks", got)
		}
	}
	if got[0] > 300*time.Millisecond || got[1] < 390*time.Millisecond || got[2] < 790*time.Millisecond {
		t.Fatalf("sweeps after %v, want one near 10ms, then one per 400ms", got)
	}
}

func TestBackoff(t *testing.T) {
	w := &Worker{RetryMin: time.Minute, RetryMax: time.Hour}
	for tries, d := range map[int]time.Duration{0: time.Minute, 1: time.Minute, 2: 2 * time.Minute, 3: 4 * time.Minute, 7: 60 * time.Minute, 50: time.Hour} {
		if got := w.backoff(tries); got != d {
			t.Fatalf("backoff(%d) = %v, want %v", tries, got, d)
		}
	}
	if got := (&Worker{}).backoff(1); got != DefaultRetryMin {
		t.Fatalf("default backoff = %v", got)
	}
}

// budgetStore is the budget evaluator's store over memory.
type budgetStore struct {
	budgets []store.Budget
	err     error
	total   map[string]store.Decimal
	alerts  map[string]bool
}

func (b *budgetStore) Explore(_ context.Context, _ store.Scope, q store.CostQuery) (store.ExploreResult, error) {
	res := store.ExploreResult{Granularity: "day", Total: store.CostTotal{Current: b.total[q.CustomerID]}}
	if q.CustomerID == "sohar" {
		res.Unconverted = []store.UnconvertedCurrency{{Currency: "EUR", Records: 1, Cost: "5"}}
	}
	return res, nil
}
func (b *budgetStore) ListBudgetAlerts(context.Context, string) ([]store.BudgetAlert, error) {
	return nil, nil
}
func (b *budgetStore) ListActiveBudgets(context.Context) ([]store.Budget, error) {
	return b.budgets, b.err
}
func (b *budgetStore) RecordBudgetAlert(_ context.Context, id, period string, th int, _ store.Decimal) (bool, error) {
	k := fmt.Sprint(id, "/", period, "/", th)
	if b.alerts[k] {
		return false, nil
	}
	b.alerts[k] = true
	return true, nil
}
func (b *budgetStore) Audit(context.Context, *string, string, string, any) error { return nil }

// Evaluations runs the budgets of the customers asked for (every customer
// for nil), reports a budget not known under its customer, and says when it
// could not run.
func TestEvaluationsRunsTheBudgets(t *testing.T) {
	acme, sohar := "acme", "sohar"
	bs := &budgetStore{
		budgets: []store.Budget{
			{ID: "b-acme", CustomerID: &acme, Amount: "100", Currency: "OMR", Thresholds: []int{50}, Active: true},
			{ID: "b-sohar", CustomerID: &sohar, Amount: "100", Currency: "OMR", Thresholds: []int{50}, Active: true},
			{ID: "b-all", Amount: "100", Currency: "OMR", Thresholds: []int{50}, Active: true},
		},
		total:  map[string]store.Decimal{"acme": "60", "sohar": "10", "": "10"},
		alerts: map[string]bool{},
	}
	v := Evaluations{Budgets: &budget.Evaluator{Store: bs, Now: func() time.Time { return t0 }}}
	unknown, err := v.Run(context.Background(), []string{"acme"})
	if err != nil || len(unknown) != 0 || len(bs.alerts) != 1 {
		t.Fatalf("Run(acme) = %+v, %v; alerts %v", unknown, err, bs.alerts)
	}
	unknown, err = v.Run(context.Background(), nil)
	if err != nil || len(unknown) != 1 || unknown[0].CustomerID != "sohar" || unknown[0].Reason != "budget b-sohar: no exchange rate for EUR" {
		t.Fatalf("Run(every customer) = %+v, %v", unknown, err)
	}
	bs.err = errors.New("connection refused")
	if _, err := v.Run(context.Background(), nil); err == nil {
		t.Fatal("a listing that failed must fail the evaluation, not pass as nothing to do")
	}
	if unknown, err := (Evaluations{}).Run(context.Background(), nil); err != nil || unknown != nil {
		t.Fatalf("no evaluation = %+v, %v", unknown, err)
	}
}
