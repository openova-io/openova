package outbox

// relay.go: sends the rows of event_outbox on the bus.
//
// Rows go out in created_at order. A publish failure ends the pass at that
// row, so a later row never overtakes an earlier one, and the next pass waits
// a back-off of 1 s doubling up to 60 s; a pass without failure resets it.
//
// With several replicas one relay sends at a time (Exclusive): two that send
// at once would send each row twice and could reorder an Organization's events.

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"time"
)

const (
	// DefaultInterval is how long the relay waits between passes while the bus
	// answers: a change reaches its readers within about this time.
	DefaultInterval = 2 * time.Second

	// DefaultBatch is the most rows one pass reads.
	DefaultBatch = 100

	// Retention is how long a published row stays.
	Retention = 7 * 24 * time.Hour

	// cleanupInterval and cleanupRetry are the waits between two deletions of
	// published rows, and after one that failed.
	cleanupInterval = time.Hour
	cleanupRetry    = time.Minute

	// backoffFirst and backoffMax bound the wait after a failed pass.
	backoffFirst = time.Second
	backoffMax   = 60 * time.Second
)

// Store is what the relay needs of the table.
type Store interface {
	ListDueOutbox(ctx context.Context, limit int) ([]Event, error)
	MarkOutboxPublished(ctx context.Context, id string) error
	RecordOutboxFailure(ctx context.Context, id, reason string) error
}

// Exclusive is a Store that lets one relay at a time run a pass. A store on a
// database implements it (Table).
type Exclusive interface {
	ExclusiveOutbox(ctx context.Context, pass func(ctx context.Context, s Store) error) (ran bool, err error)
}

// cleaner is a Store that deletes published rows; the Store a Table gives a
// pass is one.
type cleaner interface {
	DeletePublishedOutbox(ctx context.Context, age time.Duration) (int64, error)
}

// Publisher publishes one message with a JetStream message identifier and
// returns after the acknowledgement (*events.NATSConn).
type Publisher interface {
	PublishRaw(ctx context.Context, subject, msgID string, body []byte) error
}

// Relay sends the due outbox rows on the bus. One goroutine runs it.
type Relay struct {
	Store     Store
	Publisher Publisher
	// Source is the source of the events: the service's name, or
	// "<service>/<sovereign-fqdn>".
	Source string
	// Interval and Batch default to the Default… constants above.
	Interval time.Duration
	Batch    int
	// Wait waits d between two passes and reports false when ctx ended first;
	// nil waits on a timer. Tests inject it so that no test waits on time.
	Wait func(ctx context.Context, d time.Duration) bool

	// nextCleanup is when published rows are deleted next.
	nextCleanup time.Time
}

// wired reports whether the relay has a store and a publisher; a typed nil
// pointer in either interface counts as missing.
func (r *Relay) wired() bool {
	return r != nil && !isNil(r.Store) && !isNil(r.Publisher)
}

// isNil reports whether v is nil or an interface holding a nil pointer, map,
// channel, function or slice.
func isNil(v any) bool {
	if v == nil {
		return true
	}
	rv := reflect.ValueOf(v)
	switch rv.Kind() {
	case reflect.Pointer, reflect.Map, reflect.Chan, reflect.Func, reflect.Interface, reflect.Slice:
		return rv.IsNil()
	}
	return false
}

// TimerWait waits d on a timer and reports false when ctx ended first.
func TimerWait(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

func (r *Relay) wait(ctx context.Context, d time.Duration) bool {
	if r.Wait != nil {
		return r.Wait(ctx, d)
	}
	return TimerWait(ctx, d)
}

func (r *Relay) interval() time.Duration {
	if r.Interval > 0 {
		return r.Interval
	}
	return DefaultInterval
}

func (r *Relay) batch() int {
	if r.Batch > 0 {
		return r.Batch
	}
	return DefaultBatch
}

// Backoff is the wait after the given number of failed passes in a row: 1 s,
// 2 s, 4 s and so on, never more than 60 s.
func Backoff(failures int) time.Duration {
	wait := backoffFirst
	for i := 1; i < failures; i++ {
		wait *= 2
		if wait >= backoffMax {
			return backoffMax
		}
	}
	return wait
}

// Run sends passes until ctx is done: a pass at once, then the interval, or
// the back-off after a failed pass.
func (r *Relay) Run(ctx context.Context) {
	if !r.wired() {
		slog.Warn("outbox relay not wired: the events stay in the outbox and no reader hears of them")
		return
	}
	slog.Info("outbox relay started", "interval", r.interval(), "batch", r.batch(), "source", r.Source)
	failures := 0
	for {
		wait := r.interval()
		if _, err := r.Sweep(ctx); err != nil {
			failures++
			wait = Backoff(failures)
			slog.Warn("outbox relay: pass failed, the rows stay due", "error", err, "retry_in", wait)
		} else {
			failures = 0
		}
		if !r.wait(ctx, wait) {
			slog.Info("outbox relay stopped", "reason", ctx.Err())
			return
		}
	}
}

// Sweep sends one pass and returns how many rows it marked published. It stops
// at the first row it could not publish or mark, and returns the error; that
// row and every later one stay due. While another relay sends, a pass does
// nothing and is no failure.
func (r *Relay) Sweep(ctx context.Context) (int, error) {
	if !r.wired() {
		return 0, errors.New("outbox relay: not wired")
	}
	exclusive, ok := r.Store.(Exclusive)
	if !ok {
		return r.pass(ctx, r.Store)
	}
	sent := 0
	_, err := exclusive.ExclusiveOutbox(ctx, func(ctx context.Context, s Store) error {
		var err error
		sent, err = r.pass(ctx, s)
		return err
	})
	return sent, err
}

func (r *Relay) pass(ctx context.Context, s Store) (int, error) {
	r.cleanup(ctx, s)
	due, err := s.ListDueOutbox(ctx, r.batch())
	if err != nil {
		return 0, err
	}
	sent := 0
	for _, row := range due {
		body, err := encode(row, r.Source)
		if err == nil {
			err = r.Publisher.PublishRaw(ctx, row.Subject, row.ID, body)
		}
		if err != nil {
			if rerr := s.RecordOutboxFailure(ctx, row.ID, err.Error()); rerr != nil {
				slog.Warn("outbox relay: could not record the failure", "id", row.ID, "error", rerr)
			}
			return sent, fmt.Errorf("outbox relay: publish %s on %s: %w", row.ID, row.Subject, err)
		}
		// The bus has the event. A failed mark leaves the row due: the next
		// pass sends it again with the same identifier.
		if err := s.MarkOutboxPublished(ctx, row.ID); err != nil {
			return sent, fmt.Errorf("outbox relay: mark %s published: %w", row.ID, err)
		}
		sent++
	}
	return sent, nil
}

// cleanup deletes published rows after Retention, in the first pass and then
// once an hour. It runs before the rows are sent, so that a bus that is down
// keeps no row longer; a failure is logged and holds up no event.
func (r *Relay) cleanup(ctx context.Context, s Store) {
	c, ok := s.(cleaner)
	now := time.Now()
	if !ok || now.Before(r.nextCleanup) {
		return
	}
	n, err := c.DeletePublishedOutbox(ctx, Retention)
	if err != nil {
		r.nextCleanup = now.Add(cleanupRetry)
		slog.Warn("outbox relay: could not delete old published rows", "error", err)
		return
	}
	r.nextCleanup = now.Add(cleanupInterval)
	if n > 0 {
		slog.Info("outbox relay: deleted old published rows", "rows", n)
	}
}
