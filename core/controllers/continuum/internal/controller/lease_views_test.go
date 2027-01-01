package controller

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/openova-io/openova/core/controllers/continuum/internal/observe"
	"github.com/openova-io/openova/core/controllers/continuum/internal/reboot"
	"github.com/openova-io/openova/core/controllers/continuum/internal/transition"
)

// The tests of this file give the Continuum of each region its OWN view of the
// installation. With one view for both, a lease that lapses is never seen to
// matter: the other region would do the same.

// fixedAgent is a reboot agent that always answers st.
type fixedAgent struct{ st *transition.RebootStatus }

func (a fixedAgent) Read(context.Context, time.Time) transition.RebootStatus { return *a.st }
func (a fixedAgent) Sync(context.Context, reboot.Mode, time.Time) error      { return nil }

// cutPeers cannot reach the regions in cut.
type cutPeers struct {
	s      *sim
	cut    map[string]bool
	reboot map[string]*transition.RebootStatus
}

func (p cutPeers) Fetch(ctx context.Context, r string, ts []observe.Target) (map[string]transition.MemberStatus, *transition.RebootStatus, error) {
	if p.cut[r] {
		return nil, nil, fmt.Errorf("no way to %s", r)
	}
	m, _, err := simPeers{p.s}.Fetch(ctx, r, ts)
	return m, p.reboot[r], err
}

// oneWay is a planned move from B to A that stands still while the old writer
// does not apply its file. breaks: A can no longer read B, B can read A, and
// the reboot agent of B cannot be read. The lease of the group is handed over
// already, so the Continuum that is first at it, the one of B, holds the lease.
func oneWay(t *testing.T, clock *time.Time) (s *sim, ca, cb *Controller, breaks func()) {
	s = pairOf(t, regionB, regionA)
	s.store.files[mainLease] = leaseBody(t, transition.HandOverMark("acme--dr-wp", *clock))
	ok := &transition.RebootStatus{Agent: true, Holdable: true, Held: true}
	ofB, cut := *ok, map[string]bool{}
	ca, cb = budgetPair(s, clock, []string{regionA, regionB}, []string{regionA, regionB})
	ca.Peers, ca.Reboot = cutPeers{s, cut, map[string]*transition.RebootStatus{regionB: &ofB}}, fixedAgent{ok}
	cb.Peers, cb.Reboot = cutPeers{s, nil, map[string]*transition.RebootStatus{regionA: ok}}, fixedAgent{&ofB}
	return s, ca, cb, func() {
		ofB = transition.RebootStatus{Agent: true, Unknown: true, Message: "refused"}
		cut[regionB] = true
	}
}

// A move has stood still for 45 minutes; then its regions see the world
// differently. The holder keeps the lease, so what it does is not undone and
// the database has a writer again once the bounded waits are over.
func TestLeaseViews_AMoveGoesOnAfterAStandstill(t *testing.T) {
	t.Parallel()
	clock := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	s, ca, cb, breaks := oneWay(t, &clock)
	const still = 270
	writer := time.Duration(-1)
	for i := 0; i < still+3*360; i++ {
		if i == still {
			breaks()
		}
		tick(&clock, cb, ca)
		if i >= still {
			s.step(t)
		}
		if writer < 0 && s.dbs[regionA].primary {
			writer = time.Duration(i-still) * 10 * time.Second
		}
	}
	n := len(s.store.commits)
	t.Logf("a new writer after %s, %d commits", writer, n)
	if writer < 0 || writer > 25*time.Minute {
		t.Errorf("a new writer after %s, want one within 25 minutes", writer)
	}
	if n > commitsADay/2 {
		t.Errorf("%d commits for one move", n)
	}
}

// The same views on a move that stands still: neither region undoes the other's
// step, so a quarter of a day stays under half the bound.
func TestLeaseViews_AStandstillSeenDifferently(t *testing.T) {
	t.Parallel()
	clock := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	s, ca, cb, breaks := oneWay(t, &clock)
	breaks()
	for i := 0; i < 6*360; i++ {
		tick(&clock, cb, ca)
	}
	n := len(s.store.commits)
	t.Logf("%d commits in six hours", n)
	if n > commitsADay/2 {
		t.Errorf("%d commits in six hours", n)
	}
}

// The Continuum that holds the lease of a move that has stood still is lost, and
// the obstacle goes. This is the price of the longer lease: the other region
// goes on when it is over, and not later.
func TestLeaseViews_TheHolderOfAStandstillIsLost(t *testing.T) {
	clock := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	s := pairOf(t, regionB, regionA)
	ca, cb := budgetPair(s, &clock, []string{regionA, regionB}, []string{regionA, regionB})
	for range 270 {
		tick(&clock, ca, cb)
	}
	lost := leaseOf(t, s).Holder
	other := map[string]*Controller{regionA: cb, regionB: ca}[lost]
	if other == nil {
		t.Fatalf("nobody holds the lease of the move: %q", lost)
	}
	i := 0
	for ; i < 360 && leaseOf(t, s).Holder == lost; i++ {
		s.step(t)
		tick(&clock, other)
	}
	waited := time.Duration(i) * 10 * time.Second
	t.Logf("the other region went on after %s", waited)
	if waited > 11*time.Minute+20*time.Second {
		t.Errorf("the other region waited %s, want no more than the lease of 11 minutes", waited)
	}
}

// The regions do not see each other, both reach Git, and Flux needs minutes to
// apply a file. B takes over from A, on a day with many renewals behind it: its
// promotion stands until B runs the writer.
func TestLeaseViews_APromotionStandsInAPartition(t *testing.T) {
	for _, renewals := range []int{0, 120} {
		for _, flux := range []int{1, 12, 30} { // ticks
			t.Run(fmt.Sprintf("%d renewals, Flux needs %d ticks", renewals, flux), func(t *testing.T) {
				s := pairOf(t, regionA, regionA)
				s.store.files[mainLease] = []byte(fmt.Sprintf("group: acme--dr-wp\nholder: \"\"\nttlSeconds: 60\ncommits:\n  day: \"2026-12-01\"\n  count: %d\n  renewals: %d\n", renewals, renewals))
				s.stream = &transition.StandbyStream{Peer: "db", Streams: transition.True}
				clock := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
				ca, cb := budgetPair(s, &clock, []string{regionA, regionB}, []string{regionA, regionB})
				rights := newWitness(func() time.Time { return clock })
				rights.held["acme/wp"] = Right{Regions: regionA + "+" + regionB, Generation: 1}
				for _, c := range []*Controller{ca, cb} {
					c.PromotedFrom, c.Rights = func() string { return regionA }, rights
					c.GitWriter = func() WriterHold { return WriterHold{Region: regionB, Term: 1} }
				}
				ca.Peers, cb.Peers = cutPeers{s, map[string]bool{regionB: true}, nil}, cutPeers{s, map[string]bool{regionA: true}, nil}
				writer := time.Duration(-1)
				for i := 0; i < 360 && writer < 0; i++ {
					tick(&clock, cb, ca)
					if i%flux == flux-1 {
						for r, db := range s.dbs {
							db.primary = s.fields(r).Primary == r
						}
					}
					if s.dbs[regionB].primary {
						writer = time.Duration(i) * 10 * time.Second
					}
				}
				t.Logf("B runs the writer after %s", writer)
				if writer < 0 {
					t.Errorf("B never ran the writer: files A=%q B=%q", s.fields(regionA).Primary, s.fields(regionB).Primary)
				}
			})
		}
	}
}

// flakyDay is a day, at most, in which the standby follows for on ticks and is away for
// off ticks, n times from 01:00; it ends with the last of them. It returns for how long the writer did not ask
// for its standby.
func flakyDay(t *testing.T, n, on, off int) (*sim, time.Duration) {
	s := pairOf(t, regionA, regionA)
	clock := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	ca, cb := budgetPair(s, &clock, []string{regionA, regionB}, []string{regionA, regionB})
	free := 0
	for i := 0; i < min(24*360, 360+n*(on+off)); i++ {
		s.stream = &transition.StandbyStream{Peer: "db", Streams: transition.True}
		if k := i - 360; k >= 0 && k/(on+off) < n && k%(on+off) < off {
			s.stream.Streams = transition.False
		}
		tick(&clock, ca, cb)
		s.step(t)
		if !s.fields(regionA).PeerStandby {
			free++
		}
	}
	return s, time.Duration(free) * 10 * time.Second
}

// A standby that drops out for six minutes a few times a day is an ordinary
// fault: each time it follows again the writer waits for it again at once.
func TestLeaseViews_AFlakyStandbyIsNoDisagreement(t *testing.T) {
	t.Parallel()
	for n, most := range map[int]time.Duration{1: 5 * time.Minute, 3: 10 * time.Minute, 6: 20 * time.Minute} {
		s, free := flakyDay(t, n, 144, 36)
		t.Logf("%d outages: the writer ran without its standby for %s, %d commits", n, free, len(s.store.commits))
		if free > most {
			t.Errorf("%d outages: the writer ran without its standby for %s, want at most %s", n, free, most)
		}
	}
}

// One that comes and goes all day is slowed down: the bound holds.
func TestLeaseViews_AStandbyThatComesAndGoesAllDay(t *testing.T) {
	t.Parallel()
	s, free := flakyDay(t, 1<<20, 24, 36)
	n := len(s.store.commits)
	t.Logf("%d commits, the writer ran without its standby for %s", n, free)
	if n > commitsADay {
		t.Errorf("%d commits in a day", n)
	}
}
