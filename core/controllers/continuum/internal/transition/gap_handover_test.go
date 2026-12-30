package transition

import (
	"strings"
	"testing"
	"time"

	"github.com/openova-io/openova/core/controllers/pkg/regionfile"
)

// b writes outside the Git region, so its gap is open, and its region is lost
// with its last writes. A person names a in every file and a is promoted. The
// record says that writes may be missing, also when a move from b to a was
// under way and whatever token the file of a holds.
func TestGap_APrimaryNamedByHandStaysOnTheRecord(t *testing.T) {
	for name, tc := range map[string]struct {
		move  bool
		token string
		back  bool // b comes back as a follower
	}{
		"no move recorded":               {false, "", false},
		"a move recorded":                {true, "", false},
		"a move recorded, another token": {true, "of-an-earlier-move", false},
		"no move recorded, b is back":    {false, "", true},
		"a move recorded, b is back":     {true, "", true},
	} {
		t.Run(name, func(t *testing.T) {
			w, g, key := standbyWorld(t, "b", "a", "b")
			w.asks(key, "b", false)
			w.live[key]["a"].DB.RunningPrimary, w.live[key]["b"].DB.RunningPrimary = False, True
			p := policy
			p.GitWriterMoves, p.GitRegion = false, "a"
			s := &gapRun{}
			s.ticks(w, g, p, 8)
			w.setDesired("a")
			if tc.move {
				s.ticks(w, g, p, 1) // commits the demotion of b
				if s.rec == nil || s.rec.Outcome == OutcomeConverged || len(w.commits) != 1 {
					t.Fatalf("setup: %+v %+v", s.rec, w.commits)
				}
				w.live[key]["b"].DB.DemotionToken = ""
			}
			if _, open := s.gaps[key]; !open {
				t.Fatalf("setup: no gap: %+v", s.gaps)
			}
			w.down["b"] = w.now
			for r, token := range map[string]string{"a": tc.token, "b": ""} {
				f := w.files[key][r]
				f.Fields = regionfile.TransitionFields{Primary: "a", PromotionToken: token}
				w.files[key][r] = f
			}
			w.live[key]["a"].DB.Primary, w.live[key]["a"].DB.RunningPrimary = true, True
			s.ticks(w, g, p, 60)
			if tc.back {
				delete(w.down, "b")
				w.live[key]["b"].DB.Primary, w.live[key]["b"].DB.RunningPrimary = false, False
				s.ticks(w, g, p, 30)
				if s.rec.InFlight() {
					t.Errorf("the move stays open: %+v", s.rec)
				}
			}
			if len(s.promotions) != 1 || s.promotions[0].Writer != "b" || s.promotions[0].PromotedIn != "a" {
				t.Fatalf("a was promoted out of an open gap: %+v; %s", s.promotions, commitsString(w.commits))
			}
		})
	}
}

// Beside a second running primary the writer keeps waiting for its peer: alone
// it would confirm writes in a split brain. The record says why the wait does
// not end. A region that only does not answer holds nothing up: the wait ends
// at RegionLoss.
func TestStandbyRule_NoReleaseBesideASecondPrimary(t *testing.T) {
	w, g, key := standbyWorld(t, "b", "a", "b")
	w.live[key]["a"].DB.RunningPrimary, w.live[key]["b"].DB.RunningPrimary = True, True
	w.standby["b"] = notStreaming
	if c := w.ticks(g, 60); c != nil || !w.files[key]["b"].Fields.PeerStandby {
		t.Fatalf("released beside a second primary: %+v", c)
	}
	if res := Plan(g, nil, w.view(), policy); !strings.Contains(res.StandbyWaiting, "the database in a runs as a primary too") {
		t.Fatalf("the reason is not said: %q", res.StandbyWaiting)
	}
	w.down["a"] = w.now
	if c := w.ticks(g, 13); c != nil { // 0 s .. 120 s
		t.Fatalf("released before the bound: %+v", c)
	}
	if c := w.ticks(g, 2); c == nil || c.Region != "b" || c.Fields.PeerStandby || c.Fields.Primary != "b" {
		t.Fatalf("a region that does not answer holds the release up: %+v", c)
	}
}

// Nor is the wait taken back at once, as it otherwise is where the Git server
// lies in the peer's region and the release could soon no longer be committed.
func TestStandbyRule_NoReleaseAtOnceBesideASecondPrimary(t *testing.T) {
	for _, second := range []Tri{True, False} {
		w, g, key := standbyWorld(t, "b", "a", "b")
		w.live[key]["a"].DB.RunningPrimary, w.live[key]["b"].DB.RunningPrimary = second, True
		w.standby["b"] = notStreaming
		p := policy
		p.GitWriterMoves, p.GitRegion = false, "a"
		if res := Plan(g, nil, w.view(), p); (res.Commit == nil) != (second == True) {
			t.Errorf("a second primary %v: %+v", second, res.Commit)
		}
	}
}

// The same while the group is Blocked on a recorded move that did not promote
// the writer: beside a second primary nothing at all is committed. When the other
// region only does not answer, the wait ends at RegionLoss, and the message says
// that this was committed and that no move was.
func TestStandbyRule_ABlockedGroupBesideASecondPrimary(t *testing.T) {
	for name, runs := range map[string]bool{"a runs as a primary too": true, "a does not answer": false} {
		t.Run(name, func(t *testing.T) {
			w, g, key := standbyWorld(t, "b", "a", "b")
			w.live[key]["a"].DB.RunningPrimary, w.live[key]["b"].DB.RunningPrimary = False, True
			w.standby["b"] = notStreaming
			if runs {
				w.live[key]["a"].DB.RunningPrimary = True
			} else {
				w.down["a"] = w.now
			}
			rec := &Record{ID: "a-to-b-1", From: "a", To: "b", Outcome: OutcomeFailed, Tokens: map[string]string{key: "tok-old"},
				Activity: []Activity{{ID: step{PhaseTrafficOff, g.Members[0]}.id(), Phase: PhaseTrafficOff, State: StateSucceeded}}}
			var c *Commit
			for i := 0; i < 60 && c == nil; i++ {
				res := Plan(g, rec, w.view(), policy)
				if c = res.Commit; res.Outcome != OutcomeBlocked || !strings.Contains(res.Message, "No move is committed, and the recorded move (a-to-b-1) stays open") {
					t.Fatalf("%s: %s", res.Outcome, res.Message)
				}
				if said := strings.Contains(res.Message, "peerStandby=false"); said != (c != nil) {
					t.Fatalf("the message and the commit differ: %s; %+v", res.Message, c)
				}
				w.now = w.now.Add(10 * time.Second)
			}
			if released := c != nil && c.Region == "b" && c.Fields.Primary == "b" && !c.Fields.PeerStandby; released == runs {
				t.Fatalf("released %t: %+v", released, c)
			}
		})
	}
}

// While the writer's metrics cannot be read nothing is released. A person takes
// the value out of the writer's file: it stays out, and once the Cluster names
// no peer nothing is said to wait.
func TestStandbyRule_TakenOutByHandStaysOut(t *testing.T) {
	w, g, key := standbyWorld(t, "a", "a", "b")
	w.standby["a"] = unreadable
	if c := w.ticks(g, 60); c != nil {
		t.Fatalf("released on no reading: %+v", c)
	}
	if res := Plan(g, nil, w.view(), policy); !strings.Contains(res.StandbyWaiting, "does not say") {
		t.Fatalf("the wait is not said: %q", res.StandbyWaiting)
	}
	w.asks(key, "a", false)
	if c := w.ticks(g, 60); c != nil || w.files[key]["a"].Fields.PeerStandby {
		t.Fatalf("asked for again: %+v", c)
	}
	if res := Plan(g, nil, w.view(), policy); res.StandbyWaiting != "" || res.StandbyReleased == "" {
		t.Fatalf("waiting %q, released %q", res.StandbyWaiting, res.StandbyReleased)
	}
}
