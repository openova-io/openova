package transition

import (
	"testing"
	"time"
)

func standbyWorld(t *testing.T, primary string, regions ...string) (*world, Group, string) {
	t.Helper()
	m := Member{Name: "dr-pg", Namespace: "acme", App: "pg", Stateful: true, Regions: regions}
	g, errs := Groups([]Member{m})
	if len(errs) > 0 || len(g) != 1 {
		t.Fatalf("groups: %v %v", g, errs)
	}
	return newWorld(t, regions, []Member{m}, primary), g[0], m.Key()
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
	if c := w.commits[0]; c.Region != "a" || c.Fields.Primary != "a" || !c.Fields.PeerLost {
		t.Fatalf("release commit: %+v", c)
	}

	// b answers again, its database does not follow yet.
	delete(w.down, "b")
	db := &w.live[key]["b"].DB
	for name, set := range map[string]func(){
		"not ready":       func() { *db = DBStatus{Found: true} },
		"not found":       func() { *db = DBStatus{} },
		"still a primary": func() { *db = DBStatus{Found: true, Ready: true, Primary: true} },
	} {
		set()
		if res := Plan(g, nil, w.view(), policy); res.Commit != nil {
			t.Fatalf("%s: the requirement returned before the standby follows: %+v", name, res.Commit)
		}
	}
	*db = DBStatus{Found: true, Ready: true}
	w.run(g, nil, policy, 5)
	if len(w.commits) != 2 {
		t.Fatalf("want one more commit: %+v", w.commits)
	}
	if c := w.commits[1]; c.Region != "a" || c.Fields.Primary != "a" || c.Fields.PeerLost {
		t.Fatalf("return commit: %+v", c)
	}
}

// A survivor promoted because the writer region is lost must accept writes at
// once: peerLost is in the same commit as the promotion. The old writer's file
// never carries it, and the planned move back drops it.
func TestStandbyFence_LossPromotionCarriesPeerLost(t *testing.T) {
	w, g, key := standbyWorld(t, "a", "a", "b")
	w.down["a"] = w.now.Add(-10 * time.Minute)
	p := policy
	p.AutoPromoteOnRegionLoss = true
	_, rec := w.run(g, nil, p, 40)
	if len(w.commits) != 2 {
		t.Fatalf("commits: %+v", w.commits)
	}
	if c := w.commits[0]; c.Region != "a" || c.Fields.PeerLost {
		t.Fatalf("the lost region's file: %+v", c)
	}
	if c := w.commits[1]; c.Region != "b" || c.Fields.Primary != "b" || !c.Fields.PeerLost {
		t.Fatalf("the promotion must release the survivor: %+v", c)
	}

	delete(w.down, "a")
	res, _ := w.run(g, rec, p, 60)
	if res.Outcome != OutcomeConverged || res.Committed != "a" {
		t.Fatalf("move back: %+v", res)
	}
	for _, r := range []string{"a", "b"} {
		if f := w.files[key][r].Fields; f.Primary != "a" || f.PeerLost {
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
		if c.Fields.PeerLost {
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
	w.down["b"] = w.now.Add(-10 * time.Minute)
	if res := Plan(gs[0], nil, w.view(), policy); res.Commit != nil {
		t.Fatalf("a member without a database: %+v", res.Commit)
	}
}
