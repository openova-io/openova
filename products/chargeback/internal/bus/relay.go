package bus

import (
	"context"
	"encoding/json"
	"log/slog"
	"time"

	"github.com/openova-io/openova/products/chargeback/internal/store"
)

const (
	minBackoff = time.Second      // the first wait after a failure
	maxBackoff = 60 * time.Second // the longest wait after failures in a row
	// DefaultPoll is how long the relay waits after a pass that found the
	// outbox empty.
	DefaultPoll = time.Second
	// DefaultBatch is how many rows one pass reads.
	DefaultBatch = 100
	// DefaultPublishTimeout bounds the wait for one acknowledgement.
	DefaultPublishTimeout = 10 * time.Second
)

// Outbox is what the relay needs of the store (store.Store).
type Outbox interface {
	DueEvents(ctx context.Context, limit int) ([]store.OutboxEvent, error)
	MarkPublished(ctx context.Context, id string) error
	MarkEventFailed(ctx context.Context, id, reason string) error
}

// Publisher sends one event and returns after the bus acknowledged it (Bus).
type Publisher interface {
	Publish(ctx context.Context, natsSubject, id, ceSubject string, at time.Time, data json.RawMessage) error
}

// Relay moves the rows of event_outbox onto the bus: it reads the rows not
// yet published in the order they were written, publishes each with
// Nats-Msg-Id = its id, and marks it published only after the
// acknowledgement. On the first failure it stops the pass, so no later row
// overtakes the one that failed, counts the attempt on the row, and waits
// from 1 second, doubling, up to 60 seconds; a pass that publishes resets the
// wait. One relay goroutine per process.
type Relay struct {
	Store   Outbox
	Bus     Publisher
	Batch   int           // rows per pass; 0 is DefaultBatch
	Poll    time.Duration // wait after an empty pass; 0 is DefaultPoll
	Timeout time.Duration // wait for one acknowledgement; 0 is DefaultPublishTimeout
}

// Run relays until ctx is done.
func (r *Relay) Run(ctx context.Context) {
	poll := r.Poll
	if poll <= 0 {
		poll = DefaultPoll
	}
	wait := minBackoff
	for ctx.Err() == nil {
		n, err := r.Pass(ctx)
		if ctx.Err() != nil {
			return
		}
		switch {
		case err != nil:
			slog.Warn("bus relay: events wait in the outbox", "error", err, "published", n, "retry_in", wait)
			if !sleep(ctx, wait) {
				return
			}
			wait = nextBackoff(wait)
		case n < r.batch():
			// The outbox is empty now: look again after poll.
			wait = minBackoff
			if !sleep(ctx, poll) {
				return
			}
		default:
			// A full batch: more rows may wait, read again at once.
			wait = minBackoff
		}
	}
}

// Pass publishes the rows that wait, at most one batch, in order. It returns
// how many it published and the first error, after which it stops.
func (r *Relay) Pass(ctx context.Context) (int, error) {
	timeout := r.Timeout
	if timeout <= 0 {
		timeout = DefaultPublishTimeout
	}
	due, err := r.Store.DueEvents(ctx, r.batch())
	if err != nil {
		return 0, err
	}
	published := 0
	for _, e := range due {
		pctx, cancel := context.WithTimeout(ctx, timeout)
		err := r.Bus.Publish(pctx, e.Subject, e.ID, e.CESubject, e.CreatedAt, e.Payload)
		cancel()
		if err != nil {
			if merr := r.Store.MarkEventFailed(ctx, e.ID, err.Error()); merr != nil {
				slog.Warn("bus relay: record the failed attempt", "id", e.ID, "error", merr)
			}
			return published, err
		}
		// Acknowledged. If this mark fails the row is published again
		// later, and the repeat is dropped by its Nats-Msg-Id.
		if err := r.Store.MarkPublished(ctx, e.ID); err != nil {
			return published, err
		}
		published++
	}
	return published, nil
}

func (r *Relay) batch() int {
	if r.Batch <= 0 {
		return DefaultBatch
	}
	return r.Batch
}

// nextBackoff doubles a wait, up to maxBackoff.
func nextBackoff(d time.Duration) time.Duration {
	if d *= 2; d > maxBackoff {
		return maxBackoff
	}
	return d
}

// sleep waits d or until ctx is done; it reports whether the wait ran out.
func sleep(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}
