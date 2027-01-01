package lifecycle

import (
	"errors"
	"log/slog"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/store"
)

func archiveTestLoop(loops *Loops, state *ArchiveState, send func() error) ArchiveLoop {
	return ArchiveLoop{
		Loops: loops, Log: slog.New(slog.DiscardHandler), ID: "a", Interval: time.Millisecond, State: state,
		Send: send, Due: func() bool { return true }, Save: func() {},
	}
}

// TestArchiveLoopSendsUntilConfirmed: every refusal is on record while the loop
// waits, and it ends with the first confirmation.
func TestArchiveLoopSendsUntilConfirmed(t *testing.T) {
	var loops Loops
	var state ArchiveState
	state.Owe()
	if s := state.Get(); s.Settled() || s.Waiting == "" || s.Attempts != 0 {
		t.Fatalf("an owed archive is on record as %+v", s)
	}
	sends := 0
	l := archiveTestLoop(&loops, &state, func() error {
		if sends++; sends < 4 {
			return errors.New("the store is sealed")
		}
		return nil
	})
	var saved []*store.ArchiveDelivery
	l.Save = func() { saved = append(saved, state.Get()) }
	l.Run()
	if sends != 4 || len(saved) != 4 {
		t.Fatalf("%d sends, %d saves, want 4 of each", sends, len(saved))
	}
	for _, s := range saved[:3] {
		if s.Settled() || !strings.Contains(s.Waiting, "the store is sealed") {
			t.Errorf("a refused archive is on record as %+v", s)
		}
	}
	if s := state.Get(); s.ConfirmedAt == nil || s.Waiting != "" || s.Attempts != 4 || !state.Settled() {
		t.Errorf("the confirmed archive is on record as %+v", s)
	}
	if l.Run(); sends != 4 {
		t.Error("a confirmed archive was sent again")
	}
	if got := loops.Standing("a"); len(got) != 0 {
		t.Errorf("the ended loop still stands: %v", got)
	}
}

// TestArchiveLoopOwedAgain: an Owe that comes while a send is on its way is not
// settled by that send, also when the second Run finds the loop there already.
func TestArchiveLoopOwedAgain(t *testing.T) {
	var loops Loops
	var state ArchiveState
	var sends atomic.Int32
	var l ArchiveLoop
	l = archiveTestLoop(&loops, &state, func() error {
		if sends.Add(1) == 1 {
			state.Owe()
			l.Run() // returns at once: the loop runs
		}
		return nil
	})
	l.Run()
	if n := sends.Load(); n != 2 || !state.Settled() {
		t.Errorf("%d sends, settled = %t, want 2 and true", n, state.Settled())
	}
}

// TestArchiveLoopEnds: without a work folder there is nothing to wait for; a
// record that is no longer due is neither sent to nor written back; a panic
// ends the loop and no other.
func TestArchiveLoopEnds(t *testing.T) {
	var loops Loops
	var empty ArchiveState
	archiveTestLoop(&loops, &empty, func() error { return ErrNothingToSend }).Run()
	if s := empty.Get(); !s.NothingToSend || s.ConfirmedAt != nil || !s.Settled() {
		t.Errorf("no work folder is on record as %+v", s)
	}

	var released ArchiveState
	archiveTestLoop(&loops, &released, func() error { return ErrReleasedFromParent }).Run()
	if s := released.Get(); !s.ReleasedFromParent || s.ConfirmedAt != nil || s.Waiting != "" || !s.Settled() {
		t.Errorf("an installation that refuses its parent is on record as %+v", s)
	}

	var gone ArchiveState
	due, sends := true, 0
	l := archiveTestLoop(&loops, &gone, func() error { sends++; due = false; return errors.New("no answer") })
	l.Due = func() bool { return due }
	l.Save = func() { t.Error("a record that is no longer due was written back") }
	l.Run()
	if l.Run(); sends != 1 {
		t.Errorf("%d sends to an installation that is no longer due, want 1", sends)
	}

	var broken ArchiveState
	archiveTestLoop(&loops, &broken, func() error { panic("broken") }).Run()
	if got := loops.Standing("a"); len(got) != 0 || broken.Settled() {
		t.Errorf("after a panic the loops %v stand, settled = %t", got, broken.Settled())
	}
}
