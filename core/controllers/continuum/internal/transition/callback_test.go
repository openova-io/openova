package transition

import (
	"fmt"
	"math/rand"
	"testing"
	"time"

	"github.com/openova-io/openova/core/controllers/pkg/regionfile"
)

// callBack is a group of two databases, moved out of home and called back.
type callBack struct {
	regions []string // the first is the Git server's; nil = a and b
	home    string
	at      int  // called back after this commit of the move
	early   bool // before Flux applies that commit
	again   int  // the call back is itself taken back after so many ticks (-1 = never)
	// interrupted: so many demotions in home end without a token.
	interrupted int
	moved       bool // the group has moved into home before
	lose        int  // this commit after the call back does not reach Git
	restarts    int  // the controller starts anew before so many ticks
	// flips replaces at and again: the group is sent to the other region, and
	// the other way again after each of these numbers of ticks.
	flips  []int
	onward string // sent on to this region instead of back to home
	// gone is lost so many ticks after the call back and is back goneFor later.
	gone               string
	goneAfter, goneFor int
	auto               bool // a lost region is moved away from without a person
	turned             bool // the call back is taken back when that region is back
	plain              bool // the chart has no peer rule
}

func (c callBack) run(t *testing.T) bool {
	t.Helper()
	regions := c.regions
	if regions == nil {
		regions = []string{"a", "b"}
	}
	other := map[string]string{"a": "b", "b": "a"}
	members := []Member{wp(regions...), db(regions...)}
	groups, errs := Groups(members)
	if len(errs) > 0 || len(groups) != 1 {
		t.Fatal(groups, errs)
	}
	g, begin := groups[0], c.home
	if c.moved {
		begin = other[c.home]
	}
	w := newWorld(t, regions, members, begin)
	for _, m := range members {
		for _, r := range m.Regions {
			w.live[m.Key()][r].DB.PeerRule = !c.plain
			w.live[m.Key()][r].DB.RunningPrimary = map[bool]Tri{true: True, false: False}[r == begin]
		}
		w.asks(m.Key(), begin, begin == "a" && !c.plain)
	}
	p := policy
	p.GitRegion, p.AutoPromoteOnRegionLoss = "a", c.auto
	s := &gapRun{}
	if c.moved {
		w.setDesired(c.home)
		s.ticks(w, g, p, 60)
		if s.rec.InFlight() || len(w.commits) < 4 || w.live[g.Members[0].Key()][begin].DB.DemotionToken == "" {
			t.Fatalf("setup: %+v %s", s.rec, commitsString(w.commits))
		}
	}
	w.interrupt[c.home] = c.interrupted
	end := other[c.home]
	if c.at == 0 && c.flips == nil {
		end = c.home // no move: only a region is lost
	}
	w.setDesired(end)
	turn := func() {
		end = other[end]
		w.setDesired(end)
	}
	if c.flips != nil {
		for _, n := range c.flips {
			s.ticks(w, g, p, n)
			turn()
		}
	} else {
		before := len(w.commits)
		for i := 0; i < 300 && len(w.commits) < before+c.at; i++ {
			if v := w.view(); c.early && len(w.commits) == before+c.at-1 {
				// The last commit is made and not applied.
				res := Plan(g, s.rec, v, p)
				if res.Record != nil {
					s.rec = res.Record
				}
				s.gaps, s.promotions, _ = NextGaps(s.gaps, s.promotions, g, s.rec, v, res.Commit)
				if res.Commit != nil {
					w.commit(*res.Commit)
					break
				}
				w.apply()
				w.now = w.now.Add(10 * time.Second)
				continue
			}
			s.ticks(w, g, p, 1)
		}
		if len(w.commits) != before+c.at {
			t.Fatalf("setup: %s", commitsString(w.commits))
		}
		switch {
		case c.onward != "":
			end = c.onward
			w.setDesired(end)
		case c.at > 0:
			turn()
		}
		s.lose, s.restarts = c.lose, c.restarts
		if c.again >= 0 {
			s.ticks(w, g, p, c.again)
			turn()
		}
		if c.gone != "" {
			s.ticks(w, g, p, c.goneAfter)
			w.down[c.gone] = w.now
			s.ticks(w, g, p, c.goneFor)
			delete(w.down, c.gone)
			if c.turned {
				turn()
			}
		}
	}
	s.ticks(w, g, p, 150)
	res := Plan(g, s.rec, w.view(), p)
	ok := true
	bad := func(format string, args ...any) {
		ok = false
		t.Errorf("%+v: %s\n%s: %s\n%s", c, fmt.Sprintf(format, args...), res.Outcome, res.Message, commitsString(w.commits))
	}
	if len(w.untokened) > 0 {
		bad("promoted %v", w.untokened)
	}
	for _, m := range members {
		if !w.live[m.Key()][end].DB.Primary {
			bad("%s has no writer in %s", m.App, end)
		}
		if standbyRegion(m, end) == "" {
			continue // over three regions no single peer is waited for
		}
		if f := w.files[m.Key()][end].Fields; f.Primary != end || f.PeerStandby != (end == "a" && !c.plain) {
			bad("the file of %s in %s: %+v", m.App, end, f)
		}
	}
	if res.Outcome != OutcomeConverged || c.gone == "" && len(s.promotions) != 0 {
		bad("promotions on the record %+v", s.promotions)
	}
	return ok
}

// everyCallBack runs change on every point at which a move of two databases is
// called back, and at which that is itself taken back or not. The group ends
// with a writer in the region named last, with its wait for the peer, and nothing
// is said to be missing: what was promoted was promoted with the token of the
// old writer's demotion. A pull request runs every third again of each point, from
// another one at the next point, so that each is run at some; the long run runs all.
func everyCallBack(t *testing.T, change func(c *callBack)) {
	t.Helper()
	bad := 0
	for i, home := range []string{"a", "b"} {
		for at := 1; at <= 4; at++ {
			for again := -1; again <= 14; again++ {
				if !long && (again+at+i+1)%3 != 0 {
					continue
				}
				c := callBack{home: home, at: at, early: true, again: again}
				change(&c)
				if !c.run(t) {
					if bad++; bad == 3 {
						t.Fatal("the other cases are not run")
					}
				}
			}
		}
	}
}

func TestCallBack(t *testing.T) {
	for name, change := range map[string]func(c *callBack){
		"before Flux applied the commit": func(*callBack) {},
		"after Flux applied the commit":  func(c *callBack) { c.early = false },
		"a demotion was interrupted":     func(c *callBack) { c.interrupted = 1 },
		"moved before":                   func(c *callBack) { c.moved = true },
		"moved before and interrupted":   func(c *callBack) { c.moved, c.interrupted = true, 1 },
		"without the peer rule":          func(c *callBack) { c.plain, c.moved = true, c.again%2 == 0 },
		"restarts":                       func(c *callBack) { c.restarts = 40 },
		"moved before, restarts":         func(c *callBack) { c.moved, c.restarts = true, 40 },
		"three regions":                  func(c *callBack) { c.regions = []string{"a", "b", "c"} },
		"three regions, moved before":    func(c *callBack) { c.regions, c.moved = []string{"a", "b", "c"}, true },
		"sent on to a third region": func(c *callBack) {
			c.regions, c.moved, c.onward, c.again = []string{"a", "b", "c"}, c.again%2 == 0, "c", -1
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			everyCallBack(t, change)
		})
	}
}

// A commit that does not reach Git (a conflict on the file, a fault of the Git
// server, a restart between the two writes) is made again by the next tick from
// the record that already stands in the lease.
func TestCallBack_ACommitDoesNotReachGit(t *testing.T) {
	for _, moved := range []bool{false, true} {
		for n := 1; n <= 6; n++ {
			t.Run(fmt.Sprintf("moved before %t, commit %d", moved, n), func(t *testing.T) {
				t.Parallel()
				everyCallBack(t, func(c *callBack) { c.moved, c.lose = moved, n })
			})
		}
	}
}

// A region is lost at each point of the call back and comes back.
func TestCallBack_ARegionIsLost(t *testing.T) {
	for _, gone := range []string{"a", "b"} {
		for _, auto := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, automatic %t", gone, auto), func(t *testing.T) {
				t.Parallel()
				everyCallBack(t, func(c *callBack) {
					c.goneAfter, c.again, c.moved = (c.again+1)*3/2, -1, c.again%2 == 0
					c.gone, c.goneFor, c.auto = gone, 40, auto
				})
			})
		}
	}
}

// The region the group is called back from is lost, the move away from it goes
// on without a token, and the region is back at each point of that. The group
// ends with a writer, also when it is then sent there after all: then only the
// writer is judged. The region was lost with a token in its file, nothing it says
// later shows whether it promoted with it, and a token used twice is refused for
// good, so it is promoted without one.
func TestCallBack_ALostRegionIsBackSoon(t *testing.T) {
	for _, turned := range []bool{false, true} {
		for n := 11; n <= 18; n++ {
			for after := 0; after <= 8; after++ {
				t.Run(fmt.Sprintf("sent there %t, lost after %d ticks for %d", turned, after, n), func(t *testing.T) {
					t.Parallel()
					for i := 0; i < 16; i++ {
						home, gone := "a", "b"
						if i%2 == 1 {
							home, gone = gone, home
						}
						callBack{home: home, at: 1 + i/2%4, early: true, again: -1, moved: i >= 8,
							gone: gone, goneAfter: after, goneFor: n, auto: true, turned: turned}.run(t)
					}
				})
			}
		}
	}
}

// Before it is demoted, a database that has to be promoted first must have
// promoted with the token it was given, and the token of its earlier demotion must
// be gone from its status.
func TestCallBack_AStatusThatLagsIsNotTaken(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(db *DBStatus)
		ready  bool
	}{
		"promoted":                         {func(*DBStatus) {}, true},
		"the old demotion token is there":  {func(db *DBStatus) { db.DemotionToken = "tok-b-old" }, false},
		"promoted with an earlier token":   {func(db *DBStatus) { db.LastPromotionToken = "tok-a-old" }, false},
		"no instance runs as the primary":  {func(db *DBStatus) { db.RunningPrimary = False }, false},
		"the instances are not reported":   {func(db *DBStatus) { db.RunningPrimary = Unknown }, false},
		"the Cluster is not to be primary": {func(db *DBStatus) { db.Primary = false }, false},
	} {
		t.Run(name, func(t *testing.T) {
			m := db("a", "b")
			w := newWorld(t, []string{"a", "b"}, []Member{m}, "b")
			gs, _ := Groups([]Member{m})
			f := w.files[m.Key()]["b"]
			f.Fields.PromotionToken = "tok-a"
			w.files[m.Key()]["b"] = f
			d := &w.live[m.Key()]["b"].DB
			d.RunningPrimary, d.LastPromotionToken = True, "tok-a"
			tc.change(d)
			w.setDesired("a")
			old := &Record{ID: "a-to-b-1", From: "a", To: "b", Outcome: OutcomeTransitioning, Tokens: map[string]string{m.Key(): "tok-a"}}
			res := Plan(gs[0], old, w.view(), policy)
			if (res.Commit != nil) != tc.ready || tc.ready && res.Commit.Fields.Primary != "a" || tc.ready == (res.Record.HandOver[m.Key()] != "") {
				t.Fatalf("%+v %s: %s; %+v", res.Commit, res.Outcome, res.Message, res.Record)
			}
		})
	}
}

// A region that does not answer is not named the primary: its token is kept, and
// given when it answers again.
func TestCallBack_ASilentRegionKeepsItsToken(t *testing.T) {
	m := db("a", "b")
	w := newWorld(t, []string{"a", "b"}, []Member{m}, "a")
	gs, _ := Groups([]Member{m})
	w.apply()
	for _, r := range m.Regions {
		f := w.files[m.Key()][r]
		f.Fields.Primary = "a"
		w.files[m.Key()][r] = f
	}
	d := &w.live[m.Key()]["a"].DB
	d.Primary, d.RunningPrimary = false, False // demoted in b, promoted nowhere
	rec := &Record{ID: "b-to-a-1", From: "b", To: "a", StartedAt: ts(w.now), Outcome: OutcomeTransitioning, HandOver: map[string]string{m.Key(): "tok-a"}}
	w.setDesired("a")
	w.down["b"] = w.now
	res := Plan(gs[0], rec, w.view(), policy)
	if res.Commit != nil || res.Record.HandOver[m.Key()] != "tok-a" {
		t.Fatalf("%+v %s; %+v", res.Commit, res.Message, res.Record)
	}
	delete(w.down, "b")
	res = Plan(gs[0], res.Record, w.view(), policy)
	if res.Commit == nil || res.Commit.Region != "b" || res.Commit.Fields.Primary != "b" || res.Commit.Fields.PromotionToken != "tok-a" {
		t.Fatalf("%+v %s; %+v", res.Commit, res.Message, res.Record)
	}
}

// A move that went on as a region loss knows the token of a member it had demoted
// before that. When it is replaced before it promotes that member, the member is
// promoted with the token.
func TestCallBack_ALossMoveHandsOverTheTokenItKnows(t *testing.T) {
	members := []Member{wp("a", "b"), db("a", "b")}
	w := newWorld(t, []string{"a", "b"}, members, "a")
	gs, _ := Groups(members)
	app, base := members[0].Key(), members[1].Key()
	for _, r := range []string{"a", "b"} {
		w.live[app][r].DB.Primary, w.live[app][r].DB.RunningPrimary = false, False
	}
	w.live[app]["b"].DB.DemotionToken = "tok-b"
	w.writer[app], w.newest[app] = "b", "tok-b"
	w.files[app]["a"] = FileView{Exists: true, Fields: regionfile.TransitionFields{Primary: "b"}}
	w.setDesired("b")
	// The move away from the lost region b had promoted db in a.
	rec := &Record{ID: "b-to-a-1", From: "b", To: "a", StartedAt: ts(w.now), Outcome: OutcomeTransitioning, LossMode: true,
		Tokens:   map[string]string{app: "tok-b"},
		Activity: []Activity{{ID: step{PhaseDataPrimary, members[1]}.id(), Phase: PhaseDataPrimary, State: StateSucceeded}}}
	res, _ := w.run(gs[0], rec, policy, 60)
	if res.Outcome != OutcomeConverged || commitsString(w.commits[:1]) != "wp@a:a+tok-b" || len(w.untokened) != 0 ||
		!w.live[app]["b"].DB.Primary || !w.live[base]["b"].DB.Primary {
		t.Fatalf("%s: %s; %v; %s", res.Outcome, res.Message, w.untokened, commitsString(w.commits))
	}
}

// Two databases have their token in the file of a region that is lost before it
// shows whether it promoted with them. Neither token is kept to be used again.
func TestCallBack_ATokenThatMayBeUsedIsNotKept(t *testing.T) {
	members := []Member{wp("a", "b"), db("a", "b")}
	w := newWorld(t, []string{"a", "b"}, members, "a")
	gs, _ := Groups(members)
	rec := &Record{ID: "b-to-a-1", From: "b", To: "a", StartedAt: ts(w.now), Outcome: OutcomeTransitioning, HandOver: map[string]string{}}
	for _, m := range members {
		k := m.Key()
		rec.HandOver[k] = "tok-" + m.App
		w.live[k]["a"].DB.Primary = false
		w.files[k]["b"] = FileView{Exists: true, Desired: "a", Fields: regionfile.TransitionFields{Primary: "b", PromotionToken: "tok-" + m.App}}
	}
	w.down["b"] = w.now.Add(-10 * time.Minute)
	p := policy
	p.AutoPromoteOnRegionLoss = true
	res, rec := w.run(gs[0], rec, p, 40)
	if res.Outcome != OutcomeConverged || len(rec.HandOver) != 0 || commitsString(w.commits[:2]) != "wp@b:a db@b:a" {
		t.Fatalf("%s: %s; %v; %s", res.Outcome, res.Message, rec.HandOver, commitsString(w.commits))
	}
}

// The writer's region is lost and the group moves away from it. The region is
// back before that move is through, and the group moves home again: from a region
// that has promoted some databases and not the others. What those publish there is
// the token of the move before.
func TestCallBack_AMoveAwayFromALostRegionIsReplaced(t *testing.T) {
	for _, moved := range []bool{false, true} {
		for _, home := range []string{"a", "b"} {
			for _, plain := range []bool{false, true} {
				for n := 10; n <= 30; n++ {
					t.Run(fmt.Sprintf("moved before %t, %s lost for %d ticks, without the peer rule %t", moved, home, n, plain), func(t *testing.T) {
						callBack{home: home, again: -1, moved: moved, gone: home, goneFor: n, auto: true, plain: plain}.run(t)
					})
				}
			}
		}
	}
}

func TestCallBack_ManyChangesOfMind(t *testing.T) {
	for _, moved := range []bool{false, true} {
		t.Run(fmt.Sprintf("moved before %t", moved), func(t *testing.T) {
			t.Parallel()
			rnd := rand.New(rand.NewSource(624)) //nolint:gosec // a fixed list of test cases, no secret
			for i, bad := 0, 0; i < 400 && bad < 3; i++ {
				c := callBack{home: "a", moved: moved}
				if rnd.Intn(2) == 1 {
					c.home = "b"
				}
				for range 2 + rnd.Intn(5) {
					c.flips = append(c.flips, 1+rnd.Intn(22))
				}
				if !c.run(t) {
					bad++
				}
			}
		})
	}
}
