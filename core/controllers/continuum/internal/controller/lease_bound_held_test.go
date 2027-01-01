package controller

import (
	"bytes"
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/openova-io/openova/core/controllers/continuum/internal/transition"
	"github.com/openova-io/openova/core/controllers/pkg/regionfile"
)

// The bound on the commits of a lease (transition/budget.go) keeps the Git
// history small. These tests play where it could cost the lease itself.

var bothRegions = []string{regionA, regionB}

// stuckMove is a move from B to A that stands still, because nothing applies
// the region files, with its lease on the lease branch and held by A.
func stuckMove(t *testing.T, clock *time.Time) (s *sim, ca, cb *Controller) {
	t.Helper()
	s = pairOf(t, regionB, regionA)
	ca, cb = budgetPair(s, clock, bothRegions, bothRegions)
	for i := 0; i < 12; i++ {
		tick(clock, cb, ca) // B hands the lease over to the branch, and A takes it there
	}
	if l := leaseOf(t, s); l.Holder != regionA || !l.Transition.InFlight() {
		t.Fatalf("no move under way in the hands of %s: %+v", regionA, l)
	}
	return s, ca, cb
}

// rewriteLease puts a lease on the lease branch that change has changed. It is
// no commit of a Continuum.
func rewriteLease(t *testing.T, s *sim, change func(*transition.LeaseFile)) {
	t.Helper()
	l := leaseOf(t, s)
	change(&l)
	b, err := l.Marshal()
	if err != nil {
		t.Fatal(err)
	}
	s.store.files[branchLease] = b
}

// A move that stands still for an hour and a half, over the end of a day, keeps
// its lease at every look, whatever the day has counted before: also at the
// exact limit of the quick renewals and of the commits, and beyond both. The
// controller of the holder restarts twice on the way and is away for two looks
// each time.
func TestLeaseBound_AStuckMoveNeverLosesItsLease(t *testing.T) {
	for _, day := range []struct{ count, renewals int }{{0, 0}, {199, 39}, {200, 40}, {201, 41}, {5000, 2000}} {
		t.Run(fmt.Sprintf("%d commits and %d renewals before", day.count, day.renewals), func(t *testing.T) {
			t.Parallel()
			clock := time.Date(2026, 12, 1, 23, 5, 0, 0, time.UTC)
			s, ca, cb := stuckMove(t, &clock)
			rewriteLease(t, s, func(l *transition.LeaseFile) {
				l.Commits.Count, l.Commits.Renewals = day.count, day.renewals
			})
			move, today := leaseOf(t, s).Transition.ID, clock.Format(time.DateOnly)
			inGit, before := len(s.store.commits), day.count
			short, long := 0, 0
			for i := 0; i < 540; i++ {
				l := leaseOf(t, s)
				if l.Holder != regionA || l.Transition == nil || l.Transition.ID != move {
					t.Fatalf("%s: the move %s in the hands of %s became %+v", clock, move, regionA, l)
				}
				if l.Expired(clock) {
					t.Fatalf("%s: the lease lapsed: renewed %s for %d s", clock, l.RenewedAt, l.TTLSeconds)
				}
				if l.TTLSeconds > 60 {
					long++
				} else {
					short++
				}
				switch i {
				case 30, 31, 200, 201: // the holder's controller is away; the other one looks
					tick(&clock, cb)
				case 32, 202: // another process, which has only what Git holds
					ca, _ = budgetPair(s, &clock, bothRegions, bothRegions)
					fallthrough
				default:
					tick(&clock, ca, cb)
				}
				written := clock.Add(-10 * time.Second) // when this tick ran
				if d := written.Format(time.DateOnly); d != today {
					// The first look of a new day writes only if the lease is due.
					today, before = d, 0
					if l := leaseOf(t, s); l.Commits.Day == today {
						inGit = len(s.store.commits) - 1
					} else {
						inGit = len(s.store.commits)
					}
				}
				if got, want := leaseOf(t, s).CommitsOn(written).Count, before+len(s.store.commits)-inGit; got != want {
					t.Fatalf("%s: the file counts %d commits of the day, Git got %d", written, got, want)
				}
			}
			if short == 0 || long == 0 {
				t.Errorf("the lease was seen short %d times and long %d times, want both", short, long)
			}
		})
	}
}

// The holder is gone while its lease is a long one, and the obstacle goes. The
// other region waits for the end of that lease and no longer, goes on with the
// move and with the count of the day, and where the move stands still again it
// keeps the lease at every look, also when the first holder is back.
func TestLeaseBound_TheLeaseChangesHandsBeyondTheLimit(t *testing.T) {
	clock := time.Date(2026, 12, 1, 6, 0, 0, 0, time.UTC)
	s, _, cb := stuckMove(t, &clock)
	rewriteLease(t, s, func(l *transition.LeaseFile) {
		l.Commits.Count, l.Commits.Renewals = 200, 40
		l.RenewedAt, l.TTLSeconds = clock.Format(time.RFC3339), 660
	})
	before, gone := len(s.store.commits), clock
	s.step(t) // the old writer stops at last; the new one is never told to start
	for leaseOf(t, s).Holder == regionA {
		if clock.Sub(gone) > 12*time.Minute {
			t.Fatal("nobody took the lease of a holder that is gone")
		}
		free := leaseOf(t, s).Expired(clock)
		tick(&clock, cb)
		if !free && leaseOf(t, s).Holder != regionA {
			t.Fatalf("the lease was taken %s after its renewal, while it was held", clock.Sub(gone))
		}
	}
	back, _ := budgetPair(s, &clock, bothRegions, bothRegions)
	for i := 0; i < 360; i++ {
		l := leaseOf(t, s)
		if l.Holder != regionB || l.Expired(clock) {
			t.Fatalf("%s: the new holder lost its lease: %s, renewed %s for %d s", clock, l.Holder, l.RenewedAt, l.TTLSeconds)
		}
		if got, want := l.Commits.Count, 200+len(s.store.commits)-before; got != want {
			t.Fatalf("%s: the file counts %d, want %d", clock, got, want)
		}
		tick(&clock, back, cb)
	}
}

// rivalStore lets another region be first at the nth write of the lease on the
// lease branch, between the read and the write of the one that is looking.
type rivalStore struct {
	*fakeStore
	t      *testing.T
	nth    int
	rival  []byte // what the other region wrote
	region bool   // the write that lost fences a region-file commit
}

func (s *rivalStore) Write(ctx context.Context, r Repo, p string, d []byte, sha, msg string) error {
	if storeKey(r, p) == branchLease {
		if s.nth--; s.nth == 0 {
			l, err := transition.ParseLease(d)
			if err != nil {
				s.t.Fatal(err)
			}
			was := 0
			if old, _, _, _ := s.Read(ctx, r, p); old != nil {
				o, err := transition.ParseLease(old)
				if err != nil {
					s.t.Fatal(err)
				}
				was = o.Commits.Count
			} else if mark, err := transition.ParseLease(s.files[mainLease]); err == nil {
				was = mark.Commits.Count
			}
			s.region = l.Commits.Count-was > 1
			if l.Holder != "" {
				l.Holder = regionB
			}
			if s.rival, err = l.Marshal(); err != nil {
				s.t.Fatal(err)
			}
			if err := s.fakeStore.Write(ctx, r, p, s.rival, sha, "the other region"); err != nil {
				s.t.Fatal(err)
			}
		}
	}
	return s.fakeStore.Write(ctx, r, p, d, sha, msg)
}

// Each write of the lease of a whole move, one after the other, loses the race
// for its commit. The one that lost has written nothing: the lease is the other
// region's, the number it reports is the one it read, and the region-file commit
// that the write was to fence is not made. The move ends all the same.
func TestLeaseBound_ALostRaceIsNotCounted(t *testing.T) {
	lost, fencing := 0, 0
	for nth := 1; ; nth++ {
		s := pairOf(t, regionB, regionA)
		clock := time.Date(2026, 12, 1, 6, 0, 0, 0, time.UTC)
		ca, cb := budgetPair(s, &clock, bothRegions, bothRegions)
		st := &rivalStore{fakeStore: s.store, t: t, nth: nth}
		ca.Store = st
		_ = cb.Reconcile(context.Background()) // hands the lease over, and A takes it
		ends := func() bool {
			l := leaseOf(t, s)
			return l.Transition != nil && l.Transition.Outcome == transition.OutcomeConverged
		}
		for i := 0; i < 360 && !ends(); i++ {
			read := leaseOf(t, s).CommitsOn(clock)
			before, raced := len(s.store.commits), st.rival != nil
			if err := ca.Reconcile(context.Background()); err != nil {
				t.Fatal(err)
			}
			if !raced && st.rival != nil {
				lost++
				if st.region {
					fencing++
				}
				if made := s.store.commits[before:]; len(made) != 1 || !strings.HasSuffix(made[0], " the other region") {
					t.Errorf("write %d: the region that lost the race wrote to Git: %q", nth, made)
				}
				if !bytes.Equal(s.store.files[branchLease], st.rival) {
					t.Errorf("write %d: the lease of the other region was overwritten", nth)
				}
				if got := gauge(t, "continuum_lease_commits_today", "acme/wp"); got != float64(read.Count) {
					t.Errorf("write %d: %v commits reported after a lost race, want the %d it read", nth, got, read.Count)
				}
				if got := gauge(t, "continuum_lease_renewals_today", "acme/wp"); got != float64(read.Renewals) {
					t.Errorf("write %d: %v renewals reported after a lost race, want the %d it read", nth, got, read.Renewals)
				}
			}
			tick(&clock, cb)
			s.step(t)
		}
		if !ends() || !s.dbs[regionA].primary || s.dbs[regionB].primary {
			t.Errorf("write %d: the move did not end: %+v", nth, leaseOf(t, s).Transition)
		}
		if st.rival == nil {
			break // the move has fewer writes than that
		}
	}
	if lost < 3 || fencing == 0 || fencing == lost {
		t.Errorf("%d races lost, %d of them with a region-file commit: both kinds are wanted", lost, fencing)
	}
}

// A renewal, the write that the bound is about, loses the race: nothing but a
// renewal is due, and the count stays what it was.
func TestLeaseBound_ALostRenewalIsNotCounted(t *testing.T) {
	clock := time.Date(2026, 12, 1, 6, 0, 0, 0, time.UTC)
	s, ca, cb := stuckMove(t, &clock)
	rewriteLease(t, s, func(l *transition.LeaseFile) { l.Commits.Count, l.Commits.Renewals = 199, 39 })
	st := &rivalStore{fakeStore: s.store, t: t, nth: 1}
	ca.Store = st
	for i := 0; i < 6 && st.rival == nil; i++ {
		if err := ca.Reconcile(context.Background()); err != nil {
			t.Errorf("a lost race is no error: %v", err)
		}
		clock = clock.Add(10 * time.Second)
	}
	if st.rival == nil || st.region {
		t.Fatalf("no renewal within a minute (region-file commit: %v)", st.region)
	}
	if c, r := gauge(t, "continuum_lease_commits_today", "acme/wp"), gauge(t, "continuum_lease_renewals_today", "acme/wp"); c != 199 || r != 39 {
		t.Errorf("%v commits and %v renewals reported after the lost race, want 199 and 39", c, r)
	}
	if !bytes.Equal(s.store.files[branchLease], st.rival) {
		t.Error("the lease of the other region was overwritten")
	}
	// Both read the one commit that was made, and the lease stays the other's.
	for i := 0; i < 120; i++ {
		tick(&clock, ca, cb)
		if l := leaseOf(t, s); l.Holder != regionB || l.Expired(clock) {
			t.Fatalf("%s: the region that won the race lost its lease: %+v", clock, l)
		}
	}
}

// Both regions look at the same moment, 300 times, and now and then at a lease
// that has lapsed, so that both go for it. The file counts what Git holds.
func TestLeaseBound_BothRegionsAtTheSameMoment(t *testing.T) {
	clock := time.Date(2026, 12, 1, 6, 0, 0, 0, time.UTC)
	s := pairOf(t, regionB, regionA)
	ca, cb := budgetPair(s, &clock, bothRegions, bothRegions)
	for i := 0; i < 300; i++ {
		start := make(chan struct{})
		var wg sync.WaitGroup
		for _, c := range []*Controller{ca, cb} {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				if err := c.Reconcile(context.Background()); err != nil {
					t.Error(err)
				}
			}()
		}
		close(start)
		wg.Wait()
		if got, want := leaseOf(t, s).CommitsOn(clock).Count, len(s.store.commits); got != want {
			t.Fatalf("look %d: the file counts %d commits, Git holds %d: %q", i, got, want, s.store.commits)
		}
		clock = clock.Add(10 * time.Second)
		if i%10 == 9 {
			clock = clock.Add(12 * time.Minute)
		}
	}
	lease, files := 0, 0
	for _, c := range s.store.commits {
		if strings.HasPrefix(c, regionfile.LeaseBranch+":") {
			lease++
		} else {
			files++
		}
	}
	if lease < 30 || files == 0 {
		t.Errorf("%d commits of the lease and %d others: the two hardly met", lease, files)
	}
}
