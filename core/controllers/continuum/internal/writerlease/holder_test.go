package writerlease

import (
	"context"
	"errors"
	"net/http/httptest"
	"testing"
	"time"
)

func testHolder(srv *httptest.Server, clk *clock, region string) *Holder {
	return &Holder{Client: testClient(srv), Slot: slot, Region: region, TTL: 60 * time.Second, Now: clk.Now}
}

// A holder that cannot renew stops acting before the Worker lets another
// region take the slot: its own deadline is TTL minus Margin from the start of
// the last granted request.
func TestHolderStopsWhenItCannotRenew(t *testing.T) {
	clk := newClock()
	w := newWorker(clk.Now)
	srv := httptest.NewServer(w)
	defer srv.Close()
	ctx := context.Background()
	h := testHolder(srv, clk, "fsn")

	if _, _, err := h.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	if err := h.Acquire(ctx); err != nil {
		t.Fatalf("acquire: %v", err)
	}
	clk.Add(20 * time.Second)
	if err := h.Renew(ctx); err != nil {
		t.Fatalf("renew: %v", err)
	}
	// The deadline is now 10:00:20 + 50 s = 10:01:10.
	w.down = true
	clk.Add(20 * time.Second)
	if err := h.Renew(ctx); err == nil || errors.Is(err, ErrLost) {
		t.Fatalf("renew with the Worker down: err=%v, want a non-CAS error", err)
	}
	if !h.Holds() {
		t.Fatal("a failed renew before the deadline ended the hold; it must last until the deadline")
	}
	clk.Add(29 * time.Second) // 10:01:09
	if !h.Holds() {
		t.Fatal("holder stopped before its deadline")
	}
	clk.Add(time.Second) // 10:01:10
	if h.Holds() {
		t.Fatal("holder still acts at its deadline, 10 s before the Worker's expiry")
	}
	l := w.slots[slot]
	if l.ExpiresAt != "2026-12-01T10:01:20Z" {
		t.Fatalf("Worker expiry %s, want 10:01:20 (the holder stops 10 s earlier)", l.ExpiresAt)
	}
}

// A refused renew ends the hold at once and records who holds the slot.
func TestHolderRefusedRenewEndsTheHold(t *testing.T) {
	clk := newClock()
	w := newWorker(clk.Now)
	srv := httptest.NewServer(w)
	defer srv.Close()
	ctx := context.Background()
	fsn, hel := testHolder(srv, clk, "fsn"), testHolder(srv, clk, "hel")

	if err := fsn.Acquire(ctx); err != nil {
		t.Fatal(err)
	}
	clk.Add(61 * time.Second)
	if _, _, err := hel.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	if err := hel.Acquire(ctx); err != nil {
		t.Fatalf("acquire of an expired slot: %v", err)
	}
	if err := fsn.Renew(ctx); !errors.Is(err, ErrLost) {
		t.Fatalf("renew after the slot moved: err=%v, want ErrLost", err)
	}
	if fsn.Holds() {
		t.Fatal("refused renew left fsn holding")
	}
	seen, found := fsn.Seen()
	if !found || seen.Holder != "hel" || seen.Generation != 2 {
		t.Fatalf("fsn saw %+v found=%v, want hel at generation 2", seen, found)
	}
	if !hel.Holds() {
		t.Fatal("hel does not hold the slot it took")
	}
}

// A renew the Worker refuses ends the hold at once, well before the holder's
// own deadline: the slot has moved, so the holder must not act for the rest of
// its TTL.
func TestHolderRefusedRenewBeforeTheDeadline(t *testing.T) {
	clk := newClock()
	w := newWorker(clk.Now)
	srv := httptest.NewServer(w)
	defer srv.Close()
	ctx := context.Background()
	fsn := testHolder(srv, clk, "fsn")
	if err := fsn.Acquire(ctx); err != nil {
		t.Fatal(err)
	}
	clk.Add(20 * time.Second) // the deadline is 10:00:50
	w.slots[slot] = Lease{Holder: "hel", AcquiredAt: "2026-12-01T10:00:20Z", ExpiresAt: "2026-12-01T10:01:20Z", Generation: 2}
	if err := fsn.Renew(ctx); !errors.Is(err, ErrLost) {
		t.Fatalf("renew of a slot another region holds: err=%v, want ErrLost", err)
	}
	if fsn.Holds() {
		t.Fatal("a refused renew left fsn holding until its deadline")
	}
}

// Refresh ends the hold when the slot names another holder or none.
func TestHolderRefreshFollowsTheSlot(t *testing.T) {
	clk := newClock()
	w := newWorker(clk.Now)
	srv := httptest.NewServer(w)
	defer srv.Close()
	ctx := context.Background()
	h := testHolder(srv, clk, "fsn")
	if err := h.Acquire(ctx); err != nil {
		t.Fatal(err)
	}
	if _, _, err := h.Refresh(ctx); err != nil || !h.Holds() {
		t.Fatalf("refresh of its own slot: err=%v holds=%v, want holding", err, h.Holds())
	}
	w.slots[slot] = Lease{Holder: "hel", ExpiresAt: "2026-12-01T11:00:00Z", Generation: 7}
	l, found, err := h.Refresh(ctx)
	if err != nil || !found || l.Holder != "hel" {
		t.Fatalf("refresh: %+v found=%v err=%v", l, found, err)
	}
	if h.Holds() {
		t.Fatal("slot names hel, fsn still holds")
	}
}

// Release ends the hold before the request, and the released shell is
// takeable at the next generation.
func TestHolderRelease(t *testing.T) {
	clk := newClock()
	w := newWorker(clk.Now)
	srv := httptest.NewServer(w)
	defer srv.Close()
	ctx := context.Background()
	fsn, hel := testHolder(srv, clk, "fsn"), testHolder(srv, clk, "hel")
	if err := fsn.Acquire(ctx); err != nil {
		t.Fatal(err)
	}
	if err := fsn.Release(ctx); err != nil {
		t.Fatalf("release: %v", err)
	}
	if fsn.Holds() {
		t.Fatal("fsn holds after its release")
	}
	if seen, _ := fsn.Seen(); seen.Generation != 2 || seen.Holder != "" {
		t.Fatalf("fsn saw %+v after the release, want an empty holder at generation 2", seen)
	}
	if _, _, err := hel.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	if err := hel.Acquire(ctx); err != nil {
		t.Fatalf("acquire of a released slot before its expiry: %v", err)
	}
	if got := w.slots[slot]; got.Holder != "hel" || got.Generation != 3 {
		t.Fatalf("slot %+v, want hel at generation 3", got)
	}
}
