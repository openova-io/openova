package transition

import (
	"strings"
	"testing"
	"time"
)

// A writer waits for its peer only where somebody could still tell it to stop
// with the peer's region gone. That is never the region whose Git server takes
// the commits now.
func TestStandbyRule_NoWaitThatNobodyCouldEnd(t *testing.T) {
	for name, c := range map[string]struct {
		git     string
		wait    bool
		why     string
		regions []string
	}{
		"the peer is the Git region": {"b", false, "the Git server that Continuum writes to lies in b", nil},
		"the Git region is unknown":  {"", false, "was not told in which region its Git server lies", nil},
		"the writer's own region":    {"a", true, "", nil},
		"a third region":             {"c", true, "", nil},
		"a third region it knows":    {"c", true, "", []string{"a", "b", "c"}},
		"a region nobody knows":      {"a-1", false, "lies in, a-1, is none of this Sovereign's (a, b)", []string{"a", "b"}},
	} {
		p := policy
		p.GitRegion, p.SovereignRegions = c.git, c.regions
		w, g, key := standbyWorld(t, "a", "a", "b")
		w.asks(key, "a", false)
		for i := 0; i < 60; i++ {
			if res := Plan(g, nil, w.view(), p); res.Commit != nil {
				w.commit(*res.Commit)
			}
			w.now = w.now.Add(10 * time.Second)
		}
		if got := w.files[key]["a"].Fields.PeerStandby; got != c.wait {
			t.Errorf("%s: waits=%t, commits %+v", name, got, w.commits)
		}
		res := Plan(g, nil, w.view(), p)
		if !c.wait && !strings.Contains(res.StandbyReleased, "not yet protected against the loss of region a") ||
			!strings.Contains(res.StandbyReleased, c.why) || c.wait && res.StandbyReleased != "" {
			t.Errorf("%s: %q", name, res.StandbyReleased)
		}

		// A mark that is there already is taken back while that is still possible.
		w, g, key = standbyWorld(t, "a", "a", "b")
		if res := Plan(g, nil, w.view(), p); (res.Commit != nil) == c.wait || !c.wait && res.Commit.Fields.PeerStandby {
			t.Errorf("%s: an existing mark: %+v", name, res.Commit)
		}
		_ = key
	}
}

// While nobody can be named as the holder of the writer lease a mark is neither
// set nor taken back, not even with the peer lost for longer than the bound:
// another region may be the one that acts.
func TestStandbyRule_AnUnknownHolderSetsAndTakesBackNothing(t *testing.T) {
	p := policy
	p.GitRegion, p.GitUnknown = "", "nobody knows who holds it"
	for _, asked := range []bool{false, true} {
		w, g, key := standbyWorld(t, "a", "a", "b")
		w.asks(key, "a", asked)
		if asked {
			w.down["b"] = w.now.Add(-time.Hour)
		}
		for range 60 {
			if res := Plan(g, nil, w.view(), p); res.Commit != nil {
				t.Fatalf("asked=%t: %+v", asked, res.Commit)
			}
			w.now = w.now.Add(10 * time.Second)
		}
		if res := Plan(g, nil, w.view(), p); !asked && !strings.Contains(res.StandbyReleased, p.GitUnknown) {
			t.Errorf("the reason is not given: %q", res.StandbyReleased)
		}
	}
}

// A peer that is ahead is named first: another reason in its place would leave
// the reader to think that the peer may be cloned again.
func TestStandbyRule_APeerThatIsAheadIsSaidFirst(t *testing.T) {
	p := policy
	p.GitRegion = "b"
	w, g, key := standbyWorld(t, "a", "a", "b")
	w.asks(key, "a", false)
	w.standby["a"] = &StandbyStream{Peer: "db-b", Streams: False, AheadBytes: 5 << 20}
	if got := Plan(g, nil, w.view(), p).StandbyReleased; !strings.Contains(got, "the peer region holds writes the local region lacks") {
		t.Fatalf("the peer is ahead: %q", got)
	}
}

// The planned move to the other region and the loss of the Git region after it:
// the writer never waited there, so nobody has to tell it to stop.
func TestStandbyRule_MovedAwayFromTheGitRegionThenThatIsLost(t *testing.T) {
	p := policy
	p.GitRegion = "a"
	w, g, key := standbyWorld(t, "a", "a", "b")
	w.setDesired("b")
	res, rec := w.run(g, nil, p, 60)
	if res.Outcome != OutcomeConverged || res.Committed != "b" {
		t.Fatalf("the move: %+v", res)
	}
	for _, c := range w.commits {
		if c.Region == "b" && c.Fields.PeerStandby {
			t.Fatalf("the writer in b was told to wait for the Git region: %+v", c)
		}
	}
	w.setDesired("a")
	w.ticksWith(g, rec, p, 12) // until the standby there has followed for the hold
	if res, _ = w.run(g, rec, p, 60); res.Committed != "a" || w.files[key]["b"].Fields.PeerStandby {
		t.Fatalf("the move back: %+v", res)
	}
	w.ticksWith(g, rec, p, 12)
	if !w.files[key]["a"].Fields.PeerStandby {
		t.Fatalf("back in the Git region the writer waits again: %+v", w.files[key]["a"].Fields)
	}
}

func (w *world) ticksWith(g Group, rec *Record, p Policy, n int) {
	for i := 0; i < n; i++ {
		res := Plan(g, rec, w.view(), p)
		if res.Record != nil {
			rec = res.Record
		}
		if res.Commit != nil {
			w.commit(*res.Commit)
		}
		w.apply()
		w.now = w.now.Add(10 * time.Second)
	}
}

// A member whose chart does not declare the rule is planned as before it: a
// move begins at once, no commit concerns a standby, and nothing is said.
func TestStandbyRule_AChartThatDoesNotDeclareIt(t *testing.T) {
	m := Member{Name: "dr-pair", Namespace: "acme", App: "pair", Stateful: true, Regions: []string{"a", "b"}}
	gs, _ := Groups([]Member{m})
	for name, at := range map[string]map[string]time.Duration{"both there": {}, "peer lost": {"b": 10 * time.Minute}} {
		w := newWorld(t, []string{"a", "b"}, []Member{m}, "a")
		for r, d := range at {
			w.down[r] = w.now.Add(-d)
		}
		w.standby["a"] = unreadable // never handed out: the chart does not ask for a reading
		for i := 0; i < 60; i++ {
			res := Plan(gs[0], nil, w.view(), policy)
			if res.Commit != nil || res.StandbyReleased != "" || res.StandbyWaiting != "" {
				t.Fatalf("%s: %+v", name, res)
			}
			if gaps, ps, changed := NextGaps(nil, nil, gs[0], nil, w.view(), nil); len(gaps)+len(ps) != 0 || changed {
				t.Fatalf("%s: a gap: %+v %+v", name, gaps, ps)
			}
			w.now = w.now.Add(10 * time.Second)
		}
	}
	w := newWorld(t, []string{"a", "b"}, []Member{m}, "a")
	w.setDesired("b")
	if res := Plan(gs[0], nil, w.view(), policy); res.Outcome != OutcomeTransitioning {
		t.Fatalf("the move does not begin at once: %+v", res)
	}
	res, _ := w.run(gs[0], nil, policy, 40)
	if res.Outcome != OutcomeConverged || res.Committed != "b" {
		t.Fatalf("the move: %+v", res)
	}
	for _, c := range w.commits {
		if c.Fields.PeerStandby {
			t.Fatalf("a chart that does not know the mark got it: %+v", c)
		}
	}
	// A mark somebody left there is not touched either.
	w.asks(m.Key(), "b", true)
	n := len(w.commits)
	w.down["a"] = w.now.Add(-10 * time.Minute)
	if w.ticks(gs[0], 30); len(w.commits) != n {
		t.Fatalf("a commit about a standby: %+v", w.commits[n:])
	}
}

// The peer holds writes the writer lacks. Nothing is committed, a planned move
// is not begun by itself (it would demote the side that lacks them first and
// wait for a hand-over that cannot come), and the sentence names the source.
func TestStandbyRule_ThePeerIsAhead(t *testing.T) {
	ahead := &StandbyStream{Peer: "db-b", Streams: False, AheadBytes: 4096}
	w, g, key := standbyWorld(t, "a", "a", "b")
	w.asks(key, "a", false)
	w.standby["a"] = ahead
	for _, desired := range []string{"a", "b"} {
		w.setDesired(desired)
		if c := w.ticks(g, 360); c != nil {
			t.Fatalf("desired %s: %+v", desired, c)
		}
		res := Plan(g, nil, w.view(), policy)
		if desired == "a" && (!strings.Contains(res.StandbyReleased, "the peer region holds writes the local region lacks (4096 bytes in b)") ||
			!strings.Contains(res.StandbyReleased, "do not clone the database in b again, it is the source")) {
			t.Fatalf("%q", res.StandbyReleased)
		}
	}
	if db := w.live[key]["b"].DB; !db.Found || db.Primary {
		t.Fatalf("the peer was touched: %+v", db)
	}
	// A waiting writer is released, and that is the only commit.
	w, g, key = standbyWorld(t, "a", "a", "b")
	w.standby["a"] = ahead
	w.ticks(g, 360)
	if len(w.commits) != 1 || w.commits[0].Region != "a" || w.commits[0].Fields.PeerStandby {
		t.Fatalf("%+v", w.commits)
	}
	// The way out a sovereign-admin takes: the placement and both files name b.
	w.setDesired("b")
	for _, r := range []string{"a", "b"} {
		f := w.files[key][r]
		f.Fields.Primary, f.Fields.PeerStandby, f.Fields.PromotionToken = "b", false, ""
		w.files[key][r] = f
	}
	n := len(w.commits)
	delete(w.standby, "a")
	w.apply()
	w.apply()
	w.ticks(g, 60)
	if !w.live[key]["b"].DB.Primary || w.live[key]["a"].DB.Primary {
		t.Fatalf("b is not the writer: %+v %+v", w.live[key]["a"].DB, w.live[key]["b"].DB)
	}
	for _, c := range w.commits[n:] {
		if c.Fields.Primary != "b" {
			t.Fatalf("the choice was undone: %+v", c)
		}
	}
}
