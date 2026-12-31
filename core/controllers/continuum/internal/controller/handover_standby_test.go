package controller

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/openova-io/openova/core/controllers/continuum/internal/transition"
	"github.com/openova-io/openova/core/controllers/pkg/regionfile"
)

// A lease on main can hold what a promotion may have lost, and the open gap of
// a writer (a move that was under way at the upgrade wrote them there). Both go
// with the lease when it is handed over, and the condition stays.
func TestHandOver_TheRecordOfAGapGoesWithTheLease(t *testing.T) {
	w := newHandOverWorld(t, false, false, false)
	w.s.declares = true
	w.s.stream = &transition.StandbyStream{Peer: "db-b", Streams: transition.True}
	const since = "2026-11-30T10:00:00Z"
	l := movedBefore
	l.Gaps = map[string]transition.StandbyGap{"acme/wp": {Member: "acme/wp", Writer: regionA, Peer: regionB, ReleasedAt: since}}
	l.Promotions = []transition.StandbyGap{{Member: "acme/wp", Writer: regionB, Peer: regionA, ReleasedAt: since, PromotedAt: since, PromotedIn: regionA}}
	w.store.files[mainLease] = leaseBody(t, l)
	w.rounds(t, 60)
	mark, err := transition.ParseLease(w.store.files[mainLease])
	if err != nil || !mark.IsHandOverMark() || len(mark.Gaps) != 1 || len(mark.Promotions) != 1 || mark.Transition != nil {
		t.Fatalf("the mark does not carry them: %+v %v", mark, err)
	}
	lease, err := transition.ParseLease(w.store.files[branchLease])
	if err != nil || len(lease.Promotions) != 1 || lease.Promotions[0].ReleasedAt != since {
		t.Fatalf("the lease branch lost the promotion: %+v %v", lease, err)
	}
	for _, c := range w.order {
		if got := conditionIn(t, c, "PromotedWhileBehind"); !says(got, "since "+since) {
			t.Fatalf("%s: %v", c.Region, got)
		}
	}
}

// The lease branch holds no lease of the group, and the target of a wanted move
// does not answer: no move begins. The writer is asked in Git to wait for that
// same region, and the request is taken back all the same, once the region is
// lost for longer than the bound: also when the writer gives no reading at all.
func TestHandOver_AGroupWithoutALeaseStillStopsWaiting(t *testing.T) {
	for name, reading := range map[string]*transition.StandbyStream{
		"the writer says that it does not follow": {Peer: "db-b", Streams: transition.False},
		"the writer gives no reading":             nil,
	} {
		t.Run(name, func(t *testing.T) {
			w := newHandOverWorld(t, false, false, false)
			w.s.declares = true
			w.s.stream = reading
			w.s.down[regionB] = true
			w.order = w.order[:1] // the lost region does not tick
			w.order[0].GitRegion = regionA
			w.store.files[mainLease] = leaseBody(t, transition.HandOverMark("acme--dr-wp", handOverClock))
			objs, err := regionfile.Parse(regionFile(t, regionA, regionA, regionB))
			if err != nil {
				t.Fatal(err)
			}
			if n, err := regionfile.SetTransitionFields(objs, regionfile.TransitionFields{Primary: regionA, PeerStandby: true}); n == 0 || err != nil {
				t.Fatal(n, err)
			}
			body, err := regionfile.Marshal(objs)
			if err != nil {
				t.Fatal(err)
			}
			w.store.files[regionfile.AppPath(regionA, "wp")] = body
			w.rounds(t, 29) // 290 s
			if got := conditionIn(t, w.order[0], "Ready"); got["reason"] != "TransitionBlocked" {
				t.Fatalf("the move is not held: %v", got)
			}
			if !w.s.fields(regionA).PeerStandby {
				t.Fatal("released before the bound")
			}
			w.rounds(t, 5)
			if f := w.s.fields(regionA); f.PeerStandby || f.Primary != regionA {
				t.Fatalf("the writer still waits for the lost region: %+v\n%s", f, strings.Join(w.store.commits, "\n"))
			}
			if got := conditionIn(t, w.order[0], "RegionLossUnprotected"); !says(got, "") {
				t.Fatalf("no condition: %v", got)
			}
			w.rounds(t, 60)
			if f := w.s.fields(regionB); f.Primary != regionA {
				t.Fatalf("a move began towards the lost region: %+v", f)
			}
		})
	}
}

// A group that is Blocked beside a record of an earlier state: the lease is
// written for a gap, and it keeps that record. The message names it, and a
// person reads it there.
func TestHandOver_ABlockedGroupKeepsItsRecord(t *testing.T) {
	w := newHandOverWorld(t, false, false, false)
	w.s.declares = true
	w.s.stream = &transition.StandbyStream{Peer: "db-b", Streams: transition.True}
	w.order[0].GitRegion, w.order[1].GitRegion = regionA, regionA
	mark := transition.HandOverMark("acme--dr-wp", handOverClock.Add(-2*time.Hour))
	l := held(regionA, handOverClock.Add(-time.Hour), oldMove(transition.OutcomeFailed, false, transition.PhaseTrafficOff))
	l.HandedOver = mark.RenewedAt
	w.store.files[mainLease], w.store.files[branchLease] = leaseBody(t, mark), leaseBody(t, l)
	w.store.files[regionfile.AppPath(regionA, "wp")] = regionFile(t, regionA, regionA, regionB)
	w.store.files[regionfile.AppPath(regionB, "wp")] = regionFile(t, regionB, "hz-x", regionB)
	w.rounds(t, 5)
	got, err := transition.ParseLease(w.store.files[branchLease])
	if err != nil || len(got.Gaps) == 0 {
		t.Fatalf("setup: the lease was not written for the gap: %+v %v", got, err)
	}
	if got.Transition == nil || got.Transition.ID != l.Transition.ID {
		t.Fatalf("the record is gone from the lease: %+v", got.Transition)
	}
	if msg, _ := conditionIn(t, w.order[0], "Ready")["message"].(string); !strings.Contains(msg, l.Transition.ID) {
		t.Fatalf("the message does not name the record: %s", msg)
	}
}

// THE LIMIT OF GOING BACK, not a wish: the first gap of a database is written to
// its lease, and that hands the lease over. So a database that never moved
// carries the mark too, and an earlier version does not promote it when a region
// is lost until a person deletes the mark (docs/RUNBOOKS.md section 6.2).
func TestHandOver_AnIdleDatabaseIsMarkedToo(t *testing.T) {
	for name, tc := range map[string]struct{ declares, deleted, promoted bool }{
		"the chart does not declare the rule":        {false, false, true},
		"the chart declares it":                      {true, false, false},
		"the chart declares it, the mark is deleted": {true, true, true},
	} {
		t.Run(name, func(t *testing.T) {
			w := newHandOverWorld(t, false, true, false) // regionB runs the earlier version
			for _, r := range []string{regionA, regionB} {
				w.store.files[regionfile.AppPath(r, "wp")] = regionFile(t, r, regionA, regionA)
			}
			w.s.declares = tc.declares
			w.s.stream = &transition.StandbyStream{Peer: "db-b", Streams: transition.True}
			w.order[0].GitRegion = regionA
			w.rounds(t, 12)
			if l, _ := transition.ParseLease(w.store.files[mainLease]); l.IsHandOverMark() != tc.declares {
				t.Fatalf("marked %t; %s", l.IsHandOverMark(), strings.Join(w.store.commits, "\n"))
			}
			if tc.deleted {
				delete(w.store.files, mainLease)
			}
			b := w.order[1]
			b.PromotedFrom = func() string { return regionA }
			w.s.down[regionA] = true
			for i := 0; i < 90; i++ {
				_ = b.Reconcile(context.Background()) // the lost region's errors
				w.s.step(t)
				w.clock = w.clock.Add(10 * time.Second)
			}
			if got := w.s.dbs[regionB].primary; got != tc.promoted {
				t.Fatalf("promoted by the earlier version: %t; %v", got, conditionIn(t, b, "Ready"))
			}
		})
	}
}
