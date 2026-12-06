package spendlimit

import (
	"context"
	"errors"
	"log/slog"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/openova-io/openova/products/chargeback/internal/budget"
)

// THE EVALUATION ON LEDGER WRITE. The spend limits and the budgets are
// evaluated when the ledger is written, not on an hourly loop:
//
//   - the store calls the hook (store.OnUsageWritten → Worker.UsageWritten)
//     AFTER a write of usage rows committed, with the Sources it changed;
//   - the Worker maps the Sources to their customers and evaluates each
//     customer once per debounce window: the window opens at the customer's
//     first write and a later write joins it without moving it, so two
//     writes in one window give ONE evaluation over both;
//   - a standing that is not known (the database did not answer, a usage
//     row without a rate, a currency without an exchange rate, an action
//     that could not be applied) is evaluated again after a backoff that
//     doubles from RetryMin up to RetryMax — never taken for "under";
//   - what is pending lives in memory and is NOT carried over a restart: it
//     is REBUILT FROM THE LEDGER at start — one evaluation of every customer
//     StartSweep after the worker starts. A write the queue had no room for
//     is counted and answered the same way, one debounce later;
//   - once a day (SafetyTick) every customer is evaluated: the safety tick
//     that finds what a hook missed. It is not the normal path.
//
// One Worker runs per process. Two replicas are safe because the actions
// are single in the database, not in memory: a stop is the insert of the
// (Source, period) row of spend_stops (store.RecordSpendStop, ON CONFLICT DO
// NOTHING on its primary key), a budget crossing the insert of the (budget,
// period, threshold) row of budget_alerts; only the call whose insert wrote
// the row audits and tells the customer.

// The worker's defaults.
const (
	DefaultDebounce   = time.Minute
	DefaultSafetyTick = 24 * time.Hour
	DefaultStartSweep = time.Minute
	DefaultRetryMin   = time.Minute
	DefaultRetryMax   = time.Hour
	DefaultBuffer     = 1024
)

// Evaluations is what the Worker runs: the spend-limit and the budget
// evaluation. Either may be nil (a Sovereign without the platform door has
// no spend limit to enforce).
type Evaluations struct {
	Limits  *Evaluator
	Budgets *budget.Evaluator
}

// Run evaluates these customers, every customer when customerIDs is nil, and
// returns the customers whose standing is not known. An error means the
// evaluation could not run at all: none of the customers was judged.
func (v Evaluations) Run(ctx context.Context, customerIDs []string) ([]Unknown, error) {
	var unknown []Unknown
	var errs []error
	if v.Limits != nil {
		rep, err := pick(customerIDs, v.Limits.RunOnce, v.Limits.RunFor)(ctx)
		if err != nil {
			errs = append(errs, err)
		} else {
			unknown = append(unknown, rep.Unknown...)
			if rep.Stopped+rep.Applied+rep.Lifted+rep.Errors > 0 {
				slog.Info("spend-limit evaluator", "sources", rep.Sources, "stopped", rep.Stopped, "applied", rep.Applied, "lifted", rep.Lifted, "errors", rep.Errors)
			}
		}
	}
	if v.Budgets != nil {
		rep, err := pick(customerIDs, v.Budgets.RunOnce, v.Budgets.RunFor)(ctx)
		if err != nil {
			errs = append(errs, err)
		} else {
			for _, u := range rep.Unknown {
				cid := ""
				if u.CustomerID != nil {
					cid = *u.CustomerID
				}
				unknown = append(unknown, Unknown{CustomerID: cid, Reason: "budget " + u.BudgetID + ": " + u.Reason})
			}
			if rep.Crossings+rep.Errors > 0 {
				slog.Info("budget evaluator", "budgets", rep.Budgets, "crossings", rep.Crossings, "mails", rep.Mails, "errors", rep.Errors)
			}
		}
	}
	return unknown, errors.Join(errs...)
}

// pick is the evaluation of every customer for nil, else of these.
func pick[R any](customerIDs []string, all func(context.Context) (R, error), some func(context.Context, []string) (R, error)) func(context.Context) (R, error) {
	if customerIDs == nil {
		return all
	}
	return func(ctx context.Context) (R, error) { return some(ctx, customerIDs) }
}

// Worker evaluates a customer when its ledger is written. Register
// UsageWritten as the store's hook, then Run it once per process.
type Worker struct {
	// Customers maps Sources to their customers ("" for none); a Source
	// absent from the answer no longer exists. Normally
	// store.SourceCustomers.
	Customers func(ctx context.Context, sourceIDs []string) (map[string]string, error)
	// Evaluate evaluates these customers, every customer for nil, and
	// returns those not known. Normally Evaluations.Run.
	Evaluate func(ctx context.Context, customerIDs []string) ([]Unknown, error)
	// The durations and the queue; zero is the Default above.
	Debounce, SafetyTick, StartSweep, RetryMin, RetryMax time.Duration
	Buffer                                               int
	// Now defaults to time.Now.
	Now func() time.Time

	once    sync.Once
	in      chan []string
	full    chan struct{}
	dropped atomic.Int64

	// Owned by Run's goroutine.
	pending      map[string]*entry    // customer → its next evaluation
	unresolved   map[string]time.Time // Source → its first write not yet mapped
	resolveAt    time.Time
	resolveTries int
	sweepAt      time.Time // zero: no sweep due
	sweepTries   int
}

// entry is a customer waiting for its evaluation: due when the window or
// the backoff ends; tries counts the evaluations in a row that left it not
// known.
type entry struct {
	due    time.Time
	tries  int
	reason string
}

func (w *Worker) init() {
	w.once.Do(func() {
		n := w.Buffer
		if n <= 0 {
			n = DefaultBuffer
		}
		w.in = make(chan []string, n)
		w.full = make(chan struct{}, 1)
		w.pending = map[string]*entry{}
		w.unresolved = map[string]time.Time{}
	})
}

func or(d, def time.Duration) time.Duration {
	if d > 0 {
		return d
	}
	return def
}

func (w *Worker) now() time.Time {
	if w.Now != nil {
		return w.Now().UTC()
	}
	return time.Now().UTC()
}

// UsageWritten is the store's hook: these Sources' usage rows changed in a
// committed write. It never blocks the writer: with the queue full the
// write is dropped, counted, and every customer evaluated one debounce
// later instead.
func (w *Worker) UsageWritten(sourceIDs []string) {
	w.init()
	select {
	case w.in <- sourceIDs:
	default:
		w.dropped.Add(1)
		select {
		case w.full <- struct{}{}:
		default:
		}
	}
}

// Dropped is how many writes the full queue dropped since start.
func (w *Worker) Dropped() int64 { return w.dropped.Load() }

// Run blocks until ctx is done.
func (w *Worker) Run(ctx context.Context) {
	w.init()
	w.begin(w.now())
	tick := time.NewTicker(or(w.SafetyTick, DefaultSafetyTick))
	defer tick.Stop()
	timer := time.NewTimer(or(w.StartSweep, DefaultStartSweep))
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case ids := <-w.in:
			w.receive(w.now(), ids)
		case <-w.full:
			w.overflowed(w.now())
		case <-tick.C:
			w.sweepBy(w.now())
		case <-timer.C:
		}
		wait := or(w.SafetyTick, DefaultSafetyTick)
		if next := w.step(ctx, w.now()); !next.IsZero() {
			wait = max(next.Sub(w.now()), 0)
		}
		timer.Reset(wait)
	}
}

// begin schedules the start sweep: what was pending in the process before
// is rebuilt from the ledger by evaluating every customer.
func (w *Worker) begin(now time.Time) {
	w.sweepAt = now.Add(or(w.StartSweep, DefaultStartSweep))
}

// sweepBy makes a sweep due by at, unless one is due earlier.
func (w *Worker) sweepBy(at time.Time) {
	if w.sweepAt.IsZero() || at.Before(w.sweepAt) {
		w.sweepAt = at
	}
}

// receive notes the written Sources. They are mapped to their customers in
// one query when the first of them is due, so a burst of writes costs one
// read of cost_sources, not one per write.
func (w *Worker) receive(now time.Time, ids []string) {
	if len(w.unresolved) == 0 && w.resolveTries == 0 {
		w.resolveAt = now.Add(or(w.Debounce, DefaultDebounce))
	}
	for _, id := range ids {
		if _, ok := w.unresolved[id]; !ok {
			w.unresolved[id] = now
		}
	}
}

func (w *Worker) overflowed(now time.Time) {
	slog.Warn("evaluation on ledger write: the queue was full; every customer is evaluated", "dropped", w.dropped.Load())
	w.sweepBy(now.Add(or(w.Debounce, DefaultDebounce)))
}

// drain takes every write the queue holds without waiting.
func (w *Worker) drain(now time.Time) {
	for {
		select {
		case ids := <-w.in:
			w.receive(now, ids)
		case <-w.full:
			w.overflowed(now)
		default:
			return
		}
	}
}

// step does what is due at now and returns when the next thing is due,
// zero when nothing is.
func (w *Worker) step(ctx context.Context, now time.Time) time.Time {
	w.drain(now)
	if len(w.unresolved) > 0 && !now.Before(w.resolveAt) {
		w.resolve(ctx, now)
	}
	if !w.sweepAt.IsZero() && !now.Before(w.sweepAt) {
		w.sweep(ctx, now)
	}
	var due []string
	for c, e := range w.pending {
		if !now.Before(e.due) {
			due = append(due, c)
		}
	}
	if len(due) > 0 {
		sort.Strings(due)
		w.evaluate(ctx, now, due)
	}
	return w.next()
}

// resolve maps the written Sources to their customers; each customer's
// window opens at the first write of any of its Sources.
func (w *Worker) resolve(ctx context.Context, now time.Time) {
	ids := make([]string, 0, len(w.unresolved))
	for id := range w.unresolved {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	owner, err := w.Customers(ctx, ids)
	if err != nil {
		w.resolveTries++
		d := w.backoff(w.resolveTries)
		w.resolveAt = now.Add(d)
		slog.Warn("evaluation on ledger write: the customers of the written Sources are not known; asked again", "sources", len(ids), "in", d, "error", err)
		return
	}
	w.resolveTries = 0
	window := or(w.Debounce, DefaultDebounce)
	for _, id := range ids {
		// A Source that no longer exists took its rows with it; that moved
		// the global budgets, which the customer "" evaluates.
		c := owner[id]
		due := w.unresolved[id].Add(window)
		if e, ok := w.pending[c]; ok {
			if due.Before(e.due) {
				e.due = due
			}
		} else {
			w.pending[c] = &entry{due: due}
		}
		delete(w.unresolved, id)
	}
}

// sweep evaluates every customer. It covers every write received before it,
// so what was pending is done; the customers it leaves not known wait again.
func (w *Worker) sweep(ctx context.Context, now time.Time) {
	unknown, err := w.Evaluate(ctx, nil)
	if err != nil {
		w.sweepTries++
		d := w.backoff(w.sweepTries)
		w.sweepAt = now.Add(d)
		slog.Warn("evaluation of every customer: not known; evaluated again", "in", d, "error", err)
		return
	}
	slog.Info("evaluation of every customer", "unknown", len(unknown))
	w.sweepTries = 0
	w.sweepAt = time.Time{}
	tries := map[string]int{}
	for c, e := range w.pending {
		tries[c] = e.tries
		delete(w.pending, c)
	}
	for _, u := range unknown {
		w.again(now, u.CustomerID, tries[u.CustomerID]+1, u.Reason)
	}
}

// evaluate runs one evaluation over the customers that are due.
func (w *Worker) evaluate(ctx context.Context, now time.Time, due []string) {
	tries := map[string]int{}
	for _, c := range due {
		tries[c] = w.pending[c].tries
		delete(w.pending, c)
	}
	unknown, err := w.Evaluate(ctx, due)
	if err != nil {
		for _, c := range due {
			w.again(now, c, tries[c]+1, err.Error())
		}
		return
	}
	for _, u := range unknown {
		w.again(now, u.CustomerID, tries[u.CustomerID]+1, u.Reason)
	}
}

// again makes a customer whose standing is not known due after the backoff
// of its tries.
func (w *Worker) again(now time.Time, customerID string, tries int, reason string) {
	e, ok := w.pending[customerID]
	if !ok {
		e = &entry{}
		w.pending[customerID] = e
	}
	e.tries = max(e.tries, tries)
	d := w.backoff(e.tries)
	e.due, e.reason = now.Add(d), reason
	slog.Warn("evaluation on ledger write: not known; evaluated again", "customer", customerID, "reason", reason, "in", d)
}

// backoff is RetryMin doubled per try after the first, at most RetryMax.
func (w *Worker) backoff(tries int) time.Duration {
	lo, hi := or(w.RetryMin, DefaultRetryMin), or(w.RetryMax, DefaultRetryMax)
	d := lo
	for i := 1; i < tries && d < hi; i++ {
		d *= 2
	}
	return min(d, hi)
}

// next is when the next thing is due, zero when nothing is.
func (w *Worker) next() time.Time {
	var at time.Time
	earlier := func(t time.Time) {
		if at.IsZero() || t.Before(at) {
			at = t
		}
	}
	for _, e := range w.pending {
		earlier(e.due)
	}
	if len(w.unresolved) > 0 {
		earlier(w.resolveAt)
	}
	if !w.sweepAt.IsZero() {
		earlier(w.sweepAt)
	}
	return at
}
