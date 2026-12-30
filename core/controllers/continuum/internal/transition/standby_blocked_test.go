package transition

import (
	"strings"
	"testing"
	"time"
)

// A wait that stands is taken back also while its group cannot be planned or
// its move does not come on: the peer region is lost and Git lies healthy
// beside the writer, so nothing but Continuum could keep the writes waiting.
func TestStandbyRule_AGroupThatIsHeldUpStillStopsWaiting(t *testing.T) {
	for _, tc := range []struct {
		name  string
		block func(*world)
		why   string // what the evaluation says when the peer is lost
	}{
		{"the members name different primaries", func(w *world) {
			for r, f := range w.files["acme/wp"] {
				f.Desired = "b"
				w.files["acme/wp"][r] = f
			}
		}, "declare different primaries"},
		{"the region files of a member disagree", func(w *world) {
			f := w.files["acme/wp"]["b"]
			f.Desired = "b"
			w.files["acme/wp"]["b"] = f
		}, "declare different desired primaries"},
		{"a planned move that hangs", func(w *world) {
			w.setDesired("b")
			w.interrupt["a"] = 1000
		}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ms := []Member{db("a", "b"), wp("a", "b")}
			gs, _ := Groups(ms)
			w := newWorld(t, []string{"a", "b"}, ms, "a")
			for _, m := range ms {
				for _, r := range m.Regions {
					w.live[m.Key()][r].DB.PeerRule = true
				}
			}
			p := policy
			p.RegionLoss, p.PhaseTimeout, p.GitRegion = 5*time.Minute, 15*time.Minute, "a"
			var rec *Record
			var last Result
			said := ""
			run := func(d time.Duration) {
				for end := w.now.Add(d); w.now.Before(end); w.now = w.now.Add(10 * time.Second) {
					if last = Plan(gs[0], rec, w.view(), p); last.Record != nil {
						rec = last.Record
					}
					if last.Commit != nil {
						w.commit(*last.Commit)
						said += last.Message + "\n"
					}
					w.apply()
				}
			}
			waits := func() bool { return w.files["acme/db"]["a"].Fields.PeerStandby }
			run(5 * time.Minute)
			if !waits() {
				t.Fatal("the writer never waited for its standby")
			}
			tc.block(w)
			run(5 * time.Minute)
			if last.Outcome == OutcomeConverged {
				t.Fatalf("the group is not held up: %s", last.Message)
			}
			// Being held up is no reason: the standby still follows.
			if !waits() {
				t.Fatalf("the wait was taken back while the standby follows: %s", said)
			}
			said = ""
			w.down["b"] = w.now
			run(10 * time.Minute)
			if waits() {
				run(24 * time.Hour)
				t.Fatalf("10 minutes after the loss of b the writer in a still waits for it (after 24 more hours: %t); %s: %s", waits(), last.Outcome, last.Message)
			}
			if !w.live["acme/db"]["a"].DB.Primary {
				t.Fatal("the database in a is no longer the writer")
			}
			if tc.why != "" && (!strings.Contains(last.Message, tc.why) || last.Outcome != OutcomeBlocked) {
				t.Fatalf("%s: %q does not say %q", last.Outcome, last.Message, tc.why)
			}
			if !strings.Contains(said, "peerStandby=false") {
				t.Fatalf("the evaluation that takes the wait back does not say so: %s", said)
			}
		})
	}
}

// The writer's file asks for the standby and the Cluster does not name it (a
// failed upgrade): no write waits, so it is neither called protected nor closed
// on the record.
func TestStandbyRule_AMarkThatIsNotAppliedProtectsNothing(t *testing.T) {
	w, g, key := standbyWorld(t, "a", "a", "b")
	plan := func(pinned bool) (Result, View) {
		v := w.view()
		v.Regions["a"].Members[key].DB.Standby.Pinned = pinned
		return Plan(g, nil, v, policy), v
	}
	res, v := plan(false)
	if want := "asks for the standby in b and the writer's Cluster does not name it yet"; !strings.Contains(res.StandbyReleased, "not yet protected") || !strings.Contains(res.StandbyReleased, want) {
		t.Errorf("unprotected: %q", res.StandbyReleased)
	}
	gaps, _, changed := NextGaps(nil, nil, g, nil, v, res.Commit)
	if gap, open := gaps[key]; !open || !changed || gap.Writer != "a" || !strings.Contains(gap.Why, "does not name the standby its file asks for") {
		t.Errorf("the record: %+v", gaps)
	}
	if res, v = plan(true); res.StandbyReleased != "" {
		t.Errorf("applied and still called unprotected: %q", res.StandbyReleased)
	}
	if gaps, _, _ = NextGaps(gaps, nil, g, nil, v, res.Commit); len(gaps) != 0 {
		t.Errorf("applied and still open: %+v", gaps)
	}
}
