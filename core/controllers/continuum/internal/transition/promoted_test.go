package transition

import (
	"strings"
	"testing"
	"time"
)

// The writer promoted away from a lost region moves every group whose Primary
// is there, with autoPromoteOnRegionLoss left false: the promotion commit is
// the decision (ADR-0027 R5).
func TestRegionLoss_WriterPromotedAway_MovesTheGroup(t *testing.T) {
	m := Member{Name: "dr-wp", Namespace: "acme", App: "wp", Stateful: true, Regions: []string{"a", "b"}}
	w := newWorld(t, []string{"a", "b"}, []Member{m}, "a")
	g, _ := Groups([]Member{m})
	w.down["a"] = w.now.Add(-10 * time.Minute)
	p := policy
	p.PromotedFrom = "a"
	res, rec := w.run(g[0], nil, p, 40)
	if res.Outcome != OutcomeConverged || rec == nil || !rec.LossMode || rec.From != "a" || rec.To != "b" {
		t.Fatalf("want loss-mode convergence a -> b: %s %s %+v", res.Outcome, res.Message, rec)
	}
	if got, want := commitsString(w.commits), "wp@a:b wp@b:b"; got != want {
		t.Fatalf("commits\n got %s\nwant %s", got, want)
	}
}

// A promotion away from ANOTHER region is no decision about this one.
func TestRegionLoss_WriterPromotedFromOtherRegion_Blocks(t *testing.T) {
	m := Member{Name: "dr-wp", Namespace: "acme", App: "wp", Stateful: true, Regions: []string{"a", "b"}}
	w := newWorld(t, []string{"a", "b"}, []Member{m}, "a")
	g, _ := Groups([]Member{m})
	w.down["a"] = w.now.Add(-10 * time.Minute)
	p := policy
	p.PromotedFrom = "c"
	res := Plan(g[0], nil, w.view(), p)
	if res.Outcome != OutcomeBlocked || res.Commit != nil || !strings.Contains(res.Message, "autoPromoteOnRegionLoss=false") {
		t.Fatalf("steady loss with a promotion from c: %+v", res)
	}
}

// A move the sovereign-admin declared (Primary b) while a is lost completes
// without a token once the writer was promoted away from a; promoted away
// from another region it never commits b.
func TestRegionLoss_DeclaredMove_FollowsThePromotion(t *testing.T) {
	for _, tc := range []struct {
		from    string
		promote bool
	}{{"a", true}, {"c", false}} {
		m := Member{Name: "dr-wp", Namespace: "acme", App: "wp", Stateful: true, Regions: []string{"a", "b"}}
		w := newWorld(t, []string{"a", "b"}, []Member{m}, "a")
		g, _ := Groups([]Member{m})
		w.down["a"] = w.now.Add(-10 * time.Minute)
		w.setDesired("b")
		p := policy
		p.PromotedFrom = tc.from
		res, rec := w.run(g[0], nil, p, 60)
		promotedB := false
		for _, c := range w.commits {
			if c.Region == "b" && c.Fields.Primary == "b" {
				promotedB = true
			}
		}
		if promotedB != tc.promote {
			t.Fatalf("promoted from %s: b committed primary = %v, want %v (%s %s)", tc.from, promotedB, tc.promote, res.Outcome, res.Message)
		}
		if tc.promote && (res.Outcome != OutcomeConverged || rec == nil || !rec.LossMode) {
			t.Fatalf("promoted from a: want loss-mode convergence, got %s %s %+v", res.Outcome, res.Message, rec)
		}
		if !tc.promote && res.Outcome != OutcomeFailed {
			t.Fatalf("promoted from c: want Failed at the deadline, got %s %s", res.Outcome, res.Message)
		}
	}
}

// a was lost and b promoted. b is the declared Primary since, a came back as a
// replica, and then b is lost: the record of the first loss, a move TO b, is no
// answer to that. The survivor a is promoted.
func TestRegionLoss_OfTheRegionTheLastLossMovedTo(t *testing.T) {
	for name, declaredBefore := range map[string]bool{"b accepted after the loss": false, "b declared when a was lost": true} {
		t.Run(name, func(t *testing.T) {
			m := db("a", "b")
			w := newWorld(t, []string{"a", "b"}, []Member{m}, "a")
			g, _ := Groups([]Member{m})
			p := policy
			p.AutoPromoteOnRegionLoss = true
			since := 10 * time.Minute
			if declaredBefore {
				w.setDesired("b")
				since = time.Second
			}
			w.down["a"] = w.now.Add(-since)
			res, rec := w.run(g[0], nil, p, 60)
			if res.Outcome != OutcomeConverged || !rec.LossMode || rec.To != "b" {
				t.Fatalf("setup: %s %s", res.Outcome, res.Message)
			}
			w.setDesired("b")
			delete(w.down, "a")
			_, rec = w.run(g[0], rec, p, 10)
			w.down["b"] = w.now.Add(-10 * time.Minute)
			res, rec = w.run(g[0], rec, p, 40)
			if !w.live[m.Key()]["a"].DB.Primary || rec.From != "b" || rec.To != "a" || !rec.LossMode {
				t.Fatalf("b is lost and a was not promoted: %s %s", res.Outcome, res.Message)
			}
		})
	}
}

// The finished record of an earlier loss, a to b, decides no promotion,
// wherever the Primary was moved by hand since. Only the policy and the region
// that is lost now do: what is committed is what is committed without a record.
func TestRegionLoss_AnEarlierLossRecordStartsNoPromotion(t *testing.T) {
	for name, tc := range map[string]struct {
		desired, files, lost string
		since                time.Duration
		promotedFrom         string
		outcome              string
	}{
		"still b, policy off":                         {"b", "b", "b", 10 * time.Minute, "", OutcomeBlocked},
		"still b, the writer was promoted off a only": {"b", "b", "b", 10 * time.Minute, "a", OutcomeBlocked},
		"still b, not yet lost":                       {"b", "b", "b", time.Minute, "", OutcomeConverged},
		"moved back to a by hand, policy off":         {"a", "a", "a", 10 * time.Minute, "", OutcomeBlocked},
		"moved to c by hand, policy off":              {"c", "c", "c", 10 * time.Minute, "", OutcomeBlocked},
		"moved to c by hand, a is lost":               {"c", "c", "a", 10 * time.Minute, "a", OutcomeConverged},
		// The writer stays in b: without the record it would be demoted for a
		// move to a region that is lost.
		"c declared and lost, the files name b": {"c", "b", "c", 10 * time.Minute, "", OutcomeConverged},
	} {
		t.Run(name, func(t *testing.T) {
			m := db("a", "b", "c")
			w := newWorld(t, []string{"a", "b", "c"}, []Member{m}, tc.files)
			w.setDesired(tc.desired)
			w.down[tc.lost] = w.now.Add(-tc.since)
			rec := &Record{ID: "a-to-b-1", From: "a", To: "b", LossMode: true, Outcome: OutcomeConverged}
			for _, s := range steps(Group{Members: []Member{m}}) {
				rec.Activity = append(rec.Activity, Activity{ID: s.id(), Phase: s.phase, State: StateSucceeded})
			}
			p := policy
			p.PromotedFrom = tc.promotedFrom
			res := Plan(Group{ID: "g", Members: []Member{m}}, rec, w.view(), p)
			if res.Outcome != tc.outcome || res.Commit != nil {
				t.Fatalf("want %s and nothing committed, got %s (%s) %+v", tc.outcome, res.Outcome, res.Message, res.Commit)
			}
		})
	}
}
