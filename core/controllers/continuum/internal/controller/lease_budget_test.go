package controller

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"sigs.k8s.io/controller-runtime/pkg/metrics"

	"github.com/openova-io/openova/core/controllers/continuum/internal/transition"
)

// commitsADay is the bound this file holds the controllers to.
const commitsADay = 200

// budgetPair is the Continuum of each region on one Git store in region A.
func budgetPair(s *sim, clock *time.Time, regionsOfA, regionsOfB []string) (a, b *Controller) {
	mk := func(r string, l []string) *Controller {
		return &Controller{Dyn: newDyn(), Store: s.store, Local: simLocal{s, r}, Peers: simPeers{s}, Region: r, GitRegion: regionA, Regions: l, Now: func() time.Time { return *clock }}
	}
	return mk(regionA, regionsOfA), mk(regionB, regionsOfB)
}

func tick(clock *time.Time, cs ...*Controller) {
	for _, c := range cs {
		_ = c.Reconcile(context.Background())
	}
	*clock = clock.Add(10 * time.Second)
}

// Two Continuums that were given different regions judge the same standby
// differently: one makes the writer wait for it, the other takes that back.
// The commits of a day stay under the bound, and the condition says it.
func TestLeaseBudget_TwoContinuumsThatDisagree(t *testing.T) {
	t.Parallel()
	s := pairOf(t, regionA, regionA)
	clock := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	ca, cb := budgetPair(s, &clock, []string{regionA, regionB}, []string{regionB})
	s.stream = &transition.StandbyStream{Peer: "db", Streams: transition.True}
	reported := 0
	const ticks = 24 * 360
	for i := 0; i < ticks; i++ {
		tick(&clock, ca, cb)
		s.step(t)
		if i%60 == 59 && says(conditionIn(t, ca, "RegionLossUnprotected"), "each time something took that back") {
			reported++
		}
	}
	if n := len(s.store.commits); n > commitsADay {
		t.Errorf("%d commits in a day", n)
	}
	if reported < ticks/60/2 {
		t.Errorf("the disagreement was said at %d of %d looks", reported, ticks/60)
	}
}

// A move that cannot go on, for a day, with the writer outside the region that
// holds Git: the texts of its record run, nothing else changes. The day stays
// under the bound, and once the obstacle is gone the move ends as fast as ever.
func TestLeaseBudget_AMoveThatStandsStillForADay(t *testing.T) {
	s := pairOf(t, regionB, regionA) // the writer is in B, the move goes to A
	clock := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	ca, cb := budgetPair(s, &clock, []string{regionA, regionB}, []string{regionA, regionB})
	for i := 0; i < 24*360; i++ {
		tick(&clock, ca, cb) // no s.step: the old writer never applies its file
	}
	n := len(s.store.commits)
	if n > commitsADay {
		t.Errorf("%d commits in a day", n)
	}
	l := leaseOf(t, s)
	if l.Transition == nil || l.Transition.Outcome != transition.OutcomeFailed {
		t.Fatalf("the move did not stand still: %+v", l.Transition)
	}
	if l.Commits == nil || l.Commits.Count != n {
		t.Errorf("the file counts %+v, Git holds %d", l.Commits, n)
	}
	if got := gauge(t, "continuum_lease_commits_today", "acme/wp"); got != float64(n) {
		t.Errorf("the metric says %v, Git holds %d", got, n)
	}
	if got := gauge(t, "continuum_lease_commits_bound", ""); got != commitsADay {
		t.Errorf("the bound is said to be %v", got)
	}
	ends := func() bool { l := leaseOf(t, s); return l.Transition.Outcome == transition.OutcomeConverged }
	i := 0
	for ; i < 60 && !ends(); i++ {
		s.step(t)
		tick(&clock, ca, cb)
	}
	if !ends() || !s.dbs[regionA].primary {
		t.Errorf("the move did not end within ten minutes of the obstacle going: %+v", leaseOf(t, s).Transition)
	}
	t.Logf("%d commits in the day; the move ended %d ticks after the obstacle went", n, i)
}

// A text that runs on is no reason to write: a move that waits is written when
// a third of its lease is gone, also where every look finds another text.
func TestLeaseBudget_ATextAloneIsNoCommit(t *testing.T) {
	s := pairOf(t, regionB, regionA)
	clock := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	ca, cb := budgetPair(s, &clock, []string{regionA, regionB}, []string{regionA, regionB})
	for i := 0; i < 12; i++ {
		tick(&clock, ca, cb)
	}
	before := len(s.store.commits)
	for i := 0; i < 90; i++ {
		l := leaseOf(t, s)
		l.Transition.Message = "an older text"
		data, err := l.Marshal()
		if err != nil {
			t.Fatal(err)
		}
		s.store.files[branchLease] = data
		tick(&clock, ca, cb)
	}
	if n := len(s.store.commits) - before; n < 20 || n > 35 {
		t.Errorf("%d commits in 15 minutes of waiting, want one each 30 s", n)
	}
}

// A writer outside the region that holds Git, under a load its standby never
// catches up with: only positions change.
func TestLeaseBudget_ADayUnderLoad(t *testing.T) {
	t.Parallel()
	s := pairOf(t, regionB, regionB)
	clock := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	ca, cb := budgetPair(s, &clock, []string{regionA, regionB}, []string{regionA, regionB})
	for i := 0; i < 24*360; i++ {
		s.stream = &transition.StandbyStream{Peer: "db", Streams: transition.True, LagBytes: 1<<30 + int64(i)}
		tick(&clock, ca, cb)
		s.step(t)
	}
	if n := len(s.store.commits); n > 8 {
		t.Errorf("%d commits in a day for positions alone", n)
	}
	if g := leaseOf(t, s).Gaps["acme/wp"]; g.SeenAt == "" {
		t.Errorf("the gap holds no position: %+v", g)
	}
}

// refusingStore answers the first n writes of a region file with err.
type refusingStore struct {
	*fakeStore
	n   int
	err error
}

func (s *refusingStore) Write(ctx context.Context, r Repo, p string, d []byte, sha, msg string) error {
	if s.n > 0 && strings.HasPrefix(p, "regions/") {
		s.n--
		return s.err
	}
	return s.fakeStore.Write(ctx, r, p, d, sha, msg)
}

// Git takes the lease and refuses the region file, or the file moved meanwhile:
// the writer was never made to wait for its standby, so nothing is counted and
// every tick tries again. Without a refusal the writer waits after six ticks
// (StandbyHold); each refused commit costs the one tick it was made in, as it
// does without a bound on the settings.
func TestLeaseBudget_ARefusedRegionFileIsNoSetting(t *testing.T) {
	const undisturbed = 6
	for name, err := range map[string]error{"refused": errors.New("refused"), "lost its swap": ErrConflict} {
		for _, n := range []int{0, 2, 3, 6} {
			t.Run(fmt.Sprintf("%s %d times", name, n), func(t *testing.T) {
				s := pairOf(t, regionA, regionA)
				s.stream = &transition.StandbyStream{Peer: "db", Streams: transition.True}
				clock := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
				ca, cb := budgetPair(s, &clock, []string{regionA, regionB}, []string{regionA, regionB})
				st := &refusingStore{fakeStore: s.store, n: n, err: err}
				ca.Store, cb.Store = st, st
				protected := -1
				for i := 0; i < 3*360 && (protected < 0 || i < protected+30); i++ {
					tick(&clock, ca, cb)
					s.step(t)
					if protected < 0 && s.fields(regionA).PeerStandby {
						protected = i
					}
				}
				if protected != undisturbed+n {
					t.Errorf("the writer waits for its standby after %d ticks, want %d (-1 = not within three hours)", protected, undisturbed+n)
				}
				l := leaseOf(t, s)
				if got := l.SettingsIn(map[string]map[string]transition.FileView{"acme/wp": {regionA: {Exists: true, Fields: s.fields(regionA)}}}); len(got["acme/wp@"+regionA]) != 1 {
					t.Errorf("one request reached Git, counted are %v", got)
				}
			})
		}
	}
}

// leaseOf is the lease of the group: on the lease branch once it is handed over.
func leaseOf(t *testing.T, s *sim) transition.LeaseFile {
	t.Helper()
	for _, p := range []string{branchLease, mainLease} {
		if d, ok := s.store.files[p]; ok {
			l, err := transition.ParseLease(d)
			if err != nil {
				t.Fatal(err)
			}
			return l
		}
	}
	return transition.LeaseFile{}
}

// gauge is the value the metrics endpoint gives for an application ("" = the
// gauge without labels); two series for one application are an error.
func gauge(t *testing.T, name, app string) float64 {
	t.Helper()
	fams, err := metrics.Registry.Gather()
	if err != nil {
		t.Fatal(err)
	}
	val, found := 0.0, 0
	for _, f := range fams {
		if f.GetName() != name {
			continue
		}
		for _, m := range f.GetMetric() {
			of := ""
			for _, l := range m.GetLabel() {
				if l.GetName() == "application" {
					of = l.GetValue()
				}
			}
			if of == app {
				val, found = m.GetGauge().GetValue(), found+1
			}
		}
	}
	if found != 1 {
		t.Fatalf("%s: %d series for %q", name, found, app)
	}
	return val
}
