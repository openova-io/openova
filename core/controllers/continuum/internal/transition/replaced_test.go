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
	return groupWith(t, plain, begin, []Member{wp(regions...), db(regions...)}, regions...)
}

func groupWith(t *testing.T, plain bool, begin string, members []Member, regions ...string) (*world, Group) {
	t.Helper()
	gs, errs := Groups(members)
	if len(errs) > 0 || len(gs) != 1 {
		t.Fatal(gs, errs)
	}
	w := newWorld(t, regions, members, begin)
	for _, m := range members {
		for _, r := range regions {
			w.live[m.Key()][r].DB.PeerRule = !plain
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
	if bad := writersIn(w, g, "a"); len(bad) > 0 || res.Outcome != OutcomeConverged || len(w.untokened) > 0 {
		t.Errorf("%v %v; %s: %s; %s", bad, w.untokened, res.Outcome, res.Message, commitsString(w.commits))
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
	// wp was never promoted in c: b gets the token of its demotion in a.
	if bad := writersIn(w, g, "b"); len(bad) > 0 || res.Outcome != OutcomeConverged || len(w.untokened) > 0 {
		t.Errorf("%v %v; %s: %s; %s", bad, w.untokened, res.Outcome, res.Message, commitsString(w.commits))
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
// ontime (it applies the newest again), unwell (one instance of every Cluster
// in region is gone for good), interrupt (the next demotion there is).
type event struct {
	at     int
	kind   string
	region string
}

// order is one sequence of events for a group of two databases whose writer
// is in a; moved: it moved there from b before; three: a third database depends
// on wp; reboot: each region reports its reboot agent, and holds it for the move
// one tick after it answers and a move wants it held.
type order struct {
	regions []string
	plain   bool
	moved   bool
	three   bool
	reboot  bool
	evs     []event
}

func (o order) String() string {
	var b strings.Builder
	fmt.Fprintf(&b, "%v plain=%t moved=%t three=%t reboot=%t", o.regions, o.plain, o.moved, o.three, o.reboot)
	for _, e := range o.evs {
		fmt.Fprintf(&b, " %d:%s-%s", e.at, e.kind, e.region)
	}
	return b.String()
}

// seen counts what an order does.
type seen struct {
	// unsafe: commits of a promotion beside a primary that answers, or without
	// the token of a last writer that answered less than RegionLoss ago. They are
	// judged.
	unsafe int
	// silent: promotions committed without a token while the region of the last
	// writer had been silent for longer than that. two: ticks after which two regions that answer run a
	// primary of one member: nothing fences the database of a region that comes
	// back until its Flux applies the files. Neither is judged.
	silent, two int
}

// run plays the order with automatic promotion on the loss of a region. It says
// which member does not end with exactly one writer, in the region named last;
// which one lost the writes of another region (that writer was never demoted
// after the other one wrote); and which promotion was committed beside a running
// primary, or without the token of a last writer that is not lost by then.
func (o order) run(t *testing.T) (bad []string, n seen) {
	begin := "a"
	if o.moved {
		begin = "b"
	}
	members := []Member{wp(o.regions...), db(o.regions...)}
	if o.three {
		members = append(members, Member{Name: "dr-crm", Namespace: "acme", App: "crm", Stateful: true, Regions: o.regions, DependsOn: []string{"dr-wp"}})
	}
	w, g := groupWith(t, o.plain, begin, members, o.regions...)
	p := policy
	p.AutoPromoteOnRegionLoss = true
	s := &gapRun{}
	holds := func(outcome string) {
		for _, r := range o.regions {
			if !o.reboot || !w.down[r].IsZero() {
				continue
			}
			w.reboot[r] = &RebootStatus{Agent: true, Holdable: true}
			if h := HoldOf(outcome, s.rec, r, DefaultRebootWait, w.now); h != nil && h.Held {
				w.reboot[r] = held("continuum-" + r)
			}
		}
	}
	w.setDesired("a")
	if o.moved {
		s.ticks(w, g, p, 60)
	}
	w.collect = true
	late := map[string]map[string]FileView{}
	desired := "a"
	tick := func() {
		v := w.view()
		res := Plan(g, s.rec, v, p)
		if res.Record != nil {
			s.rec = res.Record
		}
		holds(res.Outcome)
		s.gaps, s.promotions, _ = NextGaps(s.gaps, s.promotions, g, s.rec, v, res.Commit)
		if c := res.Commit; c != nil {
			promotes := c.Fields.Primary == c.Region && w.files[c.Member][c.Region].Fields.Primary != c.Region
			w.commit(*c)
			if promotes && w.silent[c.Member] {
				n.silent++
			}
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
		for _, rs := range w.live {
			writers := 0
			for r, ms := range rs {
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
		case "unwell":
			unhealthy(w, e.region)
		case "interrupt":
			w.interrupt[e.region] = 1
		}
	}
	for range 250 {
		tick()
	}
	n.unsafe = len(w.unsafe)
	bad = append(append(bad, w.unsafe...), writersIn(w, g, desired)...)
	for _, m := range g.Members {
		if w.stale[m.Key()][desired] {
			bad = append(bad, fmt.Sprintf("%s writes in %s, which was never demoted: the writes of the other region are lost", m.App, desired))
		}
	}
	if len(bad) > 0 {
		res := Plan(g, s.rec, w.view(), p)
		bad = append(bad, fmt.Sprintf("%s: %s", res.Outcome, res.Message), commitsString(w.commits))
	}
	return bad, n
}

// orders runs each order and fails with the first that is not as run wants it.
func orders(t *testing.T, all []order) {
	t.Helper()
	bad, first := 0, ""
	var sum seen
	for _, o := range all {
		x, n := o.run(t)
		sum.unsafe, sum.silent, sum.two = sum.unsafe+n.unsafe, sum.silent+n.silent, sum.two+n.two
		if len(x) > 0 {
			if bad++; first == "" {
				first = o.String() + "\n" + strings.Join(x, "\n")
			}
		}
	}
	t.Logf("%d of %d orders fail; %d promotions beside a primary that answers; not judged: %d promotions while the last writer was lost, %d ticks with two writers",
		bad, len(all), sum.unsafe, sum.silent, sum.two)
	if bad > 0 {
		t.Error(first)
	}
}

// some is every nth order of a grid, and all of them in the long run. n and the
// steps of the innermost loop have no common factor, so each value of each loop
// is still among them.
func some(all []order, n int) []order {
	if long {
		return all
	}
	var part []order
	for i := 0; i < len(all); i += n {
		part = append(part, all[i])
	}
	return part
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
			t.Parallel()
			var all []order
			for n := 12; n <= 24; n++ {
				for lateFrom := 8; lateFrom <= n; lateFrom++ {
					for lateFor := 1; lateFor <= 12; lateFor++ {
						all = append(all, order{regions: tc.regions, plain: tc.plain, moved: true, evs: []event{
							{2, "down", "a"}, {2 + lateFrom, "late", "b"}, {2 + n, "up", "a"}, {2 + n, "desire", tc.to}, {3 + n + lateFor, "ontime", "b"}}})
					}
				}
			}
			orders(t, some(all, 5))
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
			t.Parallel()
			var all []order
			for back := 36; back <= 50; back += 2 {
				for to := back + 1; to <= back+16; to++ {
					for on := to + 1; on <= to+8; on += 2 {
						all = append(all, order{regions: []string{"a", "b", "c"}, plain: plain, evs: []event{
							{1, "desire", "c"}, {16, "late", "a"}, {20, "down", "c"}, {back, "up", "c"}, {to, "desire", "b"}, {on, "ontime", "a"}}})
					}
				}
			}
			orders(t, some(all, 3))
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

// The group leaves b, where one instance is gone for good, and is called back
// there some ticks later. The databases that were already demoted are promoted in
// b again one after the other, also where the Cluster is not Ready: before, the
// first one was waited for without end and the second had no writer.
func TestReplaced_CalledBackIntoARegionThatIsNotReady(t *testing.T) {
	var all []order
	for _, plain := range []bool{true, false} {
		for after := 1; after <= 12; after++ {
			all = append(all, order{regions: []string{"a", "b"}, plain: plain, evs: []event{
				{1, "desire", "b"}, {60, "unwell", "b"}, {61, "desire", "a"}, {61 + after, "desire", "b"}}})
		}
	}
	orders(t, all)
}

// The same region, and one demotion there is interrupted: it is issued again
// although the Cluster is not Ready, whether the move goes on or is called back.
func TestReplaced_ADemotionIsInterruptedInARegionThatIsNotReady(t *testing.T) {
	var all []order
	for _, plain := range []bool{true, false} {
		evs := []event{{1, "desire", "b"}, {60, "unwell", "b"}, {61, "interrupt", "b"}, {61, "desire", "a"}}
		all = append(all, order{regions: []string{"a", "b"}, plain: plain, evs: evs})
		for _, back := range []int{65, 80, 100, 150} {
			all = append(all, order{regions: []string{"a", "b"}, plain: plain, evs: append(evs[:len(evs):len(evs)], event{back, "desire", "b"})})
		}
	}
	orders(t, all)
}

// The writer's region a is lost and b takes over. a is back, still runs its
// primary, and its Flux applies the files some ticks later; the group goes home.
// b is demoted only when a has been: before, a recorded the token of b's demotion
// without ever following b, and what b had written was lost.
func TestReplaced_TheReturnedRegionIsDemotedFirst(t *testing.T) {
	for _, plain := range []bool{true, false} {
		t.Run(fmt.Sprintf("without the peer rule %t", plain), func(t *testing.T) {
			t.Parallel()
			var all []order
			for _, up := range []int{16, 18, 20, 60} {
				for _, lateFor := range []int{1, 2, 3, 4, 5, 6, 8, 12, 20, 60} {
					all = append(all, order{regions: []string{"a", "b"}, plain: plain, evs: []event{
						{2, "down", "a"}, {2, "late", "a"}, {up, "up", "a"}, {up + lateFor, "ontime", "a"}}})
				}
			}
			orders(t, all)
		})
	}
}

// The same with Flux late in b as well, so that b promotes a member for the move
// that was replaced and is demoted right after it, while a may run its primary
// still.
func TestReplaced_FluxIsLateInBothRegions(t *testing.T) {
	for _, plain := range []bool{true, false} {
		for _, moved := range []bool{true, false} {
			t.Run(fmt.Sprintf("without the peer rule %t, moved before %t", plain, moved), func(t *testing.T) {
				t.Parallel()
				var all []order
				for up := 14; up <= 26; up += 2 {
					for lateFrom := 8; lateFrom < up; lateFrom += 2 {
						for _, b := range []int{1, 3, 6, 9} {
							for _, a := range []int{1, 4, 7, 13, 25} {
								on := []event{{2 + up + b, "ontime", "b"}, {2 + up + a, "ontime", "a"}}
								if a < b {
									on[0], on[1] = on[1], on[0]
								}
								all = append(all, order{regions: []string{"a", "b"}, plain: plain, moved: moved, evs: append([]event{
									{2, "down", "a"}, {2, "late", "a"}, {2 + lateFrom, "late", "b"}, {2 + up, "up", "a"}}, on...)})
							}
						}
					}
				}
				orders(t, some(all, 3))
			})
		}
	}
}

// a is back and still runs its primary, and a person sends the group from b to
// c: c is named the primary only when a runs none.
func TestReplaced_SentOnToAThirdRegion(t *testing.T) {
	for _, plain := range []bool{true, false} {
		t.Run(fmt.Sprintf("without the peer rule %t", plain), func(t *testing.T) {
			t.Parallel()
			var all []order
			for up := 14; up <= 60; up += 4 {
				for on := 1; on <= 15; on += 2 {
					all = append(all, order{regions: []string{"a", "b", "c"}, plain: plain, evs: []event{
						{2, "down", "a"}, {2, "late", "a"}, {up, "up", "a"}, {up, "desire", "c"}, {up + on, "ontime", "a"}}})
				}
			}
			orders(t, all)
		})
	}
}

// b writes after the loss of a, and the group is sent to c while a is silent. a is
// back, still runs its primary and its Flux is late, and the group is sent home
// before c has promoted. b's file names c by then, not b: it names a only when a
// has been demoted, as it would from b itself. Before, a was given the token of
// b's demotion while it ran its own primary, and what b had written was lost.
func TestReplaced_SentToAThirdRegionThenHome(t *testing.T) {
	for _, plain := range []bool{true, false} {
		t.Run(fmt.Sprintf("without the peer rule %t", plain), func(t *testing.T) {
			t.Parallel()
			var all []order
			for back := 61; back <= 68; back++ {
				for on := 1; on <= 10; on += 3 {
					all = append(all, order{regions: []string{"a", "b", "c"}, plain: plain, evs: []event{
						{2, "down", "a"}, {2, "late", "a"}, {60, "desire", "c"}, {back, "up", "a"}, {back, "desire", "a"}, {back + on, "ontime", "a"}}})
				}
			}
			orders(t, all)
		})
	}
}

// What the region of the new primary has to show before the writer is demoted:
// neither its spec nor an instance is a primary. A region that does not answer or
// reports no instance yet shows nothing, and the writer goes on.
func TestReplaced_TheDemotionOfTheTargetIsReadBack(t *testing.T) {
	for _, tc := range []struct {
		name  string
		set   func(w *world, target *DBStatus)
		moves bool
	}{
		{"a replica", func(*world, *DBStatus) {}, true},
		{"an instance runs as a primary", func(_ *world, d *DBStatus) { d.RunningPrimary = True }, false},
		{"its spec names it, and no instance runs as one yet", func(_ *world, d *DBStatus) { d.Primary = true }, false},
		{"no instance is reported", func(_ *world, d *DBStatus) { d.RunningPrimary = Unknown }, false},
		{"it does not answer", func(w *world, _ *DBStatus) { w.down["b"] = w.now }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := db("a", "b")
			w := newWorld(t, []string{"a", "b"}, []Member{m}, "a")
			gs, _ := Groups([]Member{m})
			tc.set(w, &w.live[m.Key()]["b"].DB)
			w.setDesired("b")
			res := Plan(gs[0], nil, w.view(), policy)
			if (res.Commit != nil) != tc.moves || res.Outcome != OutcomeTransitioning {
				t.Errorf("%+v; %s: %s", res.Commit, res.Outcome, res.Message)
			}
		})
	}
}

// The same for a member that is promoted in b first and demoted right after it: b
// runs its primary now, and a, which is to get the token, still runs one too.
func TestReplaced_APromotedFirstMemberWaitsForTheDemotionOfTheTarget(t *testing.T) {
	m := db("a", "b")
	w := newWorld(t, []string{"a", "b"}, []Member{m}, "b")
	gs, _ := Groups([]Member{m})
	w.setDesired("a")
	rec := &Record{ID: "b-to-a-1", From: "b", To: "a", StartedAt: ts(w.now), Outcome: OutcomeTransitioning,
		Demotions: map[string]Demotion{m.Key(): {Restoring: true}}}
	a := &w.live[m.Key()]["a"].DB
	a.Primary, a.RunningPrimary = true, True
	res := Plan(gs[0], rec, w.view(), policy)
	if res.Commit != nil || !res.Record.Demotions[m.Key()].Restoring {
		t.Fatalf("%+v %s: %s", res.Commit, res.Outcome, res.Message)
	}
	a.Primary, a.RunningPrimary = false, False
	res = Plan(gs[0], res.Record, w.view(), policy)
	if res.Commit == nil || res.Commit.Region != "b" || res.Commit.Fields.Primary != "a" {
		t.Fatalf("%+v %s: %s", res.Commit, res.Outcome, res.Message)
	}
}
