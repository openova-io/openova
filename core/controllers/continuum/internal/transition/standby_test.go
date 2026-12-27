package transition

import (
	"strings"
	"testing"
	"time"
)

// standbyWorld is a member whose chart declares the rule and whose writer waits
// for its peer.
func standbyWorld(t *testing.T, primary string, regions ...string) (*world, Group, string) {
	t.Helper()
	m := Member{Name: "dr-pg", Namespace: "acme", App: "pg", Stateful: true, Regions: regions}
	g, errs := Groups([]Member{m})
	if len(errs) > 0 || len(g) != 1 {
		t.Fatalf("groups: %v %v", g, errs)
	}
	w := newWorld(t, regions, []Member{m}, primary)
	for _, r := range regions {
		w.live[m.Key()][r].DB.PeerRule = true
	}
	w.asks(m.Key(), primary, true)
	return w, g[0], m.Key()
}

// asks sets the mark in the writer's file.
func (w *world) asks(key, r string, on bool) {
	f := w.files[key][r]
	f.Fields.PeerStandby = on
	w.files[key][r] = f
}

// The follower region is lost: the writer waits for it until RegionLoss has
// passed, then one commit on the writer's own file releases it. When the
// follower is back the requirement returns, but only once its database follows.
func TestStandbyFence_LostFollowerReleasesTheWriterAndReturns(t *testing.T) {
	w, g, key := standbyWorld(t, "a", "a", "b")

	w.down["b"] = w.now.Add(-policy.RegionLoss)
	if res := Plan(g, nil, w.view(), policy); res.Commit != nil {
		t.Fatalf("released before the region counts as lost: %+v", res.Commit)
	}

	w.now = w.now.Add(time.Second)
	res, _ := w.run(g, nil, policy, 5)
	if len(w.commits) != 1 || res.Outcome != OutcomeConverged {
		t.Fatalf("want exactly one commit, converged: %+v %+v", w.commits, res)
	}
	if c := w.commits[0]; c.Region != "a" || c.Fields.Primary != "a" || c.Fields.PeerStandby {
		t.Fatalf("release commit: %+v", c)
	}

	// b answers again, but it is not a replica of a.
	delete(w.down, "b")
	db := &w.live[key]["b"].DB
	w.standby["a"] = &StandbyStream{Peer: "db-b", Streams: True}
	for name, set := range map[string]func(){
		"not found":       func() { *db = DBStatus{PeerRule: true} },
		"still a primary": func() { *db = DBStatus{Found: true, Ready: true, Primary: true, PeerRule: true} },
	} {
		for i := 0; i < 12; i++ {
			set()
			if res := Plan(g, nil, w.view(), policy); res.Commit != nil {
				t.Fatalf("%s: the requirement returned: %+v", name, res.Commit)
			}
			w.now = w.now.Add(10 * time.Second)
		}
	}
	*db = DBStatus{Found: true, Ready: true, PeerRule: true}
	w.ticks(g, 12)
	if len(w.commits) != 2 {
		t.Fatalf("want one more commit: %+v", w.commits)
	}
	if c := w.commits[1]; c.Region != "a" || c.Fields.Primary != "a" || !c.Fields.PeerStandby {
		t.Fatalf("return commit: %+v", c)
	}
}

// ticks plans and applies n times at the controller's pace, commits what is
// planned, and returns the last commit made (nil = none).
func (w *world) ticks(g Group, n int) *Commit {
	var last *Commit
	for i := 0; i < n; i++ {
		if res := Plan(g, nil, w.view(), policy); res.Commit != nil {
			w.commit(*res.Commit)
			last = res.Commit
		}
		w.apply()
		w.now = w.now.Add(10 * time.Second)
	}
	return last
}

var (
	streaming    = &StandbyStream{Peer: "db-b", Streams: True}
	behind       = &StandbyStream{Peer: "db-b", Streams: True, LagBytes: CaughtUpLagBytes + 1}
	notStreaming = &StandbyStream{Peer: "db-b", Streams: False}
	unreadable   = &StandbyStream{Peer: "db-b", Detail: "read the primary's metrics: timeout"}
)

// The peer region answers and its Cluster is Ready, and still it never streams
// again: its WAL position is recycled, or it is an old writer with a WAL end of
// its own. Ready is not a proof, so the writer stays released, and says so.
func TestStandbyFence_ReadyPeerThatDoesNotStreamKeepsTheWriterReleased(t *testing.T) {
	for name, s := range map[string]*StandbyStream{"not streaming": notStreaming, "behind": behind, "unreadable": unreadable} {
		w, g, key := standbyWorld(t, "a", "a", "b")
		w.asks(key, "a", false)
		w.standby["a"] = s
		if c := w.ticks(g, 60); c != nil {
			t.Fatalf("%s: a Ready replica that does not follow took the pin back: %+v", name, c)
		}
		if res := Plan(g, nil, w.view(), policy); !strings.Contains(res.StandbyReleased, "pg: not yet protected against the loss of region a, a write confirmed there may not be in b") {
			t.Fatalf("%s: the released writer is not reported: %q", name, res.StandbyReleased)
		}
	}
}

// lost, back but not streaming, streaming, lost again, and a peer that is
// reachable and stops streaming: one commit per change, each at its bound.
func TestStandbyFence_LostBackStreamingLostAgain(t *testing.T) {
	w, g, _ := standbyWorld(t, "a", "a", "b")
	step := func(name string, n int, commits int, released bool) {
		t.Helper()
		c := w.ticks(g, n)
		if len(w.commits) != commits || (c != nil && c.Fields.PeerStandby == released) {
			t.Fatalf("%s: want %d commits, released=%t; got %+v", name, commits, released, w.commits)
		}
	}
	w.ticks(g, 6)
	w.down["b"] = w.now
	step("away, not lost yet", 13, 0, false) // 0 s .. 120 s
	step("lost", 1, 1, true)                 // 130 s
	delete(w.down, "b")
	w.standby["a"] = notStreaming
	step("back, not streaming", 60, 1, true)
	w.standby["a"] = streaming
	step("streams for less than the hold", 6, 1, true) // 0 s .. 50 s
	step("streams for the hold", 1, 2, false)          // 60 s
	w.standby["a"] = notStreaming
	step("reachable, stopped", 13, 2, false) // 0 s .. 120 s
	step("reachable, stopped for longer than RegionLoss", 1, 3, true)
	w.standby["a"] = streaming
	step("streams again", 7, 4, false)
	delete(w.standby, "a")
	w.down["b"] = w.now
	step("away again", 13, 4, false)
	step("lost again", 1, 5, true)
}

// A standby that comes and goes is never waited for again, and a writer that
// waits for one is released at the bound: each time the peer is away its writes
// stand, however short its visits keep each absence.
func TestStandbyFence_AFlappingStandby(t *testing.T) {
	flap := func(released bool) (*world, time.Time) {
		w, g, key := standbyWorld(t, "a", "a", "b")
		w.clocks[key]["a"] = StandbyClock{}
		w.asks(key, "a", !released)
		begin := w.now
		for i := 0; i < 20; i++ {
			w.standby["a"] = streaming
			w.ticks(g, 5)
			w.standby["a"] = notStreaming
			w.ticks(g, 5)
			if len(w.commits) > 0 && !released && begin.Before(w.now) {
				return w, begin
			}
		}
		return w, begin
	}
	if w, _ := flap(true); len(w.commits) != 0 {
		t.Fatalf("a released writer: %+v", w.commits)
	}
	w, begin := flap(false)
	if len(w.commits) != 1 || w.commits[0].Fields.PeerStandby || w.now.Sub(begin) > policy.RegionLoss+3*StandbyHold {
		t.Fatalf("a writer that waits: %s %+v", w.now.Sub(begin), w.commits)
	}
}

// Whatever may keep the writer's writes waiting is said on the record once it
// has lasted, also where no commit can help.
func TestStandbyWaiting(t *testing.T) {
	alone := &StandbyStream{Peer: "db-b", Streams: True, LocalMissing: []string{"db-a-2"}}
	unapplied := &StandbyStream{Peer: "db-b", Streams: True, ApplyLagBytes: CaughtUpLagBytes + 1}
	for name, c := range map[string]struct {
		s        *StandbyStream
		released bool
		want     string
	}{
		"the reading says nothing":          {unreadable, false, "does not say whether its standbys follow (read the primary's metrics: timeout)"},
		"nothing, on a released writer":     {unreadable, true, "does not say whether its standbys follow"},
		"the peer does not follow":          {notStreaming, false, "db-b in the peer region does not follow"},
		"the peer is behind":                {behind, false, "bytes behind"},
		"no local one follows":              {alone, false, "in the writer's own region db-a-2 does not follow"},
		"receives and does not apply":       {unapplied, false, "does not apply them"},
		"all follow":                        {streaming, false, ""},
		"released, and the peer still away": {notStreaming, true, ""},
	} {
		w, g, key := standbyWorld(t, "a", "a", "b")
		w.asks(key, "a", !c.released)
		w.standby["a"] = c.s
		w.ticks(g, 6)
		if res := Plan(g, nil, w.view(), policy); c.want != "" && !strings.Contains(res.StandbyWaiting, c.want) || c.want == "" && res.StandbyWaiting != "" {
			t.Errorf("%s: %q", name, res.StandbyWaiting)
		}
	}
	w, g, _ := standbyWorld(t, "a", "a", "b")
	w.standby["a"] = unreadable
	if res := Plan(g, nil, w.view(), policy); res.StandbyWaiting != "" {
		t.Errorf("said after one reading: %q", res.StandbyWaiting)
	}
}

// No reading is no evidence: it neither releases nor takes back. And a region
// that does not answer Continuum while its database still streams has lost
// nothing.
func TestStandbyFence_NoReadingAndAnUnreachableRegionThatStreams(t *testing.T) {
	w, g, _ := standbyWorld(t, "a", "a", "b")
	w.standby["a"] = unreadable
	if c := w.ticks(g, 60); c != nil {
		t.Fatalf("released without evidence: %+v", c)
	}
	w.standby["a"] = streaming
	w.down["b"] = w.now
	if c := w.ticks(g, 60); c != nil {
		t.Fatalf("released while the standby streams: %+v", c)
	}
}

func TestStandbyClock(t *testing.T) {
	t0 := time.Date(2026, 11, 8, 10, 0, 0, 0, time.UTC)
	at := func(s *StandbyStream) RegionView {
		return RegionView{Reachable: true, Members: map[string]MemberStatus{"m": {DB: DBStatus{Standby: s}}}}
	}
	c := StandbyClock{}.Next(at(notStreaming), "m", t0)
	for name, rv := range map[string]RegionView{"unknown": at(unreadable), "unreachable": {}, "one short visit": at(streaming)} {
		if got := c.Next(rv, "m", t0.Add(time.Minute)); got.NotStreamingSince != t0 {
			t.Fatalf("%s must keep the clock: %+v", name, got)
		}
	}
	if got := c.Next(at(streaming), "m", t0).Next(at(streaming), "m", t0.Add(StandbyHold)); !got.NotStreamingSince.IsZero() {
		t.Fatalf("a peer that has followed for the hold still counts as away: %+v", got)
	}
	// The region is no longer the writer: when it is one again its old
	// reading must not release it at once.
	if got := c.Next(at(nil), "m", t0.Add(time.Minute)); got != (StandbyClock{}) {
		t.Fatalf("a region without the writer keeps a clock: %+v", got)
	}
	up := StandbyClock{}.Next(at(streaming), "m", t0)
	if got := up.Next(at(unreadable), "m", t0.Add(time.Second)); !got.CaughtUpSince.IsZero() {
		t.Fatalf("an unreadable reading keeps 'caught up': %+v", got)
	}
}

// A planned move demotes the writer first: it is not begun towards a standby
// that has not been proven to follow for StandbyHold, and nothing is committed.
func TestPlannedMove_NotBegunTowardsAStandbyThatDoesNotFollow(t *testing.T) {
	unapplied := &StandbyStream{Peer: "db-b", Streams: True, ApplyLagBytes: CaughtUpLagBytes + 1}
	for name, c := range map[string]struct {
		s   *StandbyStream
		why string
	}{
		"not streaming": {notStreaming, "does not follow the writer"},
		"behind":        {behind, "has not caught up"},
		"unreadable":    {unreadable, "does not say whether the standby in b follows"},
		"not applied":   {unapplied, "has not applied what it received"},
	} {
		w, g, key := standbyWorld(t, "a", "a", "b")
		w.setDesired("b")
		w.standby["a"] = c.s
		res := Plan(g, nil, w.view(), policy)
		if res.Outcome != OutcomeBlocked || res.Commit != nil || !strings.Contains(res.Message, "the move from a to b is not begun") ||
			!strings.Contains(res.Message, c.why) {
			t.Fatalf("%s: %+v", name, res)
		}
		w.standby["a"], w.clocks[key]["a"] = streaming, StandbyClock{}
		if c := w.ticks(g, 6); c != nil { // 0 s .. 50 s
			t.Fatalf("%s: the move begins on less than the hold: %+v", name, c)
		}
		if res, _ := w.run(g, nil, policy, 40); res.Outcome != OutcomeConverged || res.Committed != "b" {
			t.Fatalf("%s: the move does not begin once the standby follows: %+v", name, res)
		}
	}
}

// The other region is lost after the planned move has promoted the new writer
// and before the move is over: the new writer is released while the move is
// still open.
func TestPlannedMove_StandbyLostAfterThePromotionReleasesTheNewWriter(t *testing.T) {
	w, g, key := standbyWorld(t, "a", "a", "b")
	w.setDesired("b")
	var rec *Record
	promoted := false
	for i := 0; i < 80; i++ {
		res := Plan(g, rec, w.view(), policy)
		if res.Record != nil {
			rec = res.Record
		}
		if res.Commit != nil {
			w.commit(*res.Commit)
			if f := res.Commit.Fields; res.Commit.Region == "b" && promoted && !f.PeerStandby {
				if res.Commit.Region != "b" || f.Primary != "b" || f.PromotionToken == "" || res.Outcome != OutcomeTransitioning {
					t.Fatalf("release: %+v %s", res.Commit, res.Outcome)
				}
				return
			}
			if res.Commit.Region == "b" {
				// Promoted in Git; its release never becomes ready, so the
				// move stays open, and region a goes down.
				if !res.Commit.Fields.PeerStandby {
					t.Fatalf("a planned promotion waits for its standby: %+v", res.Commit)
				}
				promoted = true
				w.live[key]["b"].ReleaseReady = false
				w.down["a"] = w.now
			}
		}
		w.apply()
		w.now = w.now.Add(10 * time.Second)
	}
	t.Fatalf("the new writer waits for a lost region: %+v", w.commits)
}

// A survivor promoted because the writer region is lost must accept writes at
// once: its promotion does not ask for the lost standby. The old writer's file
// never asks either, and the planned move back does.
func TestStandbyFence_LossPromotionDoesNotWait(t *testing.T) {
	w, g, key := standbyWorld(t, "a", "a", "b")
	w.down["a"] = w.now.Add(-10 * time.Minute)
	p := policy
	p.AutoPromoteOnRegionLoss = true
	_, rec := w.run(g, nil, p, 40)
	if len(w.commits) != 2 {
		t.Fatalf("commits: %+v", w.commits)
	}
	if c := w.commits[0]; c.Region != "a" || c.Fields.PeerStandby {
		t.Fatalf("the lost region's file: %+v", c)
	}
	if c := w.commits[1]; c.Region != "b" || c.Fields.Primary != "b" || c.Fields.PeerStandby {
		t.Fatalf("the promotion must release the survivor: %+v", c)
	}

	delete(w.down, "a")
	w.apply()
	n := len(w.commits)
	if res := Plan(g, rec, w.view(), p); res.Commit != nil {
		t.Fatalf("a has followed for a moment only: %+v", res)
	}
	w.now = w.now.Add(StandbyHold)
	res, _ := w.run(g, rec, p, 60)
	if len(w.commits) == n {
		t.Fatal("the move back never began")
	}
	if res.Outcome != OutcomeConverged || res.Committed != "a" {
		t.Fatalf("move back: %+v", res)
	}
	for _, r := range []string{"a", "b"} {
		if f := w.files[key][r].Fields; f.Primary != "a" || f.PeerStandby != (r == "a") {
			t.Fatalf("after the move back %s's file: %+v", r, f)
		}
	}
}

func TestStandbyFence_PlannedMoveNeverReleases(t *testing.T) {
	w, g, _ := standbyWorld(t, "a", "a", "b")
	w.setDesired("b")
	if res, _ := w.run(g, nil, policy, 40); res.Outcome != OutcomeConverged {
		t.Fatalf("%+v", res)
	}
	for _, c := range w.commits {
		if c.Region == c.Fields.Primary && !c.Fields.PeerStandby {
			t.Fatalf("a planned move released the standby: %+v", c)
		}
	}
}

// Only the region that holds the named standby counts, and a member without a
// database has none.
func TestStandbyFence_OnlyTheNamedStandbyRegion(t *testing.T) {
	w, g, _ := standbyWorld(t, "a", "a", "b", "c")
	w.down["c"] = w.now.Add(-10 * time.Minute)
	if res := Plan(g, nil, w.view(), policy); res.Commit != nil {
		t.Fatalf("c holds no synchronous standby: %+v", res.Commit)
	}
	m := Member{Name: "dr-web", Namespace: "acme", App: "web", Regions: []string{"a", "b"}}
	gs, _ := Groups([]Member{m})
	w = newWorld(t, []string{"a", "b"}, []Member{m}, "a")
	w.asks(m.Key(), "a", true)
	w.down["b"] = w.now.Add(-10 * time.Minute)
	if res := Plan(gs[0], nil, w.view(), policy); res.Commit != nil {
		t.Fatalf("a member without a database: %+v", res.Commit)
	}
}

// After a loss the region that comes back first follows the new writer; the
// planned move back to it does not begin before that.
func TestStandbyFence_AReturnedRegionFollowsBeforeTheMoveBack(t *testing.T) {
	w, g, _ := standbyWorld(t, "a", "a", "b")
	w.down["a"] = w.now.Add(-10 * time.Minute)
	p := policy
	p.AutoPromoteOnRegionLoss = true
	res, rec := w.run(g, nil, p, 40)
	if res.Outcome != OutcomeConverged || rec.To != "b" {
		t.Fatalf("the promotion: %+v", res)
	}
	delete(w.down, "a")
	// First a rejoins as a follower of b: a move towards a database that still
	// runs as the old writer is not begun.
	if res = Plan(g, rec, w.view(), p); res.Commit != nil || res.Outcome != OutcomeBlocked {
		t.Fatalf("a still runs as the old writer: %+v", res)
	}
	w.apply()
	// It follows now, but not yet for long enough to be believed.
	if res = Plan(g, rec, w.view(), p); res.Commit != nil || res.Outcome != OutcomeBlocked {
		t.Fatalf("a has followed for a moment only: %+v", res)
	}
	w.now = w.now.Add(StandbyHold)
	if res = Plan(g, rec, w.view(), p); res.Commit == nil || res.Commit.Region != "b" || res.Commit.Fields.Primary != "a" {
		t.Fatalf("want the planned move back starting at b: %+v", res)
	}
}
