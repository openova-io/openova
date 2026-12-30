package transition

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/openova-io/openova/core/controllers/pkg/regionfile"
)

// groupOf is a group of two databases (wp depends on db) in regions, whose
// writer is in begin. plain: the chart has no peer rule.
func groupOf(t *testing.T, plain bool, begin string, regions ...string) (*world, Group) {
	t.Helper()
	members := []Member{wp(regions...), db(regions...)}
	gs, errs := Groups(members)
	if len(errs) > 0 || len(gs) != 1 {
		t.Fatal(gs, errs)
	}
	w := newWorld(t, regions, members, begin)
	for _, m := range members {
		for _, r := range regions {
			w.live[m.Key()][r].DB.PeerRule = !plain
			w.live[m.Key()][r].DB.RunningPrimary = map[bool]Tri{true: True, false: False}[r == begin]
		}
	}
	return w, gs[0]
}

// unhealthy: one instance of every Cluster in region r is gone for good. The
// primary runs, streams and serves; the Cluster is not Ready.
func unhealthy(w *world, r string) {
	for _, rs := range w.live {
		rs[r].DB.Ready, rs[r].DB.Phase = false, "Waiting for the instances to become active"
	}
}

// writersIn says which member has not exactly one writer, in region r.
func writersIn(w *world, g Group, r string) []string {
	var bad []string
	for _, m := range g.Members {
		var in []string
		for _, x := range m.Regions {
			if w.live[m.Key()][x].DB.Primary {
				in = append(in, x)
			}
		}
		if len(in) != 1 || in[0] != r {
			bad = append(bad, fmt.Sprintf("%s writes in %v, not in %s", m.App, in, r))
		}
	}
	return bad
}

// A move a to b has finished. Later one instance in b is gone for good, and a
// person sends the group back to a. The group leaves b: a demotion needs a
// running primary, not a Ready Cluster. Before, the move waited for b to be
// Ready, committed nothing and stood Failed until b was whole again.
func TestReplaced_TheGroupLeavesARegionThatIsNotReady(t *testing.T) {
	for _, moved := range []bool{false, true} {
		t.Run(fmt.Sprintf("b got its writer by a move %t", moved), func(t *testing.T) {
			begin := "b"
			if moved {
				begin = "a"
			}
			w, g := groupOf(t, false, begin, "a", "b")
			s := &gapRun{}
			w.setDesired("b")
			s.ticks(w, g, policy, 100)
			unhealthy(w, "b")
			s.ticks(w, g, policy, 10)
			before := len(w.commits)
			w.setDesired("a")
			s.ticks(w, g, policy, 400)
			res := Plan(g, s.rec, w.view(), policy)
			if bad := writersIn(w, g, "a"); len(bad) > 0 || res.Outcome != OutcomeConverged || len(w.untokened) > 0 {
				t.Errorf("%v %v; %s: %s; %s", bad, w.untokened, res.Outcome, res.Message, commitsString(w.commits[before:]))
			}
		})
	}
}

// The group is called back because the region it moves to is not well: its
// databases have promoted there, and their Clusters are not Ready.
func TestReplaced_CalledBackFromARegionThatIsNotReady(t *testing.T) {
	w, g := groupOf(t, false, "a", "a", "b")
	s := &gapRun{}
	w.setDesired("b")
	for i := 0; i < 100 && len(w.commits) < 3; i++ {
		s.ticks(w, g, policy, 1)
	}
	unhealthy(w, "b")
	s.ticks(w, g, policy, 5)
	w.setDesired("a")
	s.ticks(w, g, policy, 400)
	res := Plan(g, s.rec, w.view(), policy)
	if bad := writersIn(w, g, "a"); len(bad) > 0 || res.Outcome != OutcomeConverged || len(w.untokened) > 0 {
		t.Errorf("%v %v; %s: %s; %s", bad, w.untokened, res.Outcome, res.Message, commitsString(w.commits))
	}
}

// A move away from the lost region a had promoted db in b and not wp, and b's
// Clusters are not Ready. a is back and the group goes home. It leaves b also
// for the members that it first promotes there, as the replaced move would have
// done: they need no Ready Cluster either.
func TestReplaced_ALossMoveIsReplacedInARegionThatIsNotReady(t *testing.T) {
	w, g := groupOf(t, false, "a", "a", "b")
	p := policy
	p.AutoPromoteOnRegionLoss = true
	s := &gapRun{}
	w.down["a"] = w.now
	for i := 0; i < 40 && !strings.Contains(commitsString(w.commits), "db@b:b"); i++ {
		s.ticks(w, g, p, 1)
	}
	if got := commitsString(w.commits); got != "wp@a:b db@a:b db@b:b" {
		t.Fatalf("setup: %s", got)
	}
	unhealthy(w, "b")
	delete(w.down, "a")
	s.ticks(w, g, p, 300)
	res := Plan(g, s.rec, w.view(), p)
	// wp is promoted in b without the token of a's demotion: that is the move
	// away from a lost region (CTL-639), not judged here.
	t.Logf("not judged: %v", w.untokened)
	if bad := writersIn(w, g, "a"); len(bad) > 0 || res.Outcome != OutcomeConverged {
		t.Errorf("%v; %s: %s; %s", bad, res.Outcome, res.Message, commitsString(w.commits))
	}
}

// Three regions. The group moves from a to c; db is promoted there and wp is
// not, and c is lost; the group is sent to b. wp's file in c still names a: it
// names b before b promotes. Before, the step ended without that commit, and
// once c was back its files disagreed: Blocked, and no writer, until a person
// edited Git.
func TestReplaced_TheTargetIsLostHalfWay(t *testing.T) {
	w, g := groupOf(t, false, "a", "a", "b", "c")
	p := policy
	p.AutoPromoteOnRegionLoss = true
	s := &gapRun{}
	w.setDesired("c")
	for i := 0; i < 100 && len(w.commits) < 3; i++ {
		s.ticks(w, g, p, 1)
	}
	if got := commitsString(w.commits); got != "wp@a:c db@a:c db@c:c+tok-a-2" {
		t.Fatalf("setup: %s", got)
	}
	w.down["c"] = w.now
	w.setDesired("b")
	s.ticks(w, g, p, 60)
	delete(w.down, "c")
	s.ticks(w, g, p, 240)
	res := Plan(g, s.rec, w.view(), p)
	// wp is promoted in b without the token of its demotion in a, which the move
	// knew: the move goes on as the loss of c (CTL-639), not judged here.
	t.Logf("not judged: %v", w.untokened)
	if bad := writersIn(w, g, "b"); len(bad) > 0 || res.Outcome != OutcomeConverged {
		t.Errorf("%v; %s: %s; %s", bad, res.Outcome, res.Message, commitsString(w.commits))
	}
	for _, m := range g.Members {
		for _, r := range m.Regions {
			if f := w.files[m.Key()][r].Fields; f.Primary != "b" {
				t.Errorf("the file of %s in %s names %q", m.App, r, f.Primary)
			}
		}
	}
}

// event is one change of the world in an order: desire (the Primary is set to
// region), down, up, late (Flux in region goes on applying the files of now),
// ontime (it applies the newest again).
type event struct {
	at     int
	kind   string
	region string
}

// order is one sequence of events for a group of two databases whose writer
// is in a; moved: it moved there from b before.
type order struct {
	regions []string
	plain   bool
	moved   bool
	evs     []event
}

func (o order) String() string {
	var b strings.Builder
	fmt.Fprintf(&b, "%v plain=%t moved=%t", o.regions, o.plain, o.moved)
	for _, e := range o.evs {
		fmt.Fprintf(&b, " %d:%s-%s", e.at, e.kind, e.region)
	}
	return b.String()
}

// seen counts what an order does that is not judged here.
type seen struct {
	// beside: commits that name a primary while another region that answers
	// runs one; untokened: promotions without the token of the last writer,
	// whose region answers. A move that goes on as the loss of a region does
	// both (CTL-639). two: ticks after which two regions that answer run a
	// primary of one member.
	beside, untokened, two int
}

// run plays the order with automatic promotion on the loss of a region and
// says which member does not end with exactly one writer, in the region named
// last.
func (o order) run(t *testing.T) (bad []string, n seen) {
	begin := "a"
	if o.moved {
		begin = "b"
	}
	w, g := groupOf(t, o.plain, begin, o.regions...)
	p := policy
	p.AutoPromoteOnRegionLoss = true
	s := &gapRun{}
	w.setDesired("a")
	if o.moved {
		s.ticks(w, g, p, 60)
	}
	w.lossRace = true
	late := map[string]map[string]FileView{}
	desired := "a"
	tick := func() {
		v := w.view()
		res := Plan(g, s.rec, v, p)
		if res.Record != nil {
			s.rec = res.Record
		}
		s.gaps, s.promotions, _ = NextGaps(s.gaps, s.promotions, g, s.rec, v, res.Commit)
		if c := res.Commit; c != nil {
			w.lossMove = s.rec != nil && s.rec.LossMode
			if c.Fields.Primary == c.Region && !w.lossMove {
				for r, ms := range w.live[c.Member] {
					if r != c.Region && ms.DB.Primary && w.down[r].IsZero() {
						n.beside++
						w.lossMove = true // counted, not fatal
					}
				}
			}
			w.commit(*c)
		}
		// Flux is late in a region: it applies the files it had then.
		now := map[string]map[string]FileView{}
		for r, then := range late {
			now[r] = map[string]FileView{}
			for k, fv := range then {
				now[r][k], w.files[k][r] = w.files[k][r], fv
			}
		}
		w.apply()
		// A primary whose file names it again with a token reports that token.
		for k, rs := range w.live {
			writers := 0
			for r, ms := range rs {
				if fv := w.files[k][r].Fields; w.down[r].IsZero() && ms.DB.Primary && fv.Primary == r && fv.PromotionToken != "" {
					ms.DB.LastPromotionToken = fv.PromotionToken
				}
				if w.down[r].IsZero() && ms.DB.Primary {
					writers++
				}
			}
			if writers > 1 {
				n.two++
			}
		}
		for r, fs := range now {
			for k, fv := range fs {
				w.files[k][r] = fv
			}
		}
		w.now = w.now.Add(10 * time.Second)
	}
	at := 0
	for _, e := range o.evs {
		for ; at < e.at; at++ {
			tick()
		}
		switch e.kind {
		case "desire":
			desired = e.region
			w.setDesired(e.region)
		case "down":
			w.down[e.region] = w.now
		case "up":
			delete(w.down, e.region)
		case "late":
			late[e.region] = map[string]FileView{}
			for k := range w.files {
				late[e.region][k] = w.files[k][e.region]
			}
		case "ontime":
			delete(late, e.region)
		}
	}
	for range 250 {
		tick()
	}
	if bad = writersIn(w, g, desired); len(bad) > 0 {
		res := Plan(g, s.rec, w.view(), p)
		bad = append(bad, fmt.Sprintf("%s: %s", res.Outcome, res.Message), commitsString(w.commits))
	}
	n.untokened = len(w.untokened)
	return bad, n
}

// orders runs each order and fails with the first that ends without its writer.
func orders(t *testing.T, all []order) {
	t.Helper()
	bad, first := 0, ""
	var sum seen
	for _, o := range all {
		x, n := o.run(t)
		sum.beside, sum.untokened, sum.two = sum.beside+n.beside, sum.untokened+n.untokened, sum.two+n.two
		if len(x) > 0 {
			if bad++; first == "" {
				first = o.String() + "\n" + strings.Join(x, "\n")
			}
		}
	}
	t.Logf("%d of %d orders end without the writer; not judged: %d commits beside a running primary, %d promotions without the token, %d ticks with two writers",
		bad, len(all), sum.beside, sum.untokened, sum.two)
	if bad > 0 {
		t.Error(first)
	}
}

// b holds the demotion token of an earlier move. The writer's region a is lost,
// the move away from it commits the promotion of wp in b, and Flux in b applies
// it some ticks later. Meanwhile a is back and the group goes home, or a person
// sends it on to c. wp is promoted in b first, as the loss move would have done:
// before, the planner took the file for the promotion, read b's old token and
// the group ended without a writer.
func TestReplaced_ALossPromotionNotAppliedYet(t *testing.T) {
	for _, tc := range []struct {
		regions []string
		plain   bool
		to      string
	}{{[]string{"a", "b"}, true, "a"}, {[]string{"a", "b"}, false, "a"}, {[]string{"a", "b", "c"}, true, "c"}, {[]string{"a", "b", "c"}, false, "c"}} {
		t.Run(fmt.Sprintf("%v without the peer rule %t, to %s", tc.regions, tc.plain, tc.to), func(t *testing.T) {
			var all []order
			for n := 12; n <= 24; n++ {
				for lateFrom := 8; lateFrom <= n; lateFrom++ {
					for lateFor := 1; lateFor <= 12; lateFor++ {
						all = append(all, order{regions: tc.regions, plain: tc.plain, moved: true, evs: []event{
							{2, "down", "a"}, {2 + lateFrom, "late", "b"}, {2 + n, "up", "a"}, {2 + n, "desire", tc.to}, {3 + n + lateFor, "ontime", "b"}}})
					}
				}
			}
			orders(t, all)
		})
	}
}

// The group moves from a to c, and c is lost; the move away from it commits the
// promotions in a, where Flux is late. c is back, so the group turns to c by
// itself, and before a has promoted a person sends it to b. The members that a
// is to promote first stay so through both replacements: before, the second
// forgot them, read a's old demotion token and the group ended without a writer.
func TestReplaced_ReplacedTwiceBeforeItPromotes(t *testing.T) {
	for _, plain := range []bool{true, false} {
		t.Run(fmt.Sprintf("without the peer rule %t", plain), func(t *testing.T) {
			var all []order
			for back := 36; back <= 50; back += 2 {
				for to := back + 1; to <= back+16; to++ {
					for on := to + 1; on <= to+8; on += 2 {
						all = append(all, order{regions: []string{"a", "b", "c"}, plain: plain, evs: []event{
							{1, "desire", "c"}, {16, "late", "a"}, {20, "down", "c"}, {back, "up", "c"}, {to, "desire", "b"}, {on, "ontime", "a"}}})
					}
				}
			}
			orders(t, all)
		})
	}
}

// The writer's region a is lost, and the move away from it has named b in a's
// files and promoted nothing. a is back and a person sends the group to c. The
// move to c starts from a and demotes there: a is not promoted again first, as
// a member that the loss move had left unpromoted in b would be.
func TestReplaced_ALossMoveIsLeftFromItsLostRegion(t *testing.T) {
	w, g := groupOf(t, false, "a", "a", "b", "c")
	p := policy
	p.AutoPromoteOnRegionLoss = true
	s := &gapRun{}
	w.down["a"] = w.now
	for i := 0; i < 40 && len(w.commits) < 2; i++ {
		s.ticks(w, g, p, 1)
	}
	if got := commitsString(w.commits); got != "wp@a:b db@a:b" || !s.rec.LossMode {
		t.Fatalf("setup: %s %+v", got, s.rec)
	}
	delete(w.down, "a")
	w.setDesired("c")
	s.ticks(w, g, p, 300)
	res := Plan(g, s.rec, w.view(), p)
	if bad := writersIn(w, g, "c"); len(bad) > 0 || res.Outcome != OutcomeConverged || len(w.untokened) > 0 ||
		!strings.HasPrefix(commitsString(w.commits[2:]), "wp@a:c db@a:c ") {
		t.Errorf("%v %v; %s: %s; %s", bad, w.untokened, res.Outcome, res.Message, commitsString(w.commits))
	}
}

// A member without a file in the region a move starts from is not promoted
// there first: the record of the move says nothing is to be done for it.
func TestReplaced_AMemberWithoutAFileIsNotPromotedFirst(t *testing.T) {
	members := []Member{wp("a", "b"), db("a", "b")}
	w := newWorld(t, []string{"a", "b"}, members, "a")
	gs, _ := Groups(members)
	w.files[members[0].Key()]["a"] = FileView{}
	w.setDesired("b")
	// A move away from the lost region b, which promoted db in a.
	old := &Record{ID: "b-to-a-1", From: "b", To: "a", StartedAt: ts(w.now), Outcome: OutcomeTransitioning, LossMode: true,
		Activity: []Activity{{ID: (step{PhaseDataPrimary, members[1]}).id(), State: StateSucceeded}}}
	res := Plan(gs[0], old, w.view(), policy)
	if res.Record == nil || res.Record.From != "a" || res.Record.To != "b" || len(res.Record.Demotions) != 0 {
		t.Fatalf("%s: %s; %+v", res.Outcome, res.Message, res.Record)
	}
}

// A planned move is to promote db in a first, and a is lost before that. Its
// file names the new primary, the move goes on as the loss of a, and its record
// no longer says that db is promoted in a first.
func TestReplaced_ALostRegionIsNotPromotedFirst(t *testing.T) {
	m := db("a", "b")
	w := newWorld(t, []string{"a", "b"}, []Member{m}, "a")
	gs, _ := Groups([]Member{m})
	w.setDesired("b")
	w.down["a"] = w.now.Add(-10 * time.Minute)
	rec := &Record{ID: "a-to-b-1", From: "a", To: "b", StartedAt: ts(w.now), Outcome: OutcomeTransitioning,
		Demotions: map[string]Demotion{m.Key(): {Restoring: true}}}
	p := policy
	p.AutoPromoteOnRegionLoss = true
	res := Plan(gs[0], rec, w.view(), p)
	want := Commit{Member: m.Key(), App: m.App, Region: "a", Fields: regionfile.TransitionFields{Primary: "b"}}
	if res.Commit == nil || commitsString([]Commit{*res.Commit}) != commitsString([]Commit{want}) || !res.Record.LossMode ||
		res.Record.Demotions[m.Key()].Restoring {
		t.Fatalf("%+v %s: %s; %+v", res.Commit, res.Outcome, res.Message, res.Record)
	}
}
