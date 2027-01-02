package controller

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/openova-io/openova/core/controllers/continuum/internal/transition"
	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"github.com/openova-io/openova/core/controllers/pkg/gitwrite/fake"
	"github.com/openova-io/openova/core/controllers/pkg/regionfile"
)

var (
	handOverClock = time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	mainLease     = regionfile.LeasePath("acme--dr-wp")
	branchLease   = regionfile.LeaseBranch + ":" + mainLease
)

// oldStore makes a Controller act as the version before the lease branch: the
// lease is the file on main, whatever it holds, and the lease branch is never
// touched. To the Controller, main always shows a mark, and the file of main
// is the lease written under it. That version also took the From of a finished
// record for the place of the writer; a finished record of an earlier move is
// shown as one in flight, for which Plan still does that.
type oldStore struct{ *fakeStore }

const oldMark = "2026-01-01T00:00:00Z"

func (o oldStore) Read(ctx context.Context, r Repo, p string) ([]byte, string, bool, error) {
	if p != mainLease {
		return o.fakeStore.Read(ctx, r, p)
	}
	if r.Branch != regionfile.LeaseBranch {
		b, err := transition.LeaseFile{Holder: transition.HandOverHolder, RenewedAt: oldMark, TTLSeconds: 1}.Marshal()
		return b, "mark", true, err
	}
	data, sha, _, _ := o.fakeStore.Read(ctx, Repo{}, p)
	l, err := transition.ParseLease(data)
	if err != nil {
		return nil, "", false, err
	}
	l.HandedOver = oldMark
	if l.Transition != nil && l.Transition.To == regionA && !l.IsHandOverMark() {
		l.Transition.Outcome = ""
	}
	b, err := l.Marshal()
	return b, sha, true, err
}

func (o oldStore) Write(ctx context.Context, r Repo, p string, d []byte, sha, msg string) error {
	if p == mainLease {
		r = Repo{}
		d = []byte(strings.Replace(string(d), "handedOver: \""+oldMark+"\"\n", "", 1))
	}
	return o.fakeStore.Write(ctx, r, p, d, sha, msg)
}

func leaseBody(t *testing.T, l transition.LeaseFile) []byte {
	t.Helper()
	l.Group = "acme--dr-wp"
	b, err := l.Marshal()
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func moveRecord(from, to, outcome string) *transition.Record {
	return &transition.Record{ID: from + "-to-" + to, From: from, To: to, StartedAt: oldMark, Outcome: outcome}
}

func held(by string, at time.Time, rec *transition.Record) transition.LeaseFile {
	return transition.LeaseFile{Holder: by, RenewedAt: at.Format(time.RFC3339), TTLSeconds: 60, Transition: rec}
}

// The group moved before: main holds the released record of the move back to A.
var movedBefore = transition.LeaseFile{TTLSeconds: 60, Transition: moveRecord(regionB, regionA, transition.OutcomeConverged)}

// handOverWorld is wp with its primary in A and B declared, and both regions'
// Continuum. aOld, bOld: that region still runs the version before.
type handOverWorld struct {
	store *fakeStore
	s     *sim
	order []*Controller
	clock time.Time
}

func newHandOverWorld(t *testing.T, aOld, bOld, bFirst bool) *handOverWorld {
	store := newFakeStore()
	store.files[regionfile.AppPath(regionA, "wp")] = regionFile(t, regionA, regionA, regionB)
	store.files[regionfile.AppPath(regionB, "wp")] = regionFile(t, regionB, regionA, regionB)
	w := &handOverWorld{store: store, clock: handOverClock,
		s: &sim{store: store, dbs: map[string]*liveDB{regionA: {primary: true}, regionB: {}}, down: map[string]bool{}}}
	for r, old := range map[string]bool{regionA: aOld, regionB: bOld} {
		c := &Controller{Dyn: newDyn(), Store: store, Local: simLocal{w.s, r}, Peers: simPeers{w.s}, Region: r, Now: func() time.Time { return w.clock }}
		if old {
			c.Store = oldStore{store}
		}
		if (r == regionB) == bFirst {
			w.order = append([]*Controller{c}, w.order...)
		} else {
			w.order = append(w.order, c)
		}
	}
	return w
}

// rounds ticks both regions n times. A promotion without the demotion token
// is the end of the test: both regions are reachable in every one of them. So
// are two files that each name their own region.
func (w *handOverWorld) rounds(t *testing.T, n int) {
	t.Helper()
	for i := 0; i < n; i++ {
		for _, c := range w.order {
			if err := c.Reconcile(context.Background()); err != nil {
				t.Fatal(err)
			}
			if f := w.s.fields(regionB); f.Primary == regionB && f.PromotionToken == "" {
				t.Fatalf("round %d: %s named B primary without a demotion token while A's database runs as primary=%v\n%s", i, c.Region, w.s.dbs[regionA].primary, strings.Join(w.store.commits, "\n"))
			}
			if w.s.fields(regionA).Primary == regionA && w.s.fields(regionB).Primary == regionB {
				t.Fatalf("round %d: both files name their own region as the primary\n%s", i, strings.Join(w.store.commits, "\n"))
			}
		}
		w.s.step(t)
		w.clock = w.clock.Add(10 * time.Second)
	}
}

func (w *handOverWorld) commitsOn(key string) (n int) {
	for _, c := range w.store.commits {
		if strings.HasPrefix(c, key+" ") {
			n++
		}
	}
	return n
}

// The regions of a Sovereign are not upgraded at one moment, and the lease
// branch is made from main at a moment of its own. In every mix of versions,
// whichever region ticks first, the move is made once, with the token.
func TestHandOver_AMoveDuringTheUpgradeKeepsItsToken(t *testing.T) {
	inFlight := func(t *testing.T, w *handOverWorld) { // A began the move and committed its first step
		w.store.files[mainLease] = leaseBody(t, held(regionA, w.clock, moveRecord(regionA, regionB, transition.OutcomeTransitioning)))
		w.store.files[regionfile.AppPath(regionA, "wp")] = regionFile(t, regionA, regionB, regionB)
	}
	for _, tc := range []struct {
		name       string
		aOld, bOld bool
		marks      int // hand-over commits on main; -1 = who acts first decides
		prep       func(*testing.T, *handOverWorld)
	}{
		{"both before", true, true, 0, nil},
		{"both after", false, false, 1, nil},
		{"A after, B before", false, true, -1, nil},
		{"A before, B after", true, false, -1, nil},
		{"first move, A after, B before", false, true, -1, func(_ *testing.T, w *handOverWorld) { delete(w.store.files, mainLease) }},
		{"first move, A before, B after", true, false, -1, func(_ *testing.T, w *handOverWorld) { delete(w.store.files, mainLease) }},
		// A move of the version before is finished where it began.
		{"both before, in flight", true, true, 0, inFlight},
		{"both after, in flight, an older copy on the branch", false, false, 0, func(t *testing.T, w *handOverWorld) {
			w.store.files[branchLease] = w.store.files[mainLease]
			inFlight(t, w)
		}},
		{"both after, marked, no lease branch", false, false, 0, func(t *testing.T, w *handOverWorld) {
			w.store.files[mainLease] = leaseBody(t, transition.HandOverMark("", w.clock))
		}},
		{"A after, B before, marked", false, true, 0, func(t *testing.T, w *handOverWorld) {
			w.store.files[mainLease] = leaseBody(t, transition.HandOverMark("", w.clock))
			w.store.files[branchLease] = leaseBody(t, movedBefore)
		}},
	} {
		for _, bFirst := range []bool{false, true} {
			t.Run(tc.name+map[bool]string{false: "/A first", true: "/B first"}[bFirst], func(t *testing.T) {
				w := newHandOverWorld(t, tc.aOld, tc.bOld, bFirst)
				w.store.files[mainLease] = leaseBody(t, movedBefore)
				if tc.prep != nil {
					tc.prep(t, w)
				}
				w.rounds(t, 40)
				if !w.s.dbs[regionB].primary || w.s.dbs[regionB].lastProm != "tok-"+regionA {
					t.Fatalf("the move did not finish with the token: A=%+v B=%+v", w.s.dbs[regionA], w.s.dbs[regionB])
				}
				marks := 0
				for _, c := range w.store.commits {
					if strings.HasPrefix(c, mainLease+" ") && strings.Contains(c, "handed over") {
						marks++
					}
				}
				if marks > 1 || (tc.marks >= 0 && marks != tc.marks) {
					t.Fatalf("%d hand-over commits on main, want %d:\n%s", marks, tc.marks, strings.Join(w.store.commits, "\n"))
				}
				if marks == 1 && w.commitsOn(mainLease) != 1 {
					t.Fatalf("main was written after the hand-over:\n%s", strings.Join(w.store.commits, "\n"))
				}
			})
		}
	}
}

// The lease branch is missing, was made again or is behind the mark, in the
// middle of a move or while the target does not answer: nothing is committed,
// and the condition and one log line say why.
func TestHandOver_WithoutALeaseOnTheBranchAnUnexplainedStateStandsStill(t *testing.T) {
	mark := transition.HandOverMark("acme--dr-wp", handOverClock)
	behind := held(regionA, handOverClock, moveRecord(regionA, regionB, transition.OutcomeTransitioning))
	behind.HandedOver = oldMark
	branchOf := func(l transition.LeaseFile) func(*testing.T, *handOverWorld) {
		return func(t *testing.T, w *handOverWorld) { w.store.files[branchLease] = leaseBody(t, l) }
	}
	for name, prep := range map[string]func(*testing.T, *handOverWorld){
		"branch missing":                    func(*testing.T, *handOverWorld) {},
		"branch made again from main":       branchOf(mark),
		"copy of main from before the mark": branchOf(movedBefore),
		"lease of an earlier hand-over":     branchOf(behind),
		"files agree, the target does not answer": func(t *testing.T, w *handOverWorld) {
			w.store.files[regionfile.AppPath(regionA, "wp")] = regionFile(t, regionA, regionA, regionB)
			w.s.down[regionB] = true
		},
		"mark without a time": func(t *testing.T, w *handOverWorld) {
			w.store.files[mainLease] = leaseBody(t, transition.LeaseFile{Holder: transition.HandOverHolder})
		},
	} {
		t.Run(name, func(t *testing.T) {
			w := newHandOverWorld(t, false, false, false)
			w.store.files[mainLease] = leaseBody(t, mark)
			w.store.files[regionfile.AppPath(regionA, "wp")] = regionFile(t, regionA, regionB, regionB)
			prep(t, w)
			for _, c := range w.order {
				if w.s.down[c.Region] {
					w.order = w.order[:1] // A first: the region that is down does not tick
				}
			}
			var logged bytes.Buffer
			w.order[0].Log = slog.New(slog.NewTextHandler(&logged, nil))
			w.rounds(t, 20)
			if n := strings.Count(logged.String(), "stands still"); name != "mark without a time" && n != 1 {
				t.Fatalf("logged %d times why the group stands still, want once", n)
			}
			if len(w.store.commits) != 0 {
				t.Fatalf("committed without a lease that explains the state:\n%s", strings.Join(w.store.commits, "\n"))
			}
			c := conditionOf(t, w.order[0], "Ready")
			if c == nil || c["status"] != "False" || c["reason"] != "TransitionBlocked" || (name != "mark without a time" && !strings.Contains(c["message"].(string), regionfile.LeaseBranch)) {
				t.Fatalf("want Ready=False TransitionBlocked naming the lease branch, got %v", c)
			}
		})
	}
}

// raceStore lets the other region tick between this region's read of the lease
// on main and its write of the mark.
type raceStore struct {
	*fakeStore
	other func()
	lost  int
}

func (s *raceStore) Write(ctx context.Context, r Repo, p string, d []byte, sha, msg string) error {
	if p == mainLease && r.Branch != regionfile.LeaseBranch && s.other != nil {
		other := s.other
		s.other = nil
		other()
	}
	err := s.fakeStore.Write(ctx, r, p, d, sha, msg)
	if err == ErrConflict {
		s.lost++
	}
	return err
}

func TestHandOver_TwoRegionsRaceForTheMark(t *testing.T) {
	for name, bOld := range map[string]bool{"both after": false, "the other before": true} {
		t.Run(name, func(t *testing.T) {
			w := newHandOverWorld(t, false, bOld, false)
			w.store.files[mainLease] = leaseBody(t, movedBefore)
			race := &raceStore{fakeStore: w.store, other: func() {
				if err := w.order[1].Reconcile(context.Background()); err != nil {
					t.Error(err)
				}
			}}
			w.order[0].Store = race
			if err := w.order[0].Reconcile(context.Background()); err != nil {
				t.Fatal(err)
			}
			if race.lost != 1 || w.commitsOn(mainLease) != 1 || w.commitsOn(branchLease) != 0 {
				t.Fatalf("lost=%d, want one swap lost and one commit of the lease file on main:\n%s", race.lost, strings.Join(w.store.commits, "\n"))
			}
			w.rounds(t, 40)
			if w.s.dbs[regionB].lastProm != "tok-"+regionA {
				t.Fatalf("the move did not finish with the token: %+v", w.s.dbs[regionB])
			}
		})
	}
}

// Through the writer's Git server: a lease that is held on main is not
// replaced; when it has expired the mark is one commit, and the lease branch,
// which the first write there makes from main, then carries the move.
func TestHandOver_WaitsForAHeldLeaseAndIsOneCommitOnMain(t *testing.T) {
	g := fake.New()
	defer g.Close()
	repo := gitwrite.Repo{Owner: "acme", Name: "catalyst-tenant", Branch: "main"}
	w := newHandOverWorld(t, false, false, true)
	for _, r := range []string{regionA, regionB} {
		g.Put(repo, regionfile.AppPath(r, "wp"), regionFile(t, r, regionA, regionB))
	}
	g.Put(repo, mainLease, leaseBody(t, held(regionA, w.clock, movedBefore.Transition)))
	b := w.order[0]
	b.Store = GiteaStore{Writer: g}
	tick := func(n int) {
		t.Helper()
		for i := 0; i < n; i++ {
			if err := b.Reconcile(context.Background()); err != nil {
				t.Fatal(err)
			}
			w.clock = w.clock.Add(10 * time.Second)
		}
	}
	tick(6)
	if n := len(g.Commits()); n != 0 {
		t.Fatalf("%d commits while region A holds the lease on main", n)
	}
	tick(20)
	on := map[string]int{}
	for _, c := range g.Commits() {
		for _, p := range c.Paths {
			if p == mainLease {
				on[c.Repo.Branch]++
			}
		}
	}
	if on["main"] != 1 || on[regionfile.LeaseBranch] < 2 {
		t.Fatalf("lease commits per branch = %v, want the mark alone on main and the renewals on the lease branch", on)
	}
	repo.Branch = regionfile.LeaseBranch
	data, _, err := g.Read(context.Background(), gitwrite.ContinuumOrg(), repo, mainLease)
	if err != nil {
		t.Fatal(err)
	}
	if l, err := transition.ParseLease(data); err != nil || l.Holder != regionB || l.HandedOver == "" || !l.Transition.InFlight() {
		t.Fatalf("lease on the lease branch = %+v (%v), want region B's move under the mark", l, err)
	}
}

// After a rollback the earlier version stands still on the mark. It must say
// so, and not report the outcome of the move before the hand-over.
func TestHandOver_AfterARollbackAMoveThatDoesNotStartIsNotHealthy(t *testing.T) {
	w := newHandOverWorld(t, false, true, false)
	w.store.files[mainLease] = leaseBody(t, movedBefore)
	if err := w.order[0].Reconcile(context.Background()); err != nil { // writes the mark
		t.Fatal(err)
	}
	w.order = w.order[1:]
	w.rounds(t, 5)
	if c := conditionOf(t, w.order[0], "Ready"); w.commitsOn(mainLease) != 1 || c["status"] != "False" || c["reason"] != "Transitioning" {
		t.Fatalf("want the mark and Ready=False Transitioning in the earlier version, got %v\n%s", c, strings.Join(w.store.commits, "\n"))
	}
}

// A move that was in flight on main at the upgrade and never ends: setting the
// Primary back ends it, and the next move hands the lease over.
func TestHandOver_AStuckMoveOnMainEndsWhenThePrimaryIsSetBack(t *testing.T) {
	w := newHandOverWorld(t, false, false, false)
	w.store.files[mainLease] = leaseBody(t, held(regionA, w.clock, moveRecord(regionA, regionB, transition.OutcomeTransitioning)))
	w.store.files[regionfile.AppPath(regionA, "wp")] = regionFile(t, regionA, regionB, regionB)
	// The renewals of a day are bounded, so their number does not say that the
	// lease was kept: the file does, as each tick of the hour finds it.
	kept := func() transition.LeaseFile {
		l, err := transition.ParseLease(w.store.files[mainLease])
		if err != nil {
			t.Fatal(err)
		}
		if l.Holder != regionA || l.Expired(w.clock) {
			t.Fatalf("%s into the move region A does not hold its lease: %+v", w.clock.Sub(handOverClock), l)
		}
		return l
	}
	for i := 0; i < 360; i++ { // an hour in which Flux applies nothing
		kept()
		for _, c := range w.order {
			if err := c.Reconcile(context.Background()); err != nil {
				t.Fatal(err)
			}
		}
		w.clock = w.clock.Add(10 * time.Second)
	}
	l := kept()
	if c := conditionOf(t, w.order[0], "Ready"); c["reason"] != "TransitionFailed" || w.commitsOn(mainLease) < 40 {
		t.Fatalf("want a Failed move that renews on main, got %d commits, the lease %+v and %v", w.commitsOn(mainLease), l, c)
	}
	want := func(desired string) {
		for _, r := range []string{regionA, regionB} {
			w.store.files[regionfile.AppPath(r, "wp")] = regionFile(t, r, w.s.fields(r).Primary, desired)
		}
	}
	want(regionA)
	w.rounds(t, 10)
	n := w.commitsOn(mainLease)
	w.rounds(t, 10)
	if c := conditionOf(t, w.order[0], "Ready"); c["status"] != "True" || w.commitsOn(mainLease) != n || !w.s.dbs[regionA].primary {
		t.Fatalf("the move did not end: %v", c)
	}
	want(regionB)
	w.rounds(t, 40)
	// Region A applied the file of the stuck move first and went back from there:
	// this demotion is its second one.
	if tok := w.s.dbs[regionA].demTok; w.commitsOn(mainLease) != n+1 || tok == "" || w.s.dbs[regionB].lastProm != tok {
		t.Fatalf("want one more commit on main, the mark, and the move made: %d, %+v", w.commitsOn(mainLease)-n, w.s.dbs[regionB])
	}
}

// oldMove is a move A to B of long ago, with the steps it had finished.
func oldMove(outcome string, loss bool, done ...string) *transition.Record {
	r := moveRecord(regionA, regionB, outcome)
	r.LossMode = loss
	if !loss {
		r.Tokens = map[string]string{"acme/wp": "tok-of-long-ago"}
	}
	for _, ph := range done {
		r.Activity = append(r.Activity, transition.Activity{ID: ph + "-acme-wp", Phase: ph, Member: "wp", State: transition.StateSucceeded, StartedAt: oldMark, FinishedAt: oldMark})
	}
	return r
}

// Region A is the Primary again and is lost again. A finished move away from
// it, of an earlier loss, is no answer to this one: the survivor promotes.
func TestHandOver_ANewLossIsNotAnsweredWithTheRecordOfAnEarlierOne(t *testing.T) {
	mark := transition.HandOverMark("acme--dr-wp", handOverClock)
	for name, prep := range map[string]func(*handOverWorld){
		"in the mark, the branch lost": func(w *handOverWorld) {
			m := mark
			m.Transition = oldMove(transition.OutcomeConverged, true, transition.Phases...)
			w.store.files[mainLease] = leaseBody(t, m)
		},
		"on the branch, put back": func(w *handOverWorld) {
			w.store.files[mainLease] = leaseBody(t, mark)
			w.store.files[branchLease] = leaseBody(t, transition.LeaseFile{TTLSeconds: 60, HandedOver: mark.RenewedAt,
				Transition: oldMove(transition.OutcomeConverged, true, transition.Phases...)})
		},
	} {
		t.Run(name, func(t *testing.T) {
			w := newHandOverWorld(t, false, false, true)
			for _, r := range []string{regionA, regionB} {
				w.store.files[regionfile.AppPath(r, "wp")] = regionFile(t, r, regionA, regionA)
			}
			prep(w)
			b := w.order[0]
			b.PromotedFrom = func() string { return regionA }
			w.s.down[regionA] = true
			for i := 0; i < 60; i++ {
				if err := b.Reconcile(context.Background()); err != nil {
					t.Fatal(err)
				}
				w.s.step(t)
				w.clock = w.clock.Add(10 * time.Second)
			}
			if !w.s.dbs[regionB].primary {
				t.Fatalf("the survivor was not promoted; Ready = %v", conditionOf(t, b, "Ready"))
			}
		})
	}
}

// An unfinished move whose first step is done, while the files and databases
// say A again. It is not followed: the move is made anew, with a new token.
func TestHandOver_AnOutdatedRecordNeverMakesTwoPrimaries(t *testing.T) {
	for name, onBranch := range map[string]bool{"the branch put back": true, "deleted in the move, installed again": false} {
		for _, loss := range []bool{false, true} {
			t.Run(name+map[bool]string{false: "/planned", true: "/loss"}[loss], func(t *testing.T) {
				w := newHandOverWorld(t, false, false, false)
				l := held(regionA, handOverClock.Add(-time.Hour), oldMove(transition.OutcomeTransitioning, loss, transition.PhaseTrafficOff))
				key := mainLease
				if onBranch {
					mark := transition.HandOverMark("acme--dr-wp", handOverClock.Add(-2*time.Hour))
					w.store.files[mainLease] = leaseBody(t, mark)
					l.HandedOver, key = mark.RenewedAt, branchLease
				}
				w.store.files[key] = leaseBody(t, l)
				w.rounds(t, 40)
				if w.s.dbs[regionA].primary || w.s.dbs[regionB].lastProm != "tok-"+regionA {
					t.Fatalf("the move was not made with a new token: A=%+v B=%+v", w.s.dbs[regionA], w.s.dbs[regionB])
				}
			})
		}
	}
}

// The mark is a lease file, so it could carry a record. None is read from it.
func TestHandOver_ARecordInTheMarkIsNotRead(t *testing.T) {
	store := newFakeStore()
	mark := transition.HandOverMark("acme--dr-wp", handOverClock)
	mark.Transition = oldMove(transition.OutcomeConverged, true, transition.Phases...)
	store.files[mainLease] = leaseBody(t, mark)
	c := &Controller{Store: store, Region: regionA}
	l, err := c.readLease(context.Background(), Repo{}, mainLease)
	if err != nil || !l.unwritten || l.HandedOver != mark.RenewedAt || l.Transition != nil {
		t.Fatalf("want no lease and no record under the mark, got %+v (%v)", l, err)
	}
}

// A person ended a Blocked group by naming B, its running primary, in every
// file; B is the target of the old record too. The record is closed in the
// lease, the lease is released, and no region file is written.
func TestHandOver_NamingTheRunningPrimaryEndsTheOldMove(t *testing.T) {
	w := newHandOverWorld(t, false, false, false)
	mark := transition.HandOverMark("acme--dr-wp", handOverClock.Add(-2*time.Hour))
	l := held(regionA, handOverClock.Add(-time.Hour), oldMove(transition.OutcomeFailed, false, transition.PhaseTrafficOff))
	l.HandedOver = mark.RenewedAt
	w.store.files[mainLease], w.store.files[branchLease] = leaseBody(t, mark), leaseBody(t, l)
	for _, r := range []string{regionA, regionB} {
		w.store.files[regionfile.AppPath(r, "wp")] = regionFile(t, r, regionB, regionB)
	}
	w.s.dbs[regionA].primary, w.s.dbs[regionB].primary = false, true
	for i := 0; i < 60; i++ {
		for _, c := range w.order {
			if err := c.Reconcile(context.Background()); err != nil {
				t.Fatal(err)
			}
		}
		w.s.step(t)
		w.clock = w.clock.Add(10 * time.Second)
	}
	l, err := transition.ParseLease(w.store.files[branchLease])
	if err != nil || l.Holder != "" || l.Transition.InFlight() || len(w.store.commits) != 1 || w.commitsOn(branchLease) != 1 {
		t.Fatalf("want one commit, the lease released with the move closed, got %+v (%v)\n%s", l, err, strings.Join(w.store.commits, "\n"))
	}
	for _, c := range w.order {
		if ready := conditionOf(t, c, "Ready"); ready["status"] != "True" {
			t.Fatalf("%s: %v", c.Region, ready)
		}
	}
}
