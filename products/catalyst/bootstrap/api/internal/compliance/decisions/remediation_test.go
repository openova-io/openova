package decisions

import (
	"strings"
	"testing"
	"time"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/compliance"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/k8scache"
)

// remediation is a request of jane's to fix check multi-replica-drainability
// of the workload web of namespace acme, due one hour after t0.
func remediation() Spec {
	return Spec{Decision: Remediate, Organization: "acme",
		Target:      Target{Check: "multi-replica-drainability", Namespace: "acme", Kind: "Deployment", Name: "web"},
		Reason:      Reason{Code: RemediationReason, Text: "Run two replicas before the next release."},
		RequestedBy: jane, RequestedAt: t0, DueAt: at(time.Hour), Approvals: []Approval{}}
}

// viewOf is the view of a subject of namespace acme with one effective
// result of check multi-replica-drainability ("" for none: not measured).
func viewOf(name string, r compliance.Result) compliance.SubjectView {
	v := compliance.SubjectView{Subject: compliance.Subject{Key: compliance.SubjectKey{Cluster: "c1", Namespace: "acme", Kind: "Deployment", Name: name}}}
	if r != "" {
		v.Results = []compliance.CheckResult{{Check: "multi-replica-drainability", Result: r}}
	}
	return v
}

// TestRemediationState holds one case per row of the table of a
// remediation request and per boundary: resolved by a person, resolved by
// the measurement, overdue from dueAt on (the server's clock), open before.
func TestRemediationState(t *testing.T) {
	byHand := remediation()
	byHand.Revoked = &Revocation{By: omar, At: t0.Add(time.Minute), Note: "The workload is retired this week."}
	noDue := remediation()
	noDue.DueAt = nil
	for name, c := range map[string]struct {
		s    Spec
		now  time.Time
		gone bool
		want string
	}{
		"resolved by a person, before every other row":  {byHand, t0.Add(2 * time.Hour), false, StateResolved},
		"resolved by a person, the finding still there": {byHand, t0, false, StateResolved},
		"resolved: the finding measured gone, past due": {remediation(), t0.Add(2 * time.Hour), true, StateResolved},
		"resolved: the finding measured gone, not due":  {remediation(), t0, true, StateResolved},
		"open one second before dueAt":                  {remediation(), t0.Add(time.Hour - time.Second), false, StateOpen},
		"overdue at now == dueAt":                       {remediation(), t0.Add(time.Hour), false, StateOverdue},
		"overdue with no dueAt":                         {noDue, t0, false, StateOverdue},
	} {
		if got := RemediationState(c.s, c.now, c.gone); got != c.want {
			t.Errorf("%s: RemediationState = %q, want %q", name, got, c.want)
		}
	}
	// State, with no measurement, reads a request as never gone.
	for name, c := range map[string]struct {
		s    Spec
		now  time.Time
		want string
	}{
		"open":     {remediation(), t0, StateOpen},
		"overdue":  {remediation(), t0.Add(time.Hour), StateOverdue},
		"resolved": {byHand, t0, StateResolved},
	} {
		if got := State(c.s, oneApproval, c.now); got != c.want {
			t.Errorf("State of a request %s: %q, want %q", name, got, c.want)
		}
	}
}

// TestGone: the finding is gone only when the region is delivered and every
// subject inside the target passes or is not applicable, or none is left;
// nothing measured is never gone.
func TestGone(t *testing.T) {
	other := compliance.SubjectView{Subject: compliance.Subject{Key: compliance.SubjectKey{Cluster: "c1", Namespace: "beta", Kind: "Deployment", Name: "web"}},
		Results: []compliance.CheckResult{{Check: "multi-replica-drainability", Result: compliance.Fail}}}
	for name, c := range map[string]struct {
		delivered bool
		views     []compliance.SubjectView
		want      bool
	}{
		"pass":                                   {true, []compliance.SubjectView{viewOf("web", compliance.Pass)}, true},
		"not applicable":                         {true, []compliance.SubjectView{viewOf("web", compliance.NA)}, true},
		"the workload is gone":                   {true, nil, true},
		"a subject outside the target fails":     {true, []compliance.SubjectView{viewOf("web", compliance.Pass), other, viewOf("db", compliance.Fail)}, true},
		"the region is not delivered":            {false, []compliance.SubjectView{viewOf("web", compliance.Pass)}, false},
		"the region is not delivered, none left": {false, nil, false},
		"fail":                                   {true, []compliance.SubjectView{viewOf("web", compliance.Fail)}, false},
		"warn":                                   {true, []compliance.SubjectView{viewOf("web", compliance.Warn)}, false},
		"waived: the waiver hides the engine":    {true, []compliance.SubjectView{viewOf("web", compliance.Waived)}, false},
		"exempt":                                 {true, []compliance.SubjectView{viewOf("web", compliance.Exempt)}, false},
		"not measured":                           {true, []compliance.SubjectView{viewOf("web", "")}, false},
	} {
		if got := Gone(c.delivered, c.views, remediation()); got != c.want {
			t.Errorf("%s: Gone = %v, want %v", name, got, c.want)
		}
	}
	ns := remediation()
	ns.Target.Kind, ns.Target.Name = "", ""
	if Gone(true, []compliance.SubjectView{viewOf("web", compliance.Pass), viewOf("db", compliance.Fail)}, ns) {
		t.Error("a request of a namespace is gone while one of its workloads fails")
	}
}

// measures is a Measure of one region whose answer and views the test sets.
type measures struct {
	state string
	views []compliance.SubjectView
}

func (m measures) Region(string) compliance.RegionAnswer {
	return compliance.RegionAnswer{State: m.state}
}
func (m measures) Subjects(string) []compliance.SubjectView { return m.views }

// TestStateInMeasure: a region whose findings are not delivered measures
// nothing, so a request read there stays open even when it lists no subject;
// a delivered region with none left resolves it.
func TestStateInMeasure(t *testing.T) {
	d := Decision{Name: "cd-r", Spec: remediation()}
	for name, c := range map[string]struct {
		m    Measure
		want string
	}{
		"not delivered, no subject": {measures{state: compliance.RegionNotKnown}, StateOpen},
		"no measurement":            {nil, StateOpen},
		"delivered, none left":      {measures{state: compliance.RegionDelivered}, StateResolved},
		"delivered, still failing":  {measures{state: compliance.RegionDelivered, views: []compliance.SubjectView{viewOf("web", compliance.Fail)}}, StateOpen},
	} {
		m := c.m
		if got := stateIn(d, oneApproval, t0, once(func() measured { return measureOf(m, "c1") })); got != c.want {
			t.Errorf("%s: %q, want %q", name, got, c.want)
		}
	}
}

// TestSourceStates: the state of each decision of a cluster at now, by
// name, read with the policy of that cluster's model; a remediation request
// is resolved only by a delivered measurement of that cluster.
func TestSourceStates(t *testing.T) {
	revoked := waiver(approve(omar))
	revoked.Revoked = &Revocation{By: omar, At: t0}
	due := remediation()
	due.Target.Name = "db"
	st := store{}
	st.put("c1", k8scache.KindComplianceModel, object(t, modelYAML))
	st.put("c1", k8scache.KindComplianceDecision,
		decisionObject(t, "cd-a", waiver(approve(omar))), decisionObject(t, "cd-b", waiver()),
		decisionObject(t, "cd-c", revoked), decisionObject(t, "cd-d", remediation()), decisionObject(t, "cd-e", due))
	st.put("c2", k8scache.KindComplianceDecision) // read: no decision
	src := NewSource(st)
	gone := measures{state: compliance.RegionDelivered, views: []compliance.SubjectView{viewOf("web", compliance.Pass), viewOf("db", compliance.Fail)}}
	for name, c := range map[string]struct {
		cluster string
		m       Measure
		now     time.Time
		want    string
	}{
		"no measurement":                {"c1", nil, t0, "active,pending,revoked,open,open"},
		"web measured gone":             {"c1", gone, t0, "active,pending,revoked,resolved,open"},
		"web gone, not delivered":       {"c1", measures{state: compliance.RegionNotKnown, views: gone.views}, t0, "active,pending,revoked,open,open"},
		"at the waivers' end, past due": {"c1", gone, t0.Add(time.Hour), "expired,expired,revoked,resolved,overdue"},
		"a cluster with no decision":    {"c2", gone, t0, ""},
	} {
		states, err := src.States(c.cluster, c.m, c.now)
		if got := strings.Join(states, ","); err != nil || got != c.want {
			t.Errorf("%s: %s (%v), want %s", name, got, err, c.want)
		}
	}
	noModel := store{}
	noModel.put("c1", k8scache.KindComplianceDecision, decisionObject(t, "cd-a", waiver(approve(omar))))
	if got, err := NewSource(noModel).States("c1", nil, t0); err != nil || len(got) != 1 || got[0] != StatePending {
		t.Errorf("a waiver of a cluster with no model: %v (%v), want pending", got, err)
	}
	// Decisions not read are an error, never a cluster with none: a cluster
	// the store does not hold, no store at all, and a decision that does not
	// parse (Decisions still lists the others).
	bad := decisionObject(t, "cd-x", waiver())
	bad.Object["spec"] = map[string]any{"approvals": "not a list"}
	st.put("c4", k8scache.KindComplianceDecision, decisionObject(t, "cd-a", waiver()), bad)
	for name, c := range map[string]struct {
		s       *Source
		cluster string
	}{"a cluster the store does not hold": {src, "c3"}, "no store": {NewSource(nil), "c3"}, "a decision that does not parse": {src, "c4"}} {
		if got, err := c.s.States(c.cluster, gone, t0); err == nil || got != nil {
			t.Errorf("%s: %v, %v; want an error", name, got, err)
		}
	}
	if got := src.Decisions("c4"); len(got) != 1 || got[0].Name != "cd-a" {
		t.Errorf("the decisions of c4: %v, want cd-a alone", got)
	}
}

// TestFailing: a request is made of a finding that is there.
func TestFailing(t *testing.T) {
	for name, c := range map[string]struct {
		views []compliance.SubjectView
		want  bool
	}{
		"fail":                           {[]compliance.SubjectView{viewOf("web", compliance.Fail)}, true},
		"warn":                           {[]compliance.SubjectView{viewOf("web", compliance.Warn)}, true},
		"pass":                           {[]compliance.SubjectView{viewOf("web", compliance.Pass)}, false},
		"waived":                         {[]compliance.SubjectView{viewOf("web", compliance.Waived)}, false},
		"not measured":                   {[]compliance.SubjectView{viewOf("web", "")}, false},
		"another workload fails":         {[]compliance.SubjectView{viewOf("db", compliance.Fail)}, false},
		"no subject":                     {nil, false},
		"one of two inside target fails": {[]compliance.SubjectView{viewOf("db", compliance.Pass), viewOf("web", compliance.Fail)}, true},
	} {
		if got := Failing(c.views, remediation()); got != c.want {
			t.Errorf("%s: Failing = %v, want %v", name, got, c.want)
		}
	}
}

// TestAdmitRemediation holds the two rules of a remediation request (rules 5
// and 6 of the admission policy) and dueAt in rule 1, each shown to refuse.
func TestAdmitRemediation(t *testing.T) {
	old := remediation()
	changed := func(f func(*Spec)) Spec {
		s := remediation()
		f(&s)
		return s
	}
	resolved := changed(func(s *Spec) { s.Revoked = &Revocation{By: omar, At: t0, Note: "The workload is retired this week."} })
	for name, c := range map[string]struct {
		old  *Spec
		next Spec
		want string
	}{
		"create":                              {nil, remediation(), ""},
		"resolve by hand":                     {&old, resolved, ""},
		"rule 1: dueAt moves":                 {&old, changed(func(s *Spec) { s.DueAt = at(365 * 24 * time.Hour) }), "immutable"},
		"rule 1: dueAt is removed":            {&old, changed(func(s *Spec) { s.DueAt = nil }), "immutable"},
		"rule 1: the resolution is removed":   {&resolved, remediation(), "immutable"},
		"rule 1: a waiver becomes a request":  {func() *Spec { s := waiver(); return &s }(), remediation(), "immutable"},
		"rule 5: no dueAt":                    {nil, changed(func(s *Spec) { s.DueAt = nil }), "due"},
		"rule 5: dueAt == requestedAt":        {nil, changed(func(s *Spec) { s.DueAt = at(0) }), "due"},
		"rule 5: dueAt before requestedAt":    {nil, changed(func(s *Spec) { s.DueAt = at(-time.Hour) }), "due"},
		"rule 6: a request with expiresAt":    {nil, changed(func(s *Spec) { s.ExpiresAt = at(time.Hour) }), "remediation"},
		"rule 6: a request with an approval":  {nil, changed(func(s *Spec) { s.Approvals = []Approval{approve(omar)} }), "remediation"},
		"rule 6: a waiver with dueAt":         {nil, func() Spec { s := waiver(); s.DueAt = at(time.Hour); return s }(), "remediation"},
		"rule 6: an approval added on update": {&old, changed(func(s *Spec) { s.Approvals = []Approval{approve(omar)} }), "remediation"},
		"rule 6: a waiver given dueAt later":  {func() *Spec { s := waiver(); return &s }(), func() Spec { s := waiver(); s.DueAt = at(time.Hour); return s }(), "immutable"},
	} {
		err := Admit(c.old, c.next)
		if (c.want == "") != (err == nil) || (err != nil && !strings.HasPrefix(err.Error(), c.want)) {
			t.Errorf("%s: Admit = %v, want %q", name, err, c.want)
		}
	}
}

// TestParseRemediation: a request's dueAt survives Object and Parse, and a
// waiver written before dueAt existed parses with none.
func TestParseRemediation(t *testing.T) {
	got, err := Parse(decisionObject(t, "cd-r", remediation()))
	if err != nil || got.Spec.Decision != Remediate || got.Spec.DueAt == nil || !got.Spec.DueAt.Equal(*at(time.Hour)) || got.Spec.ExpiresAt != nil {
		t.Fatalf("Parse(Object(request)) = %+v, %v", got.Spec, err)
	}
	if w, err := Parse(decisionObject(t, "cd-w", waiver())); err != nil || w.Spec.DueAt != nil {
		t.Fatalf("a waiver: %+v, %v; want no dueAt", w.Spec, err)
	}
}

// TestNextChangeDue: the dueAt of a request open at now is a change the
// one timer of Expiry fires at (no timer of its own); an overdue or a
// resolved request has none.
func TestNextChangeDue(t *testing.T) {
	st := store{}
	st.put("c1", k8scache.KindComplianceModel, object(t, modelYAML))
	active := waiver(approve(omar))
	active.ExpiresAt = at(2 * time.Hour)
	byHand := remediation()
	byHand.DueAt = at(30 * time.Minute)
	byHand.Revoked = &Revocation{By: omar, At: t0, Note: "The workload is retired this week."}
	st.put("c1", k8scache.KindComplianceDecision, decisionObject(t, "cd-a", active), decisionObject(t, "cd-r", remediation()), decisionObject(t, "cd-x", byHand))
	s := NewSource(st)
	for _, c := range []struct {
		now  time.Time
		want time.Time
	}{
		{t0, *at(time.Hour)},                    // the open request falls due before the waiver ends
		{t0.Add(time.Hour), *at(2 * time.Hour)}, // overdue: its due is past; the waiver's end is next
		{t0.Add(2 * time.Hour), time.Time{}},    // nothing changes any more
	} {
		if got := s.NextChange("c1", c.now); !got.Equal(c.want) {
			t.Errorf("NextChange at %v = %v, want %v", c.now, got, c.want)
		}
	}
}
