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
