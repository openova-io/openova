package writerlease

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/openova-io/openova/core/controllers/continuum/internal/controller"
)

// Margin is how long before the Worker's expiry a holder stops acting: a
// commit that started while the holder still held the lease ends before
// another region can take the slot.
const Margin = 10 * time.Second

// Holder is this region's hold on the writer slot. It counts its own deadline
// from the start of the last granted request, so it stops acting on its own
// clock, never later than the Worker lets another region take the slot.
type Holder struct {
	Client Client
	Slot   string
	Region string
	TTL    time.Duration
	Now    func() time.Time

	mu       sync.Mutex
	seen     Lease
	found    bool
	held     bool
	deadline time.Time
	// term counts the holds of this region: one that ended, by a refusal or on
	// this region's clock, and began again is another term.
	term uint64
	// otherUntil is until when a slot that names another holder may be taken for
	// true: a holder that lives writes the slot anew before that.
	otherUntil time.Time
}

func (h *Holder) now() time.Time {
	if h.Now != nil {
		return h.Now()
	}
	return time.Now()
}

// Holds reports whether this region holds the lease now.
func (h *Holder) Holds() bool {
	now := h.now()
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.held && now.Before(h.deadline)
}

// Writer is who holds the slot now, as far as this region can know it on its own
// clock. This region is the holder only while its own hold lasts. Another one is
// it only for so long after its last write as it may act on it itself: that time
// begins when the read that first showed the write was sent, so a slot that
// nobody writes any more, or that this region cannot read any more, names nobody
// after it, however far the two clocks are apart.
func (h *Holder) Writer() controller.WriterHold {
	now := h.now()
	h.mu.Lock()
	defer h.mu.Unlock()
	switch {
	case h.held && now.Before(h.deadline):
		return controller.WriterHold{Region: h.Region, Term: h.term}
	case !h.found || h.seen.Holder == h.Region || !now.Before(h.otherUntil) || !h.seen.HeldAt(now):
		return controller.WriterHold{}
	}
	return controller.WriterHold{Region: h.seen.Holder}
}

// note keeps the slot as an answer to a request sent at start showed it.
func (h *Holder) note(l Lease, found bool, start time.Time) {
	if l.Holder == "" || !found {
		h.otherUntil = time.Time{}
	} else if l.Generation != h.seen.Generation || l.Holder != h.seen.Holder {
		h.otherUntil = start.Add(h.TTL - Margin)
	}
	h.seen, h.found = l, found
}

// Seen is the slot as last read or written; found is false while the slot has
// never been held.
func (h *Holder) Seen() (Lease, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.seen, h.found
}

// Refresh reads the slot. A slot that names another holder, or none, ends this
// region's hold.
func (h *Holder) Refresh(ctx context.Context) (Lease, bool, error) {
	start := h.now()
	l, found, err := h.Client.Get(ctx, h.Slot)
	if err != nil {
		return Lease{}, false, err
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.note(l, found, start)
	if !found || l.Holder != h.Region {
		h.held = false
	}
	return l, found, nil
}

// Acquire takes the slot by compare-and-swap on the generation last seen.
func (h *Holder) Acquire(ctx context.Context) error {
	return h.put(ctx, h.Client.Acquire)
}

// Renew extends the hold. A refused renew ends it at once.
func (h *Holder) Renew(ctx context.Context) error {
	return h.put(ctx, h.Client.Renew)
}

type putFunc func(ctx context.Context, slot, holder string, ttl time.Duration, gen int64) (Lease, error)

func (h *Holder) put(ctx context.Context, op putFunc) error {
	h.mu.Lock()
	gen := h.seen.Generation
	h.mu.Unlock()
	start := h.now()
	l, err := op(ctx, h.Slot, h.Region, h.TTL, gen)
	h.mu.Lock()
	defer h.mu.Unlock()
	if err != nil {
		var lost *LostError
		if errors.As(err, &lost) {
			h.held = false
			h.note(lost.Current, lost.Found, start)
		}
		return err
	}
	if !h.held || !start.Before(h.deadline) {
		h.term++
	}
	h.seen, h.found, h.held = l, true, true
	h.deadline = start.Add(h.TTL - Margin)
	return nil
}

// Release gives the slot up. The hold ends before the request is sent.
func (h *Holder) Release(ctx context.Context) error {
	h.mu.Lock()
	h.held = false
	gen := h.seen.Generation
	h.mu.Unlock()
	start := h.now()
	err := h.Client.Release(ctx, h.Slot, h.Region, gen)
	h.mu.Lock()
	defer h.mu.Unlock()
	var lost *LostError
	switch {
	case err == nil:
		h.seen = Lease{Generation: gen + 1}
	case errors.As(err, &lost):
		h.note(lost.Current, lost.Found, start)
	}
	return err
}
