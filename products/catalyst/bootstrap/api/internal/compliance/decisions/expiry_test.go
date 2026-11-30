package decisions

import (
	"testing"
	"time"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/compliance"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/k8scache"
)

// TestExpiry: one timer, at the nearest end of a waiver of any cluster; when
// it fires, Fire is called for the cluster whose waiver ended, and the timer
// is set to the next end. A nearer end moves the timer; a later one does not.
func TestExpiry(t *testing.T) {
	st := store{}
	for _, c := range []string{"c1", "c2"} {
		st.put(c, k8scache.KindComplianceModel, object(t, modelYAML))
	}
	late := waiver(approve(omar))
	late.ExpiresAt = at(time.Hour)
	st.put("c1", k8scache.KindComplianceDecision, decisionObject(t, "cd-late", late))
	st.put("c2", k8scache.KindComplianceDecision)

	now := t0
	var timers []time.Duration
	var pending func()
	stopped := 0
	var fired []string
	e := &Expiry{Source: NewSource(st), Clusters: func() []string { return []string{"c1", "c2"} },
		Fire: func(c string) { fired = append(fired, c) }, Now: func() time.Time { return now },
		After: func(d time.Duration, f func()) func() bool {
			timers, pending = append(timers, d), f
			return func() bool { stopped++; return true }
		}}

	if got := e.Arm(); !got.Equal(*at(time.Hour)) || len(timers) != 1 || timers[0] != time.Hour {
		t.Fatalf("Arm = %v, timers %v; want one timer of an hour", got, timers)
	}
	// A nearer waiver in c2 moves the timer; arming again with nothing nearer keeps it.
	st.put("c2", k8scache.KindComplianceDecision, decisionObject(t, "cd-soon", waiver(approve(lina))))
	if got := e.Arm(); !got.Equal(*at(4 * time.Minute)) || len(timers) != 2 || timers[1] != 4*time.Minute || stopped != 1 {
		t.Fatalf("Arm = %v, timers %v, stopped %d; want the timer moved to 4 minutes", got, timers, stopped)
	}
	if e.Arm(); len(timers) != 2 {
		t.Fatalf("timers %v: an Arm with nothing nearer set another timer", timers)
	}
	// It fires at the end of cd-soon: c2 only, then the timer is set to cd-late.
	now = t0.Add(4 * time.Minute)
	pending()
	if len(fired) != 1 || fired[0] != "c2" {
		t.Fatalf("fired %v, want [c2]", fired)
	}
	if len(timers) != 3 || timers[2] != time.Hour-4*time.Minute {
		t.Fatalf("timers %v: want the next timer at the end of cd-late", timers)
	}
	now = t0.Add(time.Hour)
	pending()
	if len(fired) != 2 || fired[1] != "c1" || len(timers) != 3 {
		t.Fatalf("fired %v timers %v: want c1, and no timer once no waiver is left", fired, timers)
	}
	// Stop stops the set timer; a firing after it calls no Fire, and no Arm sets a timer again.
	later := waiver(approve(omar))
	later.ExpiresAt = at(2 * time.Hour)
	st.put("c1", k8scache.KindComplianceDecision, decisionObject(t, "cd-later", later))
	e.Arm()
	e.Stop()
	if !e.Arm().IsZero() || len(timers) != 4 || stopped != 2 {
		t.Fatalf("Arm after Stop: timers %v, stopped %d; want the set timer stopped and no new one, though cd-later is active", timers, stopped)
	}
	now = t0.Add(2 * time.Hour)
	if pending(); len(fired) != 2 || len(timers) != 4 {
		t.Fatalf("a firing after Stop: fired %v, timers %v; want no Fire and no new timer", fired, timers)
	}
}

// TestExpiryObserve: only an event of a decision or a model arms the timer,
// and the change frame of a decision event is of kind decision.
func TestExpiryObserve(t *testing.T) {
	st := store{}
	st.put("c1", k8scache.KindComplianceModel, object(t, modelYAML))
	st.put("c1", k8scache.KindComplianceDecision)
	timers := 0
	e := &Expiry{Source: NewSource(st), Clusters: func() []string { return []string{"c1"} }, Fire: func(string) {},
		Now: func() time.Time { return t0 }, After: func(time.Duration, func()) func() bool { timers++; return func() bool { return true } }}
	st.put("c1", k8scache.KindComplianceDecision, decisionObject(t, "cd-a", waiver(approve(omar))))
	e.Observe("policyreport")
	if timers != 0 {
		t.Fatalf("an event of a report armed the timer")
	}
	e.Observe(k8scache.KindComplianceDecision)
	if timers != 1 {
		t.Fatalf("an event of a decision did not arm the timer")
	}
	if compliance.ChangeKind(k8scache.KindComplianceDecision) != compliance.KindDecision || compliance.ChangeKind(k8scache.KindComplianceModel) != compliance.KindModel || compliance.ChangeKind("policyreport") != compliance.KindFinding {
		t.Fatal("ChangeKind does not give decision, model and finding")
	}
}
