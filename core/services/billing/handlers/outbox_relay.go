package handlers

// outbox_relay.go: publishes the rows of the billing event outbox
// (store.event_outbox) on the bus.
//
// A billing write and its event commit in one transaction: the row is the
// promise that the event will be sent. The relay sends each row as a
// CloudEvent whose id, and Nats-Msg-Id, is the row's identifier, and marks the
// row published only after the bus acknowledged it. A row whose publish failed
// stays due and is sent again with the same identifier; the bus drops a repeat
// inside its de-duplication window, and every consumer of an outbox event
// accepts the same event twice (delivery is at-least-once).
//
// Rows go out in created_at order. A publish failure ends the pass at that
// row, so a later row never overtakes an earlier one, and the next pass waits
// a back-off of 1 s doubling up to 60 s; a pass without failure resets it.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"time"

	"github.com/openova-io/openova/core/services/billing/store"
)

const (
	// DefaultOutboxRelayInterval is how long the relay waits between passes
	// while the bus answers: a credited wallet reaches the engine within about
	// this time.
	DefaultOutboxRelayInterval = 2 * time.Second

	// DefaultOutboxRelayBatch is the most rows one pass reads.
	DefaultOutboxRelayBatch = 100

	// outboxRelayBackoffFirst and outboxRelayBackoffMax bound the wait after
	// a failed pass.
	outboxRelayBackoffFirst = time.Second
	outboxRelayBackoffMax   = 60 * time.Second

	// outboxCloudEventsType prefixes the NATS subject in the type attribute.
	outboxCloudEventsType = "io.openova."
)

// outboxStore is the slice of *store.Store the relay uses.
type outboxStore interface {
	ListDueOutbox(ctx context.Context, limit int) ([]store.OutboxEvent, error)
	MarkOutboxPublished(ctx context.Context, id string) error
	RecordOutboxFailure(ctx context.Context, id, reason string) error
}

// outboxPublisher publishes one message with a JetStream message identifier
// and returns after the acknowledgement (*events.NATSConn).
type outboxPublisher interface {
	PublishRaw(ctx context.Context, subject, msgID string, body []byte) error
}

// OutboxRelay sends the due outbox rows on the bus.
type OutboxRelay struct {
	Store     outboxStore
	Publisher outboxPublisher
	// Source is the CloudEvents source: "billing/<sovereign-fqdn>", or
	// "billing" when the Sovereign has no name (a dev loop).
	Source string
	// Interval and Batch default to the Default… constants above.
	Interval time.Duration
	Batch    int
	// Wait waits d between two passes and reports false when ctx ended first;
	// nil waits on a timer. Tests inject it so that no test waits on time.
	Wait func(ctx context.Context, d time.Duration) bool
}

// wired reports whether the relay has a store and a publisher; a typed nil
// pointer in either interface counts as missing.
func (r *OutboxRelay) wired() bool {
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

// timerWait waits d on a timer and reports false when ctx ended first.
func timerWait(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

func (r *OutboxRelay) wait(ctx context.Context, d time.Duration) bool {
	if r.Wait != nil {
		return r.Wait(ctx, d)
	}
	return timerWait(ctx, d)
}

// outboxCloudEvent is the envelope of an outbox row on the bus.
type outboxCloudEvent struct {
	SpecVersion     string          `json:"specversion"`
	ID              string          `json:"id"`
	Type            string          `json:"type"`
	Source          string          `json:"source"`
	Subject         string          `json:"subject,omitempty"`
	Time            time.Time       `json:"time"`
	DataContentType string          `json:"datacontenttype"`
	Data            json.RawMessage `json:"data"`
}

func (r *OutboxRelay) interval() time.Duration {
	if r.Interval > 0 {
		return r.Interval
	}
	return DefaultOutboxRelayInterval
}

func (r *OutboxRelay) batch() int {
	if r.Batch > 0 {
		return r.Batch
	}
	return DefaultOutboxRelayBatch
}

// outboxBackoff is the wait after the given number of failed passes in a
// row: 1 s, 2 s, 4 s and so on, never more than 60 s.
func outboxBackoff(failures int) time.Duration {
	wait := outboxRelayBackoffFirst
	for i := 1; i < failures; i++ {
		wait *= 2
		if wait >= outboxRelayBackoffMax {
			return outboxRelayBackoffMax
		}
	}
	return wait
}

// Run sends passes until ctx is done: a pass at once, then the interval, or
// the back-off after a failed pass.
func (r *OutboxRelay) Run(ctx context.Context) {
	if !r.wired() {
		slog.Warn("outbox relay not wired: billing events stay in the outbox and the engine never hears of them")
		return
	}
	slog.Info("outbox relay started", "interval", r.interval(), "batch", r.batch(), "source", r.Source)
	failures := 0
	for {
		wait := r.interval()
		if _, err := r.Sweep(ctx); err != nil {
			failures++
			wait = outboxBackoff(failures)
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

// Sweep sends one pass and returns how many rows it marked published. It
// stops at the first row it could not publish or mark, and returns the error;
// that row and every later one stay due.
func (r *OutboxRelay) Sweep(ctx context.Context) (int, error) {
	if !r.wired() {
		return 0, errors.New("outbox relay: not wired")
	}
	rows, err := r.Store.ListDueOutbox(ctx, r.batch())
	if err != nil {
		return 0, err
	}
	sent := 0
	for _, row := range rows {
		body, err := json.Marshal(outboxCloudEvent{
			SpecVersion:     "1.0",
			ID:              row.ID,
			Type:            outboxCloudEventsType + row.Subject,
			Source:          r.Source,
			Subject:         row.CESubject,
			Time:            row.CreatedAt.UTC(),
			DataContentType: "application/json",
			Data:            row.Payload,
		})
		if err == nil {
			err = r.Publisher.PublishRaw(ctx, row.Subject, row.ID, body)
		}
		if err != nil {
			if rerr := r.Store.RecordOutboxFailure(ctx, row.ID, err.Error()); rerr != nil {
				slog.Warn("outbox relay: could not record the failure", "id", row.ID, "error", rerr)
			}
			return sent, fmt.Errorf("outbox relay: publish %s on %s: %w", row.ID, row.Subject, err)
		}
		// The bus has the event. A failed mark leaves the row due: the next
		// pass sends it again with the same identifier.
		if err := r.Store.MarkOutboxPublished(ctx, row.ID); err != nil {
			return sent, fmt.Errorf("outbox relay: mark %s published: %w", row.ID, err)
		}
		sent++
	}
	return sent, nil
}
