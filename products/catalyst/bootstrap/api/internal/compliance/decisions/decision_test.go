package decisions

import (
	"errors"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/yaml"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/compliance"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/k8scache"
)

var t0 = time.Date(2026, 11, 20, 9, 0, 0, 0, time.UTC)

func at(d time.Duration) *time.Time { t := t0.Add(d); return &t }

var (
	jane = Identity{Email: "jane@example.org", Name: "Jane Roe"}
	omar = Identity{Email: "omar@example.org", Name: "Omar Said"}
	lina = Identity{Email: "lina@example.org", Name: "Lina Haddad"}
)

func waiver(approvals ...Approval) Spec {
	return Spec{Decision: Waive, Organization: "acme", Target: Target{Check: "multi-replica-drainability", Namespace: "acme"},
		Reason: Reason{Code: "fix-scheduled", Text: "The second replica ships with the next release."}, RequestedBy: jane,
		RequestedAt: t0, ExpiresAt: at(4 * time.Minute), Approvals: approvals}
}

func approve(by Identity) Approval {
	return Approval{By: by, At: t0.Add(time.Minute), Verdict: VerdictApprove}
}

var oneApproval = Policy{Loaded: true, Configured: true, RequiredApprovals: 1, MaxDays: 90}

// TestState holds one case per row of the state table and per boundary.
func TestState(t *testing.T) {
	two := oneApproval
	two.RequiredApprovals = 2
	revoked := waiver(approve(omar))
	revoked.Revoked = &Revocation{By: omar, At: t0.Add(2 * time.Minute)}
	noExpiry := waiver(approve(omar))
	noExpiry.ExpiresAt = nil
	upper := waiver(Approval{By: Identity{Email: "JANE@example.org"}, At: t0, Verdict: VerdictApprove})
	for name, c := range map[string]struct {
		s    Spec
		p    Policy
		now  time.Time
		want string
	}{
		"revoked, before every other row":           {revoked, oneApproval, t0, StateRevoked},
		"rejected by one approver":                  {waiver(approve(omar), Approval{By: lina, At: t0, Verdict: VerdictReject}), oneApproval, t0, StateRejected},
		"pending with no approval":                  {waiver(), oneApproval, t0, StatePending},
		"pending: the requester's approval is none": {upper, oneApproval, t0, StatePending},
		"pending: one person twice is one approval": {waiver(approve(omar), approve(omar)), two, t0, StatePending},
		"pending: the model has no waivers block":   {waiver(approve(omar)), Policy{Loaded: true}, t0, StatePending},
		"pending, expired at now == expiresAt":      {waiver(), oneApproval, t0.Add(4 * time.Minute), StateExpired},
		"active one second before expiresAt":        {waiver(approve(omar)), oneApproval, t0.Add(4*time.Minute - time.Second), StateActive},
		"expired at now == expiresAt":               {waiver(approve(omar)), oneApproval, t0.Add(4 * time.Minute), StateExpired},
		"expired with no expiresAt":                 {noExpiry, oneApproval, t0, StateExpired},
		"active with two distinct approvers of two": {waiver(approve(omar), approve(lina)), two, t0, StateActive},
		"a decision of another kind has no state":   {Spec{Decision: "remediate"}, oneApproval, t0, ""},
	} {
		if got := State(c.s, c.p, c.now); got != c.want {
			t.Errorf("%s: State = %q, want %q", name, got, c.want)
		}
	}
}

func TestCovers(t *testing.T) {
	web := compliance.SubjectKey{Cluster: "c1", Namespace: "acme", Kind: "Deployment", Name: "web"}
	db := compliance.SubjectKey{Cluster: "c1", Namespace: "acme", Kind: "StatefulSet", Name: "db"}
	other := compliance.SubjectKey{Cluster: "c1", Namespace: "beta", Kind: "Deployment", Name: "web"}
	ns := waiver()
	one := waiver()
	one.Target.Kind, one.Target.Name = "deployment", "web"
	all := waiver()
	all.Organization, all.Target.Namespace = "", ""
	for name, c := range map[string]struct {
		s     Spec
		k     compliance.SubjectKey
		check string
		want  bool
	}{
		"the namespace holds the subject":        {ns, db, "multi-replica-drainability", true},
		"another namespace":                      {ns, other, "multi-replica-drainability", false},
		"another check":                          {ns, web, "probes-present", false},
		"the workload, the kind in another case": {one, web, "multi-replica-drainability", true},
		"another workload of the namespace":      {one, db, "multi-replica-drainability", false},
		"no organization and no namespace: all":  {all, other, "multi-replica-drainability", true},
	} {
		if got := c.s.Covers(c.k, c.check); got != c.want {
			t.Errorf("%s: Covers = %v, want %v", name, got, c.want)
		}
	}
}

// TestAdmit holds the four rules of the admission policy, each shown to refuse.
func TestAdmit(t *testing.T) {
	old := waiver(approve(omar))
	revoked := waiver(approve(omar))
	revoked.Revoked = &Revocation{By: omar, At: t0}
	changed := func(f func(*Spec)) Spec {
		s := waiver(approve(omar))
		s.Approvals = append([]Approval{}, s.Approvals...)
		f(&s)
		return s
	}
	for name, c := range map[string]struct {
		old  *Spec
		next Spec
		want string
	}{
		"create":                           {nil, waiver(), ""},
		"append an approval":               {&old, changed(func(s *Spec) { s.Approvals = append(s.Approvals, approve(lina)) }), ""},
		"revoke":                           {&old, changed(func(s *Spec) { s.Revoked = &Revocation{By: omar, At: t0} }), ""},
		"rule 1: the target changes":       {&old, changed(func(s *Spec) { s.Target.Namespace = "beta" }), "immutable"},
		"rule 1: the requester changes":    {&old, changed(func(s *Spec) { s.RequestedBy = lina }), "immutable"},
		"rule 1: expiresAt moves out":      {&old, changed(func(s *Spec) { s.ExpiresAt = at(365 * 24 * time.Hour) }), "immutable"},
		"rule 1: expiresAt is removed":     {&old, changed(func(s *Spec) { s.ExpiresAt = nil }), "immutable"},
		"rule 1: a revocation is removed":  {&revoked, changed(func(s *Spec) {}), "immutable"},
		"rule 1: a revocation is changed":  {&revoked, changed(func(s *Spec) { s.Revoked = &Revocation{By: lina, At: t0} }), "immutable"},
		"rule 1: a revocation is kept":     {&revoked, changed(func(s *Spec) { s.Revoked = &Revocation{By: omar, At: t0} }), ""},
		"rule 2: an approval is removed":   {&old, changed(func(s *Spec) { s.Approvals = nil }), "append-only"},
		"rule 2: an approval is rewritten": {&old, changed(func(s *Spec) { s.Approvals[0].Verdict = VerdictReject }), "append-only"},
		"rule 3: the requester approves":   {nil, waiver(Approval{By: Identity{Email: "Jane@Example.ORG"}, At: t0, Verdict: VerdictApprove}), "self-approval"},
		"rule 4: no expiresAt":             {nil, changed(func(s *Spec) { s.ExpiresAt = nil; s.Approvals = nil }), "expiry"},
		"rule 4: expiresAt == requestedAt": {nil, changed(func(s *Spec) { s.ExpiresAt = at(0); s.Approvals = nil }), "expiry"},
	} {
		err := Admit(c.old, c.next)
		if (c.want == "") != (err == nil) || (err != nil && !strings.HasPrefix(err.Error(), c.want)) {
			t.Errorf("%s: Admit = %v, want %q", name, err, c.want)
		}
	}
}

// modelYAML is a ComplianceModel the loader of package compliance accepts:
// two checks of the engine on one axis, and the waivers block.
const modelYAML = `apiVersion: compliance.openova.io/v1alpha1
kind: ComplianceModel
metadata: {name: default}
spec:
  version: "1.0.0"
  levels: [{name: L2, min: 50}, {name: L1, min: 0}]
  mandatoryCap: {value: 74, environmentTypes: [prod]}
  severityWeights: {critical: 8, high: 4, medium: 2, low: 1}
  groups: [{id: run, title: Build and run, weight: 1}]
  axes: [{id: reliability, title: Reliability, group: run, type: checks, naText: Nothing to measure.}]
  checks:
    - {id: multi-replica-drainability, title: Two replicas, source: kyverno, axis: reliability, severity: medium, ownerSide: organization, valuesKey: multiReplica, description: Two replicas., remediation: Set spec.replicas to two or more.}
    - {id: probes-present, title: Probes, source: kyverno, axis: reliability, severity: high, ownerSide: organization, valuesKey: probes, waivable: false, description: Probes., remediation: Add a readiness probe to every container.}
  exemptions: []
  waivers: {requiredApprovals: 1, maxDays: 90, reasonCodes: [fix-scheduled, accepted-risk]}
`

func object(t *testing.T, text string) *unstructured.Unstructured {
	t.Helper()
	m := map[string]interface{}{}
	if err := yaml.Unmarshal([]byte(text), &m); err != nil {
		t.Fatal(err)
	}
	return &unstructured.Unstructured{Object: m}
}

func decisionObject(t *testing.T, name string, s Spec) *unstructured.Unstructured {
	t.Helper()
	o, err := Decision{Name: name, Spec: s}.Object()
	if err != nil {
		t.Fatal(err)
	}
	return o
}

func TestPolicyOf(t *testing.T) {
	p := PolicyOf(object(t, modelYAML))
	if !p.Loaded || !p.Configured || p.RequiredApprovals != 1 || p.MaxDays != 90 || strings.Join(p.ReasonCodes, ",") != "fix-scheduled,accepted-risk" {
		t.Fatalf("PolicyOf = %+v", p)
	}
	if !p.Checks["multi-replica-drainability"].Waivable || p.Checks["probes-present"].Waivable {
		t.Fatalf("checks: %+v (waivable is true when absent, false when false)", p.Checks)
	}
	bare := object(t, strings.Replace(modelYAML, "  waivers: {requiredApprovals: 1, maxDays: 90, reasonCodes: [fix-scheduled, accepted-risk]}\n", "", 1))
	if p := PolicyOf(bare); !p.Loaded || p.Configured {
		t.Fatalf("a model with no waivers block: %+v, want loaded and not configured", p)
	}
	if p := PolicyOf(nil); p.Loaded {
		t.Fatalf("no model: %+v, want not loaded", p)
	}
}

// TestParseRoundTrip: Object and Parse are inverse, and an object of another
// kind is refused.
func TestParseRoundTrip(t *testing.T) {
	s := waiver(approve(omar))
	got, err := Parse(decisionObject(t, "cd-01jcdz7k9m3q4t5v6w7x8y9z0a", s))
	if err != nil || got.Name != "cd-01jcdz7k9m3q4t5v6w7x8y9z0a" || got.Spec.Target != s.Target || !got.Spec.ExpiresAt.Equal(*s.ExpiresAt) || len(got.Spec.Approvals) != 1 {
		t.Fatalf("Parse(Object) = %+v, %v", got, err)
	}
	if _, err := Parse(object(t, modelYAML)); err == nil {
		t.Fatal("a ComplianceModel parsed as a decision")
	}
}

// TestKindRegistered pins the informer kind: the GVR of
// platform/kyverno-policies/chart/crds/compliancedecision.yaml, cluster-scoped
// and Optional, since the definition exists only with the policy Blueprint.
func TestKindRegistered(t *testing.T) {
	want := schema.GroupVersionResource{Group: "compliance.openova.io", Version: "v1alpha1", Resource: "compliancedecisions"}
	for _, k := range k8scache.DefaultKinds {
		if k.Name == k8scache.KindComplianceDecision {
			if k.GVR != want || k.Namespaced || !k.Optional {
				t.Fatalf("%s: %+v, want %v, cluster-scoped, Optional", k.Name, k, want)
			}
			return
		}
	}
	t.Fatalf("no default kind %q", k8scache.KindComplianceDecision)
}

// store is the informer store of a test: objects by cluster and kind.
type store map[string]map[string][]*unstructured.Unstructured

func (s store) List(cluster, kind string, _ labels.Selector) ([]*unstructured.Unstructured, time.Duration, error) {
	objs, ok := s[cluster][kind]
	if !ok {
		return nil, 0, errors.New("the store does not hold " + kind + " of " + cluster)
	}
	return objs, 0, nil
}

func (s store) put(cluster, kind string, objs ...*unstructured.Unstructured) {
	if s[cluster] == nil {
		s[cluster] = map[string][]*unstructured.Unstructured{}
	}
	s[cluster][kind] = append([]*unstructured.Unstructured{}, objs...)
}

// clock is a Resolver whose Now the test sets.
type clock struct{ now time.Time }

func (c *clock) TopOwner(cluster, namespace, kind, name string) compliance.SubjectKey {
	return compliance.SubjectKey{Cluster: cluster, Namespace: namespace, Kind: kind, Name: name}
}
func (c *clock) Subject(k compliance.SubjectKey) compliance.Subject {
	return compliance.Subject{Key: k, Organization: "acme", Exposure: "other"}
}
func (c *clock) Now() time.Time { return c.now }

// report is an adapter whose every event gives the findings of the test, in
// the cluster of the event.
type report []compliance.Finding

func (report) Kinds() []string { return []string{"testreport"} }
func (r report) Apply(ev k8scache.Event, _ compliance.Resolver) []compliance.Finding {
	out := append([]compliance.Finding{}, r...)
	for i := range out {
		out[i].Subject.Cluster = ev.Cluster
	}
	return out
}

// TestReadModelWaived: an active waiver gives its subject the result waived
// for its check and nothing else; the waived check leaves the denominator and
// never raises the numerator (rule 5, CMP-G04); a pending or an expired
// waiver, a check that is not waivable, and another cluster keep fail.
func TestReadModelWaived(t *testing.T) {
	web := compliance.SubjectKey{Cluster: "c1", Namespace: "acme", Kind: "Deployment", Name: "web"}
	st := store{}
	st.put("c1", k8scache.KindComplianceModel, object(t, modelYAML))
	st.put("c2", k8scache.KindComplianceModel, object(t, modelYAML))
	st.put("c2", k8scache.KindComplianceDecision)
	ck := &clock{now: t0.Add(time.Minute)}
	findings := report{
		{Check: "multi-replica-drainability", Source: compliance.SourceKyverno, Subject: web, Result: compliance.Fail},
		{Check: "probes-present", Source: compliance.SourceKyverno, Subject: web, Result: compliance.Pass},
	}
	rm := compliance.NewReadModel(nil, ck, findings).ReadModelsFrom(st).WaiversFrom(NewSource(st))
	if !rm.Handles(k8scache.KindComplianceDecision) {
		t.Fatal("the read model with a waiver source does not handle the decision kind")
	}
	rm.Apply(k8scache.Event{Cluster: "c1", Kind: "testreport", Object: object(t, "kind: TestReport\nmetadata: {name: r, namespace: acme}\n")})
	axis := func(cluster string) (num, den int, c compliance.Counts, result compliance.Result) {
		k := web
		k.Cluster = cluster
		v, ok := rm.Subject(k)
		if !ok {
			t.Fatal("the subject has no view")
		}
		for _, r := range v.Results {
			if r.Check == "multi-replica-drainability" {
				result = r.Result
			}
		}
		if len(v.Posture.Axes) > 0 {
			num, den = v.Posture.Axes[0].Num, v.Posture.Axes[0].Den
		}
		return num, den, v.Posture.Counts, result
	}
	num0, den0, _, r0 := axis("c1")
	if r0 != compliance.Fail || num0 != 4 || den0 != 6 {
		t.Fatalf("with no decision: %s, num %d den %d; want fail, 4 and 6", r0, num0, den0)
	}
	for name, c := range map[string]struct {
		s    Spec
		want compliance.Result
	}{
		"pending":              {waiver(), compliance.Fail},
		"active":               {waiver(approve(omar)), compliance.Waived},
		"expired":              {func() Spec { s := waiver(approve(omar)); s.ExpiresAt = at(30 * time.Second); return s }(), compliance.Fail},
		"another namespace":    {func() Spec { s := waiver(approve(omar)); s.Target.Namespace = "beta"; return s }(), compliance.Fail},
		"a check not waivable": {func() Spec { s := waiver(approve(omar)); s.Target.Check = "probes-present"; return s }(), compliance.Fail},
	} {
		st.put("c1", k8scache.KindComplianceDecision, decisionObject(t, "cd-test", c.s))
		rm.Apply(k8scache.Event{Cluster: "c1", Kind: k8scache.KindComplianceDecision, Object: decisionObject(t, "cd-test", c.s)})
		num, den, counts, r := axis("c1")
		if r != c.want {
			t.Errorf("%s: result %s, want %s", name, r, c.want)
		}
		if c.want == compliance.Waived && (num != num0 || den != den0-2 || counts.Waived != 1 || counts.Fail != 0) {
			t.Errorf("%s: num %d den %d %+v; want num %d (the numerator never rises), den %d (waived leaves the denominator), one waived, no fail", name, num, den, counts, num0, den0-2)
		}
		if c.want == compliance.Fail && (num != num0 || den != den0 || counts.Waived != 0) {
			t.Errorf("%s: num %d den %d waived %d; want the scores with no decision", name, num, den, counts.Waived)
		}
	}
	// The active waiver of c1 changes nothing in c2: each region reads its own cluster.
	st.put("c1", k8scache.KindComplianceDecision, decisionObject(t, "cd-test", waiver(approve(omar))))
	rm.Apply(k8scache.Event{Cluster: "c2", Kind: "testreport", Object: object(t, "kind: TestReport\nmetadata: {name: r, namespace: acme}\n")})
	if _, _, _, r := axis("c2"); r != compliance.Fail {
		t.Errorf("c2: %s, want fail: the waiver cached from c1 is not in c2", r)
	}
	if _, _, _, r := axis("c1"); r != compliance.Waived {
		t.Errorf("c1: %s, want waived", r)
	}
}

// TestNextChange: the nearest expiresAt after now of a waiver active at now;
// none of a pending one (its end changes no result), nor of a final one.
func TestNextChange(t *testing.T) {
	st := store{}
	st.put("c1", k8scache.KindComplianceModel, object(t, modelYAML))
	far := waiver(approve(omar))
	far.ExpiresAt = at(time.Hour)
	rejected := waiver(Approval{By: omar, At: t0, Verdict: VerdictReject})
	rejected.ExpiresAt = at(time.Second)
	st.put("c1", k8scache.KindComplianceDecision, decisionObject(t, "cd-a", far), decisionObject(t, "cd-b", waiver()), decisionObject(t, "cd-c", rejected))
	s := NewSource(st)
	if got := s.NextChange("c1", t0); !got.Equal(*at(time.Hour)) {
		t.Fatalf("NextChange = %v, want the active waiver's expiry %v, not the pending one's", got, at(time.Hour))
	}
	if got := s.NextChange("c1", t0.Add(time.Hour)); !got.IsZero() {
		t.Fatalf("NextChange at the active waiver's expiry = %v, want zero", got)
	}
	if got := s.NextChange("c2", t0); !got.IsZero() {
		t.Fatalf("a cluster the store does not hold: %v, want zero", got)
	}
}
