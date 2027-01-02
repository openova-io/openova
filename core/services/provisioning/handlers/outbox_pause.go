package handlers

// outbox_pause.go: how long the events of an Organization wait after a refusal.
//
// The pattern is a retry with exponential backoff, a bound and a random part.
// The pause belongs to the Organization, as the order does: what waits behind a
// refused event waits with it. The number of refusals and the time of the next
// try are kept in the store (store.Pause), so a new process goes on where the
// last one stopped, and two processes see each other's.

import (
	"cmp"
	"context"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"sync"
	"time"

	"github.com/openova-io/openova/core/services/provisioning/store"
)

const (
	// outboxRetry is the pause after the first refusal. It doubles pauseDoublings
	// times: 5, 10, 20 and then always 40 seconds, each with up to a quarter more.
	// So no pause is longer than 50 seconds: an event leaves within one minute of
	// the broker taking events again, and a copy comes within the two minutes in
	// which the broker drops it, when it had accepted the event too late for us.
	outboxRetry    = 5 * time.Second
	pauseDoublings = 3
	pauseTimeout   = 3 * time.Second
)

// pauseAfter is the pause after so many refusals in a row. The random part keeps
// the Organizations that were refused together from coming back together.
func (h *Handler) pauseAfter(refusals int) time.Duration {
	pause := cmp.Or(h.retryAfter, outboxRetry) << min(max(refusals, 1)-1, pauseDoublings)
	return pause + rand.N(pause/4+1) //nolint:gosec // spreads retries, guards nothing
}

// longestPause is the bound of pauseAfter.
func (h *Handler) longestPause() time.Duration {
	pause := cmp.Or(h.retryAfter, outboxRetry) << pauseDoublings
	return pause + pause/4
}

// pausedError says that an Organization's events are not tried yet.
type pausedError struct{ left time.Duration }

func (e pausedError) Error() string {
	return fmt.Sprintf("the next try is in %s", e.left.Round(time.Millisecond))
}

// pauses holds the pauses this process knows, and the Organizations whose pause
// has ended and that RunOutbox has not tried yet.
type pauses struct {
	mu    sync.Mutex
	known map[string]*knownPause
	ended map[string]bool
}

type knownPause struct {
	store.Pause
	timer *time.Timer
}

// begin sets the pause of an Organization. ended is called after it.
func (p *pauses) begin(pause store.Pause, left time.Duration, ended func()) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if before := p.known[pause.Organization]; before != nil {
		before.timer.Stop()
	}
	if p.known == nil {
		p.known, p.ended = map[string]*knownPause{}, map[string]bool{}
	}
	p.known[pause.Organization] = &knownPause{pause, time.AfterFunc(left, func() {
		p.mu.Lock()
		p.ended[pause.Organization] = true
		p.mu.Unlock()
		ended()
	})}
}

// forget drops the pause of an Organization whose events have left.
func (p *pauses) forget(organization string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if known := p.known[organization]; known != nil {
		known.timer.Stop()
		delete(p.known, organization)
	}
	delete(p.ended, organization)
}

// newest is the pause of an Organization: the stored one, or the one this process
// knows when the store did not take it.
func (p *pauses) newest(organization string, stored *store.Pause) *store.Pause {
	p.mu.Lock()
	defer p.mu.Unlock()
	known := p.known[organization]
	if known == nil || stored != nil && (stored.Event != known.Event || stored.Tries >= known.Tries) {
		return stored
	}
	return &known.Pause
}

// takeEnded names the Organizations whose pause has ended since the last call.
func (p *pauses) takeEnded() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	var out []string
	for organization := range p.ended {
		out = append(out, organization)
	}
	clear(p.ended)
	return out
}

// pausedFor says how long the event still waits for its next try. A time further
// away than any pause comes from a clock that was wrong: it has passed.
func (h *Handler) pausedFor(p *store.Pause, event string) time.Duration {
	if p == nil || p.Event != event {
		return 0
	}
	left := time.Until(p.Until)
	if left <= 0 || left > h.longestPause() {
		return 0
	}
	return left
}

// refused sets the pause after a refusal and says how long it is. before is the
// pause before it, if the store could be read. A store that does not take the new
// one changes nothing for this process: it has it in memory.
func (h *Handler) refused(ctx context.Context, organization, event string, before *store.Pause) time.Duration {
	if before == nil {
		before = h.pauses.newest(organization, nil)
	}
	p := store.Pause{Organization: organization, Event: event, Tries: 1}
	if before != nil && before.Event == event {
		p.Tries = before.Tries + 1
	}
	pause := h.pauseAfter(p.Tries)
	p.Until = time.Now().Add(pause).UTC()
	h.pauses.begin(p, pause, h.Wake.paused)
	// Without an event the outbox itself could not be read.
	if event == "" || ctx.Err() != nil {
		return pause
	}
	ctx, cancel := context.WithTimeout(ctx, pauseTimeout)
	defer cancel()
	if err := h.outbox().KeepPause(ctx, p); err != nil {
		slog.Warn("the pause after a refused event is not kept; this process keeps to it", "tenant_id", organization, "error", err)
	}
	return pause
}
