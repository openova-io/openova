package events

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"
)

// BindWait is how long a service waits at start for the declared Stream
// instead of exiting while it is briefly unavailable. When a node restarts,
// the JetStream replicas of CATALYST_ORG move and for some seconds the Stream
// answers "stream is offline" (err_code 10118). A service that exits on that
// answer is restarted with back-off and goes over the gate's restart limit
// (FND-G04, hw307 29 Nov 2026: organizations 3 restarts, provisioning 2).
// The caller keeps its Pod not Ready while it waits. The zero BindWait tries
// once.
type BindWait struct {
	// First is the wait after the first failed attempt. Each later wait
	// doubles.
	First time.Duration
	// Longest caps a single wait.
	Longest time.Duration
	// Budget caps the sum of the waits. When it is spent, the last error
	// is returned and the caller exits.
	Budget time.Duration
	// Sleep waits d or until ctx ends. Nil means a timer. Tests pass a
	// fake clock.
	Sleep func(ctx context.Context, d time.Duration) error
}

// DefaultBindWait waits 1 s, doubles up to 30 s, and stops after 10
// minutes in all: a node restart moves the Stream in well under that.
var DefaultBindWait = BindWait{First: time.Second, Longest: 30 * time.Second, Budget: 10 * time.Minute}

// NewMultiSubscriberWaiting is NewMultiSubscriber with retries of the Stream
// bind, on the bounded back-off of w. A configuration error (no NATS, no
// Group, no event types, or a Stream that answers without a declared
// subject) is returned at once, because waiting cannot repair it.
func NewMultiSubscriberWaiting(ctx context.Context, cfg MultiSubscriberConfig, w BindWait) (*MultiSubscriber, error) {
	m, err := newMultiSubscriber(cfg)
	if err != nil {
		return nil, err
	}
	sleep := w.Sleep
	if sleep == nil {
		sleep = sleepOrDone
	}
	next, spent := w.First, time.Duration(0)
	for attempt := 1; ; attempt++ {
		err := m.bindStream(ctx)
		if err == nil {
			if attempt > 1 {
				slog.Info("stream bound after waiting", "group", m.group, "stream", m.stream, "attempts", attempt, "waited", spent)
			}
			return m, nil
		}
		d := min(next, w.Longest, w.Budget-spent)
		if d <= 0 || ctx.Err() != nil || errors.Is(err, errStreamLacksSubject) {
			if attempt == 1 {
				return nil, err
			}
			return nil, fmt.Errorf("events: %s: stream %s not bound after %d attempts in %s: %w", m.group, m.stream, attempt, spent, err)
		}
		slog.Warn("stream unavailable; not ready, binding again", "group", m.group, "stream", m.stream, "attempt", attempt, "retry_in", d, "error", err)
		if err := sleep(ctx, d); err != nil {
			return nil, fmt.Errorf("events: %s: wait for stream %s: %w", m.group, m.stream, err)
		}
		spent += d
		// Capped before it doubles again, so a long Budget never overflows
		// next into a negative wait that would end the loop early.
		next = min(next*2, w.Longest)
	}
}

func sleepOrDone(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}
