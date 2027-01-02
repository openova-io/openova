// Package boot is the start of a service whose stores may be away.
//
// A node that is drained or restarted takes the databases, the cache and the
// event bus on it away for some minutes, and the services that move off that
// node start at that moment. A service that exits on the first refused
// connection is restarted with back-off and goes over the gate's restart limit
// (FND-G04), although nothing is wrong with it.
//
// The order that avoids it: serve a Gate first, so the port is open (the liveness
// probe of products/catalyst/chart/templates/org-services is a TCP open) and
// /healthz answers 503 (the readiness probe); reach each store with Until;
// then hand the service's own handler to the Gate. The Pod is not Ready and is
// not restarted while it waits.
package boot

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sync/atomic"
	"time"
)

// Wait is a bounded back-off. The zero Wait tries once.
type Wait struct {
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

// DefaultWait waits 1 s, doubles up to 30 s, and stops after 10 minutes in
// all: a node restart brings a store back in well under that.
var DefaultWait = Wait{First: time.Second, Longest: 30 * time.Second, Budget: 10 * time.Minute}

// attemptLimit ends one attempt. A store on a node that is gone answers
// nothing at all, and without a limit one connect would outlast the outage.
const attemptLimit = 10 * time.Second

// Until calls try until it returns no error, on the back-off of w, and
// returns what it returned. what names the store in the log and in the error
// of a budget that is spent. try gets a context that ends after attemptLimit,
// and releases what it opened when it fails.
func Until[T any](ctx context.Context, w Wait, what string, try func(ctx context.Context) (T, error)) (T, error) {
	sleep := w.Sleep
	if sleep == nil {
		sleep = sleepOrDone
	}
	next, spent := w.First, time.Duration(0)
	for attempt := 1; ; attempt++ {
		got, err := once(ctx, try)
		if err == nil {
			if attempt > 1 {
				slog.Info("reached after waiting", "what", what, "attempts", attempt, "waited", spent)
			}
			return got, nil
		}
		var none T
		d := min(next, w.Longest, w.Budget-spent)
		if d <= 0 || ctx.Err() != nil {
			return none, fmt.Errorf("%s: not reached after %d attempts in %s: %w", what, attempt, spent, err)
		}
		slog.Warn("not reached; not ready, trying again", "what", what, "attempt", attempt, "retry_in", d, "error", err)
		if serr := sleep(ctx, d); serr != nil {
			return none, fmt.Errorf("%s: wait: %w", what, errors.Join(serr, err))
		}
		spent += d
		// Capped before it doubles again, so a long Budget never overflows.
		next = min(next*2, w.Longest)
	}
}

func once[T any](ctx context.Context, try func(ctx context.Context) (T, error)) (T, error) {
	attempt, cancel := context.WithTimeout(ctx, attemptLimit)
	defer cancel()
	return try(attempt)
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

// Gate is the handler of a service's port from the first moment of the
// process. Until Handle it answers every request 503.
type Gate struct{ handler atomic.Pointer[http.Handler] }

// Handle gives every request from now on to h.
func (g *Gate) Handle(h http.Handler) { g.handler.Store(&h) }

func (g *Gate) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if h := g.handler.Load(); h != nil {
		(*h).ServeHTTP(w, r)
		return
	}
	http.Error(w, "not ready: the service waits for its stores", http.StatusServiceUnavailable)
}
