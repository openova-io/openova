package controller

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/openova-io/openova/core/controllers/continuum/internal/observe"
	"github.com/openova-io/openova/core/controllers/continuum/internal/transition"
)

// cutPeers is the link between the regions: with it cut, both of them live.
type cutPeers struct {
	simPeers
	cut *bool
}

func (p cutPeers) Fetch(ctx context.Context, region string, ts []observe.Target) (map[string]transition.MemberStatus, *transition.RebootStatus, error) {
	if *p.cut {
		return nil, nil, errors.New("the link between the regions is cut")
	}
	return p.simPeers.Fetch(ctx, region, ts)
}

// witness is the register of the rights in memory.
type witness struct {
	mu   sync.Mutex
	now  func() time.Time
	held map[string]Right
	err  error
}

func newWitness(now func() time.Time) *witness { return &witness{now: now, held: map[string]Right{}} }

func (w *witness) Read(_ context.Context, key string) (Right, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.held[key], w.err
}

func (w *witness) Swap(_ context.Context, key, regions string, from Right) (Right, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.err != nil {
		return Right{}, w.err
	}
	if w.held[key].Generation != from.Generation {
		return Right{}, ErrConflict
	}
	w.held[key] = Right{Regions: regions, Generation: from.Generation + 1, Since: w.now()}
	return w.held[key], nil
}

// A write waits for the other region wherever the writer lease is, and the wait
// ends only by the region that holds it. While that is the other region, writes
// wait on: it could promote its own copy. GitRegion is the region of the start in
// every case, and right in none of them by itself.
func TestWriterHold_WritesGoOnAfterTheLossOfTheOtherRegion(t *testing.T) {
	for _, tc := range []struct {
		name, db, start, holder string
		// cut: only the link is cut, both regions live and the holder keeps the
		// lease at the witness. Otherwise the region without the database is lost.
		cut bool
	}{
		{"the Git writer was moved beside the database", regionB, regionA, regionB, false},
		{"the Git writer was moved away from the database", regionA, regionA, regionB, false},
		{"the Git writer never moved", regionA, regionA, regionA, false},
		{"the link is cut and the database's region holds the lease", regionA, regionB, regionA, true},
		{"the link is cut and the other region holds the lease", regionA, regionA, regionB, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := pairOf(t, tc.db, tc.db)
			clock, cut := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC), false
			var cs []*Controller
			rights, holder := newWitness(func() time.Time { return clock }), tc.holder
			for _, r := range []string{regionA, regionB} {
				hold := func() WriterHold {
					if r == holder {
						return WriterHold{Region: r, Term: 1}
					}
					return WriterHold{Region: holder}
				}
				cs = append(cs, &Controller{Dyn: newDyn(), Store: s.store, Local: simLocal{s, r}, Peers: cutPeers{simPeers{s}, &cut}, Region: r, GitRegion: tc.start,
					GitWriter: hold, Rights: rights, Now: func() time.Time { return clock }})
			}
			ever := false
			run := func(d time.Duration) {
				for end := clock.Add(d); clock.Before(end); clock = clock.Add(10 * time.Second) {
					for _, c := range cs {
						if !s.down[c.Region] {
							_ = c.Reconcile(context.Background())
						}
					}
					s.step(t)
					ever = ever || s.fields(tc.db).PeerStandby
				}
			}
			s.stream = &transition.StandbyStream{Peer: "db", Streams: transition.True}
			run(5 * time.Minute)
			if !ever {
				t.Fatal("writes were never made to wait for the other region")
			}
			if cut = tc.cut; !cut {
				s.down[map[string]string{regionA: regionB, regionB: regionA}[tc.db]] = true
			}
			s.stream = &transition.StandbyStream{Peer: "db", Streams: transition.False}
			run(DefaultRegionLoss + time.Minute)
			if holder != tc.db {
				if !s.fields(tc.db).PeerStandby {
					t.Fatal("the writer goes on alone while the other region holds the lease")
				}
				holder = tc.db // it took the lease that the lost region let go
				run(time.Minute)
			}
			if s.fields(tc.db).PeerStandby {
				t.Error("writes still wait for a region that nobody reaches")
			}
			if len(rights.held) != 1 {
				t.Fatalf("one database, %d rights", len(rights.held))
			}
			for key, r := range rights.held {
				if r.Regions != tc.db {
					t.Errorf("%s goes on alone and the right is with %q", key, r.Regions)
				}
			}
			if !s.dbs[tc.db].primary {
				t.Error("the database is no longer the writer")
			}
		})
	}
}

// While no region can be named as the holder, what a write waits for stays: it
// is not taken back, and the resource says why nothing is asked.
func TestWriterHold_AnUnknownHolderChangesNothing(t *testing.T) {
	s := pairOf(t, regionA, regionA)
	clock := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	hold := WriterHold{Region: regionA, Term: 1}
	c := &Controller{Dyn: newDyn(), Store: s.store, Local: simLocal{s, regionA}, Peers: simPeers{s}, Region: regionA, GitRegion: regionA,
		GitWriter: func() WriterHold { return hold }, Rights: newWitness(func() time.Time { return clock }), Now: func() time.Time { return clock }}
	run := func(d time.Duration) {
		for end := clock.Add(d); clock.Before(end); clock = clock.Add(10 * time.Second) {
			_ = c.Reconcile(context.Background())
			s.step(t)
		}
	}
	s.stream = &transition.StandbyStream{Peer: "db-b", Streams: transition.True}
	hold = WriterHold{}
	run(5 * time.Minute)
	if got := conditionIn(t, c, "RegionLossUnprotected"); s.fields(regionA).PeerStandby || !says(got, "holds the writer lease is not known now") {
		t.Fatalf("unknown from the start: waits=%t, %v", s.fields(regionA).PeerStandby, got)
	}
	hold = WriterHold{Region: regionA, Term: 1}
	run(5 * time.Minute)
	if !s.fields(regionA).PeerStandby {
		t.Fatal("writes never waited")
	}
	n := len(s.store.commits)
	hold = WriterHold{}
	s.stream = &transition.StandbyStream{Peer: "db-b", Streams: transition.False}
	run(DefaultRegionLoss + time.Minute)
	if !s.fields(regionA).PeerStandby || len(s.store.commits) != n {
		t.Fatalf("an unknown holder changed something: %v", s.store.commits[n:])
	}
	if got := conditionIn(t, c, "StandbyWaiting"); !says(got, "this wait is not ended now, because which region holds the writer lease is not known now") {
		t.Errorf("nobody is told why the wait goes on: %v", got)
	}
	hold = WriterHold{Region: regionA, Term: 2}
	run(time.Minute)
	if s.fields(regionA).PeerStandby {
		t.Error("the holder is known again and the wait goes on")
	}
}

// A decision is committed only in the hold it was made in. Each case lists who
// holds the lease when the decision begins, at the write of the group's lease
// and at the write of the region file.
func TestWriterHold_ADecisionOfAnotherHoldCommitsNothing(t *testing.T) {
	a, b1, b2, none := WriterHold{Region: regionA}, WriterHold{Region: regionB, Term: 1}, WriterHold{Region: regionB, Term: 2}, WriterHold{}
	for _, tc := range []struct {
		name string
		at   [3]WriterHold
		want int // commits
	}{
		{"held all the time", [3]WriterHold{b1, b1, b1}, 2},
		{"taken while the decision was in flight", [3]WriterHold{a, b1, b1}, 0},
		{"known only after the decision", [3]WriterHold{none, b1, b1}, 0},
		{"lost while the decision was in flight", [3]WriterHold{b1, a, a}, 0},
		{"run out while the decision was in flight", [3]WriterHold{b1, none, none}, 0},
		{"lost and taken back while the decision was in flight", [3]WriterHold{b1, b2, b2}, 0},
		{"lost between the two writes", [3]WriterHold{b1, b1, a}, 1},
		{"held by another one", [3]WriterHold{a, a, a}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := pairOf(t, regionB, regionA) // the placement names A: a move is due
			clock := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
			asked, at := 0, [3]WriterHold{b1, b1, b1}
			c := &Controller{Dyn: newDyn(), Store: s.store, Local: simLocal{s, regionB}, Peers: simPeers{s}, Region: regionB, GitRegion: regionA,
				GitWriter: func() WriterHold { h := at[min(asked, 2)]; asked++; return h }, Rights: newWitness(func() time.Time { return clock }), Now: func() time.Time { return clock }}
			tick := func(with [3]WriterHold) int {
				t.Helper()
				n := len(s.store.commits)
				asked, at = 0, with
				if err := c.Reconcile(context.Background()); err != nil {
					t.Fatal(err)
				}
				clock = clock.Add(10 * time.Second)
				return len(s.store.commits) - n
			}
			// The first commit of a group hands its lease over to its branch: the
			// same holds for it.
			if got := tick(tc.at); got != min(tc.want, 1) {
				t.Errorf("the hand-over: %d commits", got)
			}
			if tc.want == 0 {
				if got := tick([3]WriterHold{b1, b1, b1}); got != 1 {
					t.Fatalf("the hand-over afterwards: %d commits", got)
				}
			}
			if got := tick(tc.at); got != tc.want {
				t.Errorf("%d commits, want %d: %v", got, tc.want, s.store.commits)
			}
			if tc.want < 2 {
				if got := tick([3]WriterHold{b1, b1, b1}); got == 0 {
					t.Error("the next tick, in one hold, does not go on")
				}
			}
		})
	}
}

// Both regions decide in the same moment, each on its own Git server, so that
// no compare-and-swap sets them apart. Only the holder of the lease commits.
func TestWriterHold_TwoControllersDecideAtOnce(t *testing.T) {
	s, other := pairOf(t, regionB, regionA), pairOf(t, regionB, regionA).store
	clock := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	ca := &Controller{Dyn: newDyn(), Store: other, Local: simLocal{s, regionA}, Peers: simPeers{s}, Region: regionA, GitRegion: regionA,
		GitWriter: func() WriterHold { return WriterHold{Region: regionB} }, Now: func() time.Time { return clock }}
	cb := &Controller{Dyn: newDyn(), Store: s.store, Local: simLocal{s, regionB}, Peers: simPeers{s}, Region: regionB, GitRegion: regionA,
		GitWriter: func() WriterHold { return WriterHold{Region: regionB, Term: 1} }, Rights: newWitness(func() time.Time { return clock }), Now: func() time.Time { return clock }}
	for range 3 {
		var wg sync.WaitGroup
		for _, c := range []*Controller{ca, cb} {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if err := c.Reconcile(context.Background()); err != nil {
					t.Error(err)
				}
			}()
		}
		wg.Wait()
		clock = clock.Add(10 * time.Second)
	}
	if len(other.commits) != 0 {
		t.Errorf("a region without the lease committed: %v", other.commits)
	}
	if len(s.store.commits) == 0 {
		t.Error("the holder committed nothing")
	}
}
