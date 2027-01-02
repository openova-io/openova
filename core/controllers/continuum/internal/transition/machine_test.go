package transition

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/openova-io/openova/core/controllers/pkg/regionfile"
)

// world is a fake Git + fake region set: region files, and per (member,
// region) the LIVE state Flux + CNPG produce from those files. apply()
// simulates the native operators: Flux applies the file; a CNPG member whose
// file stops naming it primary demotes and publishes a token; a member named
// primary promotes only with the token of the newest demotion (or with none
// — the region-loss path). As with CloudNativePG 1.29 each demotion publishes a
// token of its own, which stays in the Cluster's status until that Cluster is
// primary again; nothing refuses a promotion beside another region's primary; and
// a running primary that is given a token records it and goes on as it is.
type world struct {
	t        *testing.T
	now      time.Time
	regions  []string
	down     map[string]time.Time // region → since
	files    map[string]map[string]FileView
	live     map[string]map[string]*MemberStatus
	commits  []Commit
	stateful map[string]bool
	// interrupt: region → how many of its next demotions are interrupted (the
	// instance restarts while CNPG applies the demotion and comes back as a
	// standby without a token).
	interrupt map[string]int
	// writer: member → the region that wrote last; newest: member → the token of
	// that region's demotion ("" = it published none); demotions counts them.
	writer    map[string]string
	newest    map[string]string
	demotions int
	// untokened: promotions without the token of the last writer, whose region
	// was up.
	untokened []string
	// unsafe: commits that name a region the primary while another region that
	// answers runs one, or without the token of the last writer although its
	// region answers or has not been silent for the whole of RegionLoss by now.
	// Each fails the test at once, unless collect is set.
	unsafe  []string
	collect bool
	// silent: member → its last promotion was committed without a token while
	// the region of the last writer did not answer. That region may be back when
	// Flux applies the commit: nothing in Git can take it back by then.
	silent map[string]bool
	// named: member → the region that was last named its primary. While it does
	// not answer nobody can tell whether it promoted, so it counts as the last
	// writer.
	named map[string]string
	// stale: member → regions that run a primary while another region was the
	// last to be promoted, and have not been demoted since. Such a region follows
	// nobody: were it the writer in the end, the other one's writes are lost.
	stale map[string]map[string]bool
	// reboot: region → its reboot agent report (nil = not reported).
	reboot map[string]*RebootStatus
	// standby: writer region → what its primary reports of the peer (nil = the
	// truth: a replica of it in a region that is up streams).
	standby map[string]*StandbyStream
	members map[string]Member
	clocks  map[string]map[string]StandbyClock
}

func newWorld(t *testing.T, regions []string, members []Member, primary string) *world {
	w := &world{t: t, now: time.Date(2026, 11, 8, 10, 0, 0, 0, time.UTC), regions: regions,
		down: map[string]time.Time{}, silent: map[string]bool{}, named: map[string]string{}, stale: map[string]map[string]bool{}, files: map[string]map[string]FileView{},
		live: map[string]map[string]*MemberStatus{}, stateful: map[string]bool{},
		interrupt: map[string]int{}, writer: map[string]string{}, newest: map[string]string{}, reboot: map[string]*RebootStatus{},
		standby: map[string]*StandbyStream{}, members: map[string]Member{}, clocks: map[string]map[string]StandbyClock{}}
	for _, m := range members {
		// The writer's standby has followed for a while when a test begins.
		since := w.now.Add(-StandbyHold)
		w.members[m.Key()], w.clocks[m.Key()] = m, map[string]StandbyClock{primary: {CaughtUpSince: since, StreamsSince: since}}
		w.stateful[m.Key()], w.writer[m.Key()] = m.Stateful, primary
		w.stale[m.Key()] = map[string]bool{}
		w.files[m.Key()] = map[string]FileView{}
		w.live[m.Key()] = map[string]*MemberStatus{}
		for _, r := range m.Regions {
			w.files[m.Key()][r] = FileView{Exists: true, Desired: primary, Fields: regionfile.TransitionFields{Primary: primary}}
			ms := &MemberStatus{Observed: true, AppliedPrimary: primary, ReleaseReady: true, Serving: Unknown}
			if m.Stateful {
				ms.DB = DBStatus{Found: true, Cluster: m.App + "-db-" + r, Primary: r == primary, Ready: true,
					RunningPrimary: map[bool]Tri{true: True, false: False}[r == primary], Phase: "Cluster in healthy state"}
			}
			w.live[m.Key()][r] = ms
		}
	}
	return w
}

func (w *world) setDesired(d string) {
	for k, rf := range w.files {
		for r, f := range rf {
			f.Desired = d
			w.files[k][r] = f
		}
	}
}

func (w *world) view() View {
	v := View{Now: w.now, Files: map[string]map[string]FileView{}, Regions: map[string]RegionView{}}
	for k, rf := range w.files {
		v.Files[k] = map[string]FileView{}
		for r, f := range rf {
			v.Files[k][r] = f
		}
	}
	for _, r := range w.regions {
		rv := RegionView{Reachable: true, LastSeen: w.now, Members: map[string]MemberStatus{}, Reboot: w.reboot[r]}
		if since, ok := w.down[r]; ok {
			rv = RegionView{Reachable: false, LastSeen: since}
		} else {
			for k := range w.live {
				if ms := w.live[k][r]; ms != nil {
					rv.Members[k] = *ms
					if ms.DB.Primary {
						ms := rv.Members[k]
						ms.DB.Standby = w.reading(k, r)
						rv.Members[k] = ms
					}
				}
			}
		}
		v.Regions[r] = rv
	}
	v.Standbys = w.clocks
	for k, m := range w.members {
		for _, r := range m.Regions {
			w.clocks[k][r] = ClockOf(w.clocks[k][r], m, r, v)
		}
	}
	return v
}

// reading is what the primary in region r reports of its standby.
// Only a chart that declares the rule is read.
func (w *world) reading(k, r string) *StandbyStream {
	if !w.live[k][r].DB.PeerRule {
		return nil
	}
	pinned := w.files[k][r].Fields.PeerStandby
	if s := w.standby[r]; s != nil {
		s := *s
		s.Pinned = pinned
		return &s
	}
	sr := standbyRegion(w.members[k], r)
	if sr == "" {
		return nil
	}
	s := &StandbyStream{Peer: "db-" + sr, Streams: False, Pinned: pinned}
	if _, isDown := w.down[sr]; !isDown && w.live[k][sr].DB.Found && !w.live[k][sr].DB.Primary {
		s.Streams = True
	}
	return s
}

func (w *world) commit(c Commit) {
	// The machine must never promote a region while a reachable peer is
	// still a writable CNPG primary: assert the token discipline at commit.
	f := w.files[c.Member][c.Region]
	if w.stateful[c.Member] && c.Fields.Primary == c.Region && f.Fields.Primary != c.Region {
		for r, ms := range w.live[c.Member] {
			if r != c.Region && w.down[r].IsZero() && ms.DB.Primary {
				w.unsafe = append(w.unsafe, fmt.Sprintf("%s: %s is named the primary while %s runs one", c.App, c.Region, r))
			}
		}
		last := w.writer[c.Member]
		if n := w.named[c.Member]; n != "" && n != c.Region && !w.down[n].IsZero() {
			last = n
		}
		w.named[c.Member] = c.Region
		untokened := c.Fields.PromotionToken == "" && last != c.Region
		since := w.down[last]
		lost := !since.IsZero() && w.now.Sub(since) > policy.RegionLoss
		w.silent[c.Member] = untokened && lost
		if w.silent[c.Member] && w.down[c.Region].IsZero() && w.live[c.Member][c.Region].DB.Primary {
			// Its Flux is late and it runs a primary still: it writes on.
			w.writer[c.Member], w.newest[c.Member] = c.Region, ""
			delete(w.stale[c.Member], c.Region)
		}
		switch {
		case !untokened || lost:
		case since.IsZero():
			w.unsafe = append(w.unsafe, fmt.Sprintf("%s: %s is named the primary without the token of %s, which answers", c.App, c.Region, last))
		default:
			w.unsafe = append(w.unsafe, fmt.Sprintf("%s: %s is named the primary without the token of %s, silent for only %s", c.App, c.Region, last, w.now.Sub(since)))
		}
		if len(w.unsafe) > 0 && !w.collect {
			w.t.Fatal(w.unsafe, commitsString(append(w.commits, c)))
		}
	}
	f.Fields = c.Fields
	w.files[c.Member][c.Region] = f
	w.commits = append(w.commits, c)
}

// apply runs Flux + CNPG in every reachable region.
func (w *world) apply() {
	for _, k := range slices.Sorted(maps.Keys(w.live)) {
		rs := w.live[k]
		for _, r := range slices.Sorted(maps.Keys(rs)) {
			ms := rs[r]
			if _, isDown := w.down[r]; isDown {
				continue
			}
			f := w.files[k][r]
			ms.AppliedPrimary = f.Fields.Primary
			if !w.stateful[k] {
				continue
			}
			wantPrimary := f.Fields.Primary == r
			switch {
			case ms.DB.Primary && !wantPrimary:
				ms.DB.Primary, ms.DB.RunningPrimary = false, False
				delete(w.stale[k], r)
				token := ""
				if w.interrupt[r] > 0 {
					w.interrupt[r]-- // demoted at start-up: no token
				} else {
					w.demotions++
					token = fmt.Sprintf("tok-%s-%d", r, w.demotions)
					ms.DB.DemotionToken = token
				}
				if w.writer[k] == r {
					w.newest[k] = token
				}
			case !ms.DB.Primary && wantPrimary:
				tok := f.Fields.PromotionToken
				if tok != "" && tok != w.newest[k] {
					continue // older than what this standby holds: refused for good
				}
				if last := w.writer[k]; tok == "" && last != r && w.down[last].IsZero() && !w.silent[k] {
					w.untokened = append(w.untokened, fmt.Sprintf("%s in %s without the token of %s", k, r, last))
				}
				w.writer[k], w.newest[k] = r, ""
				ms.DB.Primary, ms.DB.RunningPrimary = true, True
				ms.DB.LastPromotionToken = tok
				ms.DB.DemotionToken = ""
			case ms.DB.Primary && f.Fields.PromotionToken != "":
				ms.DB.LastPromotionToken = f.Fields.PromotionToken
			}
		}
		for r, ms := range rs {
			if w.stateful[k] && ms.DB.Primary && r != w.writer[k] && rs[w.writer[k]].DB.Primary {
				w.stale[k][r] = true
			}
		}
	}
}

// run drives Plan until it stops committing and is no longer Transitioning,
// or maxTicks passes. Returns the last result.
func (w *world) run(g Group, rec *Record, p Policy, maxTicks int) (Result, *Record) {
	var res Result
	for i := 0; i < maxTicks; i++ {
		res = Plan(g, rec, w.view(), p)
		if res.Record != nil {
			rec = res.Record
		}
		if res.Commit != nil {
			w.commit(*res.Commit)
		}
		w.apply()
		w.now = w.now.Add(10 * time.Second)
		if res.Commit == nil && res.Outcome != OutcomeTransitioning {
			return res, rec
		}
	}
	return res, rec
}

// Here the commits reach a surviving region also when any one is lost.
var policy = Policy{RegionLoss: 2 * time.Minute, PhaseTimeout: 5 * time.Minute, GitRegion: "git"}

func wp(regions ...string) Member {
	return Member{Name: "dr-wp", Namespace: "acme", App: "wp", Stateful: true, Regions: regions, DependsOn: []string{"dr-db"}}
}

func db(regions ...string) Member {
	return Member{Name: "dr-db", Namespace: "acme", App: "db", Stateful: true, Regions: regions}
}

func commitsString(cs []Commit) string {
	parts := make([]string, 0, len(cs))
	for _, c := range cs {
		s := fmt.Sprintf("%s@%s:%s", c.App, c.Region, c.Fields.Primary)
		if c.Fields.PromotionToken != "" {
			s += "+" + c.Fields.PromotionToken
		}
		parts = append(parts, s)
	}
	return strings.Join(parts, " ")
}

func TestPlannedMove_SingleStatefulMember_ThreeCommitProtocol(t *testing.T) {
	m := Member{Name: "dr-wp", Namespace: "acme", App: "wp", Stateful: true, Regions: []string{"a", "b", "c"}}
	w := newWorld(t, []string{"a", "b", "c"}, []Member{m}, "a")
	groups, errs := Groups([]Member{m})
	if len(errs) > 0 || len(groups) != 1 {
		t.Fatalf("groups: %v %v", groups, errs)
	}
	// Steady state: converged, nothing committed, no record.
	if res := Plan(groups[0], nil, w.view(), policy); res.Outcome != OutcomeConverged || res.Commit != nil || res.Record != nil {
		t.Fatalf("steady state: %+v", res)
	}
	w.setDesired("b")
	res, rec := w.run(groups[0], nil, policy, 40)
	if res.Outcome != OutcomeConverged {
		t.Fatalf("outcome %s: %s", res.Outcome, res.Message)
	}
	if got, want := commitsString(w.commits), "wp@a:b wp@b:b+tok-a-1 wp@c:b"; got != want {
		t.Fatalf("commit order\n got %s\nwant %s", got, want)
	}
	for _, a := range rec.Activity {
		if a.State != StateSucceeded || a.StartedAt == "" || a.FinishedAt == "" {
			t.Fatalf("activity %+v not succeeded", a)
		}
	}
	if len(rec.Activity) != 4 {
		t.Fatalf("want one entry per phase, got %d", len(rec.Activity))
	}
	if !w.live["acme/wp"]["b"].DB.Primary || w.live["acme/wp"]["a"].DB.Primary {
		t.Fatal("CNPG primary did not move")
	}
	// Converged again on the next evaluation, no further commit.
	if res := Plan(groups[0], rec, w.view(), policy); res.Outcome != OutcomeConverged || res.Commit != nil {
		t.Fatalf("after: %+v", res)
	}
}

func TestPlannedMove_WaitsForDemotionTokenBeforePromoting(t *testing.T) {
	m := Member{Name: "dr-wp", Namespace: "acme", App: "wp", Stateful: true, Regions: []string{"a", "b"}}
	w := newWorld(t, []string{"a", "b"}, []Member{m}, "a")
	g, _ := Groups([]Member{m})
	w.setDesired("b")
	// Tick 1 commits the old primary's file.
	res := Plan(g[0], nil, w.view(), policy)
	if res.Commit == nil || res.Commit.Region != "a" {
		t.Fatalf("first commit must go to the old primary: %+v", res.Commit)
	}
	w.commit(*res.Commit)
	// Flux has NOT applied yet (no w.apply()): the machine must wait, not
	// commit the new primary.
	for i := 0; i < 5; i++ {
		w.now = w.now.Add(10 * time.Second)
		res = Plan(g[0], res.Record, w.view(), policy)
		if res.Commit != nil {
			t.Fatalf("committed %+v before the demotion token was observed", res.Commit)
		}
		if res.Outcome != OutcomeTransitioning || !strings.Contains(res.Message, "traffic-off") {
			t.Fatalf("want traffic-off wait, got %s: %s", res.Outcome, res.Message)
		}
	}
}

func TestGroupMove_TrafficTopDown_StateBottomUp(t *testing.T) {
	members := []Member{wp("a", "b"), db("a", "b")}
	w := newWorld(t, []string{"a", "b"}, members, "a")
	groups, errs := Groups(members)
	if len(errs) > 0 || len(groups) != 1 || len(groups[0].Members) != 2 {
		t.Fatalf("groups: %+v %v", groups, errs)
	}
	if groups[0].Members[0].App != "db" {
		t.Fatalf("bottom-up order must put the backing service first: %+v", groups[0].Members)
	}
	w.setDesired("b")
	res, rec := w.run(groups[0], nil, policy, 60)
	if res.Outcome != OutcomeConverged {
		t.Fatalf("outcome %s: %s", res.Outcome, res.Message)
	}
	if got, want := commitsString(w.commits), "wp@a:b db@a:b db@b:b+tok-a-2 wp@b:b+tok-a-1"; got != want {
		t.Fatalf("commit order\n got %s\nwant %s", got, want)
	}
	wantIDs := []string{"traffic-off-acme-wp", "traffic-off-acme-db", "data-primary-acme-db", "data-primary-acme-wp"}
	for i, id := range wantIDs {
		if rec.Activity[i].ID != id {
			t.Fatalf("activity[%d] = %s, want %s", i, rec.Activity[i].ID, id)
		}
	}
}

func TestGroupMembersDisagree_Blocked(t *testing.T) {
	members := []Member{wp("a", "b"), db("a", "b")}
	w := newWorld(t, []string{"a", "b"}, members, "a")
	g, _ := Groups(members)
	for r, f := range w.files["acme/wp"] {
		f.Desired = "b"
		w.files["acme/wp"][r] = f
	}
	res := Plan(g[0], nil, w.view(), policy)
	if res.Outcome != OutcomeBlocked || res.Commit != nil || !strings.Contains(res.Message, "different primaries") {
		t.Fatalf("want Blocked without commit, got %+v", res)
	}
}

func TestRegionLoss_PolicyOff_NeverPromotes(t *testing.T) {
	m := Member{Name: "dr-wp", Namespace: "acme", App: "wp", Stateful: true, Regions: []string{"a", "b"}}
	w := newWorld(t, []string{"a", "b"}, []Member{m}, "a")
	g, _ := Groups([]Member{m})
	w.down["a"] = w.now.Add(-10 * time.Minute)

	// Steady state with the primary region lost: reported, nothing committed.
	res := Plan(g[0], nil, w.view(), policy)
	if res.Outcome != OutcomeBlocked || res.Commit != nil || !strings.Contains(res.Message, "autoPromoteOnRegionLoss=false") {
		t.Fatalf("steady loss: %+v", res)
	}

	// Operator moves Primary to b: the old file is committed (Git desired
	// state for when a returns), the new primary is never committed without
	// a token, and the phase fails at its deadline.
	w.setDesired("b")
	res, rec := w.run(g[0], nil, policy, 60)
	if res.Outcome != OutcomeFailed {
		t.Fatalf("want Failed, got %s: %s", res.Outcome, res.Message)
	}
	for _, c := range w.commits {
		if c.Region == "b" {
			t.Fatalf("promoted b without a demotion token while autoPromoteOnRegionLoss=false: %+v", c)
		}
	}
	if rec.Activity[0].State != StateFailed {
		t.Fatalf("traffic-off must report failed: %+v", rec.Activity[0])
	}
}

func TestRegionLoss_PolicyOn_PromotesSurvivorWithoutToken(t *testing.T) {
	m := Member{Name: "dr-wp", Namespace: "acme", App: "wp", Stateful: true, Regions: []string{"a", "b"}}
	w := newWorld(t, []string{"a", "b"}, []Member{m}, "a")
	g, _ := Groups([]Member{m})
	w.down["a"] = w.now.Add(-10 * time.Minute)
	p := policy
	p.AutoPromoteOnRegionLoss = true
	res, rec := w.run(g[0], nil, p, 40)
	if res.Outcome != OutcomeConverged || !rec.LossMode || rec.To != "b" {
		t.Fatalf("want loss-mode convergence onto b: %s %s %+v", res.Outcome, res.Message, rec)
	}
	if got, want := commitsString(w.commits), "wp@a:b wp@b:b"; got != want {
		t.Fatalf("commits\n got %s\nwant %s", got, want)
	}
	// While a stays lost the loss move stands (the declared primary is a).
	if res := Plan(g[0], rec, w.view(), p); res.Commit != nil || res.Outcome != OutcomeConverged {
		t.Fatalf("loss move must stand while a is lost: %+v", res)
	}
	// a returns: the declared placement (a) is converged onto again,
	// starting with demoting b, once a's Flux has demoted a.
	delete(w.down, "a")
	res = Plan(g[0], rec, w.view(), p)
	if res.Commit != nil || res.Outcome != OutcomeTransitioning {
		t.Fatalf("b must not be demoted while a still runs its primary: %+v", res)
	}
	w.apply()
	res = Plan(g[0], res.Record, w.view(), p)
	if res.Commit == nil || res.Commit.Region != "b" || res.Commit.Fields.Primary != "a" {
		t.Fatalf("want planned move back starting at b: %+v", res)
	}
}

func TestGroups_CycleIsAnError(t *testing.T) {
	a := Member{Name: "x", Namespace: "n", App: "x", DependsOn: []string{"y"}}
	b := Member{Name: "y", Namespace: "n", App: "y", DependsOn: []string{"x"}}
	_, errs := Groups([]Member{a, b})
	if len(errs) != 1 || !strings.Contains(errs[0].Error(), "cycle") {
		t.Fatalf("want cycle error, got %v", errs)
	}
}

func TestGroups_UngovernedDependencyIgnored(t *testing.T) {
	a := Member{Name: "x", Namespace: "n", App: "x", DependsOn: []string{"not-governed"}}
	gs, errs := Groups([]Member{a})
	if len(errs) != 0 || len(gs) != 1 || len(gs[0].Members) != 1 {
		t.Fatalf("%+v %v", gs, errs)
	}
}

func TestStatelessMember_WaitsOnAppliedHelmRelease(t *testing.T) {
	m := Member{Name: "dr-web", Namespace: "acme", App: "web", Regions: []string{"a", "b"}}
	w := newWorld(t, []string{"a", "b"}, []Member{m}, "a")
	g, _ := Groups([]Member{m})
	w.setDesired("b")
	res, _ := w.run(g[0], nil, policy, 30)
	if res.Outcome != OutcomeConverged {
		t.Fatalf("%s: %s", res.Outcome, res.Message)
	}
	if got, want := commitsString(w.commits), "web@a:b web@b:b"; got != want {
		t.Fatalf("got %s want %s", got, want)
	}
}

// Every file named one primary when the last move finished. Files that
// disagree now are not explained by its record: its From is not the writer.
func TestFilesDisagreeAfterAFinishedMove_Blocked(t *testing.T) {
	m := db("a", "b")
	w := newWorld(t, []string{"a", "b"}, []Member{m}, "a")
	w.setDesired("b")
	w.commit(Commit{Member: m.Key(), App: m.App, Region: "a", Fields: regionfile.TransitionFields{Primary: "b"}})
	last := &Record{ID: "b-to-a-1", From: "b", To: "a", Outcome: OutcomeConverged}
	res := Plan(Group{ID: "g", Members: []Member{m}}, last, w.view(), policy)
	if res.Outcome != OutcomeBlocked || res.Commit != nil || res.Record != last || !strings.Contains(res.Message, "name it in every region file") {
		t.Fatalf("want Blocked, nothing committed and what to do, got %+v", res)
	}
}

// The first step of the recorded move is done, but a file names its own region
// again. When the files agree the move starts anew from there; when they do not,
// nothing is committed and the message says what ends it.
func TestAnOutdatedRecordIsNotFollowed(t *testing.T) {
	m := db("a", "b", "c")
	for name, tc := range map[string]struct{ a, b, c, outcome string }{
		"the files agree":                        {"a", "a", "a", OutcomeTransitioning},
		"both name themselves":                   {"a", "b", "a", OutcomeBlocked},
		"a third region names itself":            {"b", "a", "c", OutcomeBlocked},
		"the old primary's file names the third": {"c", "a", "a", OutcomeBlocked},
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t, []string{"a", "b", "c"}, []Member{m}, "a")
			w.setDesired("b")
			for r, p := range map[string]string{"a": tc.a, "b": tc.b, "c": tc.c} {
				f := w.files[m.Key()][r]
				f.Fields.Primary = p
				w.files[m.Key()][r] = f
			}
			old := &Record{ID: "a-to-b-1", From: "a", To: "b", Outcome: OutcomeTransitioning, Tokens: map[string]string{m.Key(): "old"},
				Activity: []Activity{{ID: step{PhaseTrafficOff, m}.id(), Phase: PhaseTrafficOff, State: StateSucceeded}}}
			res := Plan(Group{ID: "g", Members: []Member{m}}, old, w.view(), policy)
			if res.Outcome != tc.outcome {
				t.Fatalf("outcome %s (%s), want %s", res.Outcome, res.Message, tc.outcome)
			}
			if tc.outcome == OutcomeBlocked {
				if res.Commit != nil || !strings.Contains(res.Message, "a-to-b-1") || !strings.Contains(res.Message, "name it in every region file") {
					t.Fatalf("want nothing committed, the record named and what to do, got %+v", res)
				}
				return
			}
			if res.Record.ID == old.ID || len(res.Record.Tokens) != 0 || res.Commit == nil || res.Commit.Region != "a" || res.Commit.Fields.Primary != "b" {
				t.Fatalf("want a new move that first demotes a, got %+v", res)
			}
		})
	}
}

// A Blocked group whose running primary, b, a person named in every file. b is
// also the target of the old record: its token is not written over the one b
// was promoted with, and the move is closed, for good.
func TestAPlannedMoveThatIsOvertakenIsClosed(t *testing.T) {
	m := db("a", "b")
	g := Group{ID: "g", Members: []Member{m}}
	for name, tc := range map[string]struct {
		done  bool // the first step of the old move
		token string
	}{"first step done": {true, "tok-new"}, "no token in the file": {true, ""}, "first step not done": {false, "tok-new"}} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t, []string{"a", "b"}, []Member{m}, "b")
			w.live[m.Key()]["a"].DB.RunningPrimary = False
			w.live[m.Key()]["b"].DB.RunningPrimary = True
			w.live[m.Key()]["b"].DB.LastPromotionToken = tc.token
			f := w.files[m.Key()]["b"]
			f.Fields.PromotionToken = tc.token
			w.files[m.Key()]["b"] = f
			rec := &Record{ID: "a-to-b-1", From: "a", To: "b", Outcome: OutcomeFailed}
			if tc.done {
				rec.Tokens = map[string]string{m.Key(): "tok-old"}
				rec.Activity = []Activity{{ID: step{PhaseTrafficOff, m}.id(), Phase: PhaseTrafficOff, State: StateSucceeded, Message: "demoted"},
					{ID: step{PhaseDataPrimary, m}.id(), Phase: PhaseDataPrimary, State: StateFailed, StartedAt: ts(w.now), Message: "not reached"},
					{ID: step{PhaseTrafficOn, m}.id(), Phase: PhaseTrafficOn, State: StatePending}}
			}
			res, rec := w.run(g, rec, policy, 200)
			for i, a := range rec.Activity {
				if a.State != StateSucceeded || i > 0 && (a.StartedAt == "" || a.FinishedAt == "" || !strings.Contains(a.Message, "not done by this move")) || i == 0 && a.Message != "demoted" {
					t.Fatalf("a step of the closed move stays open, or a done one was changed: %+v", a)
				}
			}
			if res.Outcome != OutcomeConverged || len(w.commits) != 0 || rec.InFlight() || !strings.Contains(res.Message, "a-to-b-1") {
				t.Fatalf("want the move closed and nothing committed, got %s (%s) %s", res.Outcome, res.Message, commitsString(w.commits))
			}
			// It stays closed when b does not answer.
			w.down["b"] = w.now
			if res := Plan(g, rec, w.view(), policy); res.Outcome != OutcomeConverged || res.Commit != nil {
				t.Fatalf("the closed move was taken up again: %s (%s)", res.Outcome, res.Message)
			}
		})
	}
}

// The same group, but the database of another region runs as a primary, or does
// not say: that is Blocked, the move stays open and nothing is committed. Once
// every other region answers and runs none, the move is closed.
func TestAnOvertakenMoveStaysOpenBesideASecondPrimary(t *testing.T) {
	m := db("a", "b", "c")
	g := Group{ID: "g", Members: []Member{m}}
	for name, tc := range map[string]struct {
		set  func(w *world, r string)
		says string
	}{
		"runs as a primary":       {func(w *world, r string) { w.live[m.Key()][r].DB.RunningPrimary = True }, "runs as a primary too"},
		"reports no instance":     {func(w *world, r string) { w.live[m.Key()][r].DB.RunningPrimary = Unknown }, "does not show whether"},
		"the region is not there": {func(w *world, r string) { w.down[r] = w.now }, "does not show whether"},
	} {
		for _, r := range []string{"a", "c"} {
			for _, done := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s: %s, first step done %v", r, name, done), func(t *testing.T) {
					w := newWorld(t, m.Regions, []Member{m}, "b")
					for _, x := range m.Regions {
						w.live[m.Key()][x].DB.RunningPrimary = False
					}
					w.live[m.Key()]["b"].DB.RunningPrimary = True
					rec := &Record{ID: "a-to-b-1", From: "a", To: "b", Outcome: OutcomeFailed}
					if done {
						rec.Tokens = map[string]string{m.Key(): "tok-old"}
						rec.Activity = []Activity{{ID: step{PhaseTrafficOff, m}.id(), Phase: PhaseTrafficOff, State: StateSucceeded}}
					}
					tc.set(w, r)
					res := Plan(g, rec, w.view(), policy)
					if res.Outcome != OutcomeBlocked || res.Commit != nil || !res.Record.InFlight() ||
						!strings.Contains(res.Message, "two databases may run as the primary") || !strings.Contains(res.Message, " in "+r+" "+tc.says) {
						t.Fatalf("want Blocked, got %s (%s) %+v", res.Outcome, res.Message, res.Commit)
					}
					delete(w.down, r)
					w.live[m.Key()][r].DB.RunningPrimary = False
					if res = Plan(g, res.Record, w.view(), policy); res.Outcome != OutcomeConverged || res.Record.InFlight() || res.Commit != nil {
						t.Fatalf("want the move closed, got %s (%s)", res.Outcome, res.Message)
					}
				})
			}
		}
	}
}

// b runs no primary: nothing shows that the group is there already.
func TestAMoveToARegionThatRunsNoPrimaryIsNotClosed(t *testing.T) {
	m := db("a", "b")
	w := newWorld(t, []string{"a", "b"}, []Member{m}, "b")
	w.live[m.Key()]["b"].DB.RunningPrimary = False
	rec := &Record{ID: "a-to-b-1", From: "a", To: "b", Outcome: OutcomeTransitioning, Tokens: map[string]string{m.Key(): "tok-a"},
		Activity: []Activity{{ID: step{PhaseTrafficOff, m}.id(), Phase: PhaseTrafficOff, State: StateSucceeded}}}
	res := Plan(Group{ID: "g", Members: []Member{m}}, rec, w.view(), policy)
	if !res.Record.InFlight() || res.Commit == nil || res.Commit.Fields.PromotionToken != "tok-a" {
		t.Fatalf("want the move to go on with its token, got %s (%s) %+v", res.Outcome, res.Message, res.Commit)
	}
}

func TestLeaseFile(t *testing.T) {
	now := time.Date(2026, 11, 8, 10, 0, 0, 0, time.UTC)
	l := LeaseFile{Group: "g", Holder: "a", RenewedAt: ts(now), TTLSeconds: 60}
	if l.MayAct("b", now.Add(30*time.Second)) {
		t.Fatal("b must not act while a's lease is live")
	}
	if !l.MayAct("a", now.Add(30*time.Second)) || !l.MayAct("b", now.Add(61*time.Second)) {
		t.Fatal("holder keeps it; anyone takes an expired lease")
	}
	b, err := l.Marshal()
	if err != nil {
		t.Fatal(err)
	}
	back, err := ParseLease(b)
	if err != nil || back.Holder != "a" || back.TTLSeconds != 60 {
		t.Fatalf("%+v %v", back, err)
	}
}
