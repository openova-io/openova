package evaluators

import (
	"context"
	"strconv"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// application is the Application CR ns/name.
func application(ns, name string) *unstructured.Unstructured {
	return obj("apps.openova.io/v1", "Application", ns, name, map[string]any{"catalyst.openova.io/organization": ns}, map[string]any{}, nil)
}

// The regions of the fixtures.
const (
	regionA = "me-east-215-a-ow1"
	regionB = "me-east-215-b-ow1"
)

// continuum is the Continuum CR ns/name whose spec.applicationRef is ref and
// whose status is status (nil for none). Its spec asks for the Primary the
// status states as desired (regionA when the status states none);
// withSpecDesired sets another.
func continuum(ns, name, ref string, status map[string]any) *unstructured.Unstructured {
	desired := regionA
	if d, ok := status["desiredPrimaryRegion"].(string); ok {
		desired = d
	}
	return obj("dr.openova.io/v1", "Continuum", ns, name, nil,
		map[string]any{"applicationRef": ref, "desiredPrimaryRegion": desired}, status)
}

// withSpecDesired sets spec.desiredPrimaryRegion of cr ("" removes it).
func withSpecDesired(cr *unstructured.Unstructured, region string) *unstructured.Unstructured {
	if region == "" {
		unstructured.RemoveNestedField(cr.Object, "spec", "desiredPrimaryRegion")
		return cr
	}
	_ = unstructured.SetNestedField(cr.Object, region, "spec", "desiredPrimaryRegion")
	return cr
}

// continuumStatus is the status the continuum controller writes: the phase
// ("" for none), converged, the committed Primary regionA, the desired one
// (regionA when converged, as the controller computes converged; regionB when
// not) and the transition record.
func continuumStatus(phase string, converged bool, message string) map[string]any {
	desired := regionB
	if converged {
		desired = regionA
	}
	s := map[string]any{"converged": converged, "primaryRegion": regionA, "desiredPrimaryRegion": desired,
		"transition": map[string]any{"group": "acme-shop", "outcome": "Converged", "message": message}}
	if phase != "" {
		s["phase"] = phase
	}
	return s
}

// judge runs continuity-healthy on the Application acme/shop over the Continuums.
func judge(crs ...*unstructured.Unstructured) []SyntheticReport {
	snap := &fakeSnapshot{by: map[string][]*unstructured.Unstructured{"continuum": crs, "application": {application("acme", "shop")}}}
	return NewContinuityEvaluator(Config{Now: fixedNow}).Evaluate(context.Background(), snap, application("acme", "shop"))
}

// TestContinuityHealthyCombinations is rule C over every phase the CRD allows,
// no phase, and both values of converged, each with its exact sentence. Cells
// the rule does not state are marked refuse: the controller never writes them
// together, and the evaluator still gives them a verdict rather than no row.
func TestContinuityHealthyCombinations(t *testing.T) {
	for _, c := range []struct {
		phase     string
		converged bool
		want      Result
		says      string
		refuse    string // why the rule does not state the cell ("" when it does)
	}{
		{"Healthy", true, ResultPass, "is Healthy and converged on the Primary me-east-215-a-ow1", ""},
		{"Healthy", false, ResultWarn, "is Healthy but not converged: the committed Primary is me-east-215-a-ow1, the desired one me-east-215-b-ow1", "Healthy is written only with an outcome Converged; converged needs the committed Primary to be the desired one"},
		{"Degraded", false, ResultFail, "is Degraded: the peer region is unreachable", ""},
		{"Degraded", true, ResultFail, "is Degraded: the peer region is unreachable", "the controller writes converged only with Healthy"},
		{"Failed", false, ResultFail, "is Failed: the peer region is unreachable", ""},
		{"Failed", true, ResultFail, "is Failed: the peer region is unreachable", "the controller writes converged only with Healthy"},
		{"Pending", false, ResultWarn, "is Pending: the peer region is unreachable", ""},
		{"Pending", true, ResultWarn, "is Pending: the peer region is unreachable", "the controller writes converged only with Healthy"},
		{"Transitioning", false, ResultWarn, "is Transitioning: the peer region is unreachable", ""},
		{"Transitioning", true, ResultWarn, "is Transitioning: the peer region is unreachable", "the controller writes converged only with Healthy"},
		{"Unknown", false, ResultWarn, "is Unknown: the peer region is unreachable", ""},
		{"Unknown", true, ResultWarn, "is Unknown: the peer region is unreachable", "the controller writes converged only with Healthy"},
		{"", false, ResultWarn, "states no phase: the continuum controller has not reported on it", "a Continuum the controller has not reached yet"},
		{"", true, ResultWarn, "states no phase: the continuum controller has not reported on it", "a Continuum the controller has not reached yet"},
	} {
		rows := judge(continuum("acme", "shop", "acme/shop", continuumStatus(c.phase, c.converged, "the peer region is unreachable")))
		if len(rows) != 1 {
			t.Fatalf("phase %q converged %v: %d rows, want 1", c.phase, c.converged, len(rows))
		}
		r := rows[0]
		if want := "the Continuum acme/shop " + c.says; r.Policy != CheckContinuityHealthy || r.Result != c.want || r.Message != want {
			t.Errorf("phase %q converged %v: %s %s %q, want %s %s %q", c.phase, c.converged, r.Policy, r.Result, r.Message, CheckContinuityHealthy, c.want, want)
		}
		if c.refuse != "" {
			t.Logf("refuse cell phase %q converged %v -> %s (%s)", c.phase, c.converged, r.Result, c.refuse)
		}
	}
}

// TestContinuityHealthyDesiredPrimary: the desired Primary is the one the
// status states, the region the controller computes converged against; the
// spec's is read only when the status states none, and such a Continuum is
// not converged whatever status.converged says. The comments name the mutant
// each case catches.
func TestContinuityHealthyDesiredPrimary(t *testing.T) {
	healthy := func(converged bool, committed, desired string) map[string]any {
		s := map[string]any{"phase": "Healthy", "converged": converged,
			"transition": map[string]any{"group": "acme-shop", "outcome": "Converged"}}
		if committed != "" {
			s["primaryRegion"] = committed
		}
		if desired != "" {
			s["desiredPrimaryRegion"] = desired
		}
		return s
	}
	for _, c := range []struct {
		name      string
		cr        *unstructured.Unstructured
		want      Result
		says      string
		converged string
		desired   string
	}{
		// Mutant: the desired Primary read from the spec before the status.
		{"the spec asks for another region than the status states, converged",
			withSpecDesired(continuum("acme", "shop", "acme/shop", healthy(true, regionA, regionA)), regionB),
			ResultPass, "is Healthy and converged on the Primary me-east-215-a-ow1", "true", regionA},
		{"the spec asks for another region than the status states, not converged",
			withSpecDesired(continuum("acme", "shop", "acme/shop", healthy(false, regionA, regionB)), regionA),
			ResultWarn, "is Healthy but not converged: the committed Primary is me-east-215-a-ow1, the desired one me-east-215-b-ow1", "false", regionB},
		// Mutant: Converged without "&& p.Stated", a spec fallback trusted as converged.
		{"the status states no desired Primary, the spec does",
			withSpecDesired(continuum("acme", "shop", "acme/shop", healthy(true, regionA, "")), regionA),
			ResultWarn, "is Healthy but not converged: the committed Primary is me-east-215-a-ow1, and the status names no desired Primary (the spec asks for me-east-215-a-ow1)", "false", regionA},
		{"neither the status nor the spec states a desired Primary",
			withSpecDesired(continuum("acme", "shop", "acme/shop", healthy(false, regionA, "")), ""),
			ResultWarn, "is Healthy but not converged: the committed Primary is me-east-215-a-ow1, and neither the status nor the spec names a desired Primary", "false", ""},
		// Mutant: orNone answering the empty region instead of "(none committed)".
		{"no committed Primary yet",
			continuum("acme", "shop", "acme/shop", healthy(false, "", regionB)),
			ResultWarn, "is Healthy but not converged: the committed Primary is (none committed), the desired one me-east-215-b-ow1", "false", regionB},
	} {
		rows := judge(c.cr)
		if len(rows) != 1 {
			t.Fatalf("%s: %d rows, want 1", c.name, len(rows))
		}
		r := rows[0]
		if want := "the Continuum acme/shop " + c.says; r.Result != c.want || r.Message != want {
			t.Errorf("%s: %s %q, want %s %q", c.name, r.Result, r.Message, c.want, want)
		}
		if r.Properties["converged"] != c.converged || r.Properties["desiredPrimaryRegion"] != c.desired {
			t.Errorf("%s: converged %q desiredPrimaryRegion %q, want %q %q", c.name, r.Properties["converged"], r.Properties["desiredPrimaryRegion"], c.converged, c.desired)
		}
	}
}

// TestContinuityHealthyRow: the row's subject is the Application, its
// evidence the Continuum, and its properties what the Resilience screen
// shows of the group.
func TestContinuityHealthyRow(t *testing.T) {
	rows := judge(continuum("acme", "shop", "acme/shop", continuumStatus("Healthy", true, "")))
	if len(rows) != 1 {
		t.Fatalf("%d rows, want 1", len(rows))
	}
	r := rows[0]
	if r.Resource.APIVersion != "apps.openova.io/v1" || r.Resource.Kind != "Application" || r.Resource.Name != "shop" || r.Namespace != "acme" {
		t.Errorf("subject %s %s %s/%s, want the Application acme/shop", r.Resource.APIVersion, r.Resource.Kind, r.Namespace, r.Resource.Name)
	}
	if r.Evidence == nil || *r.Evidence != (ObjectRef{APIVersion: "dr.openova.io/v1", Kind: "Continuum", Namespace: "acme", Name: "shop"}) {
		t.Errorf("evidence %+v, want the Continuum acme/shop", r.Evidence)
	}
	want := map[string]string{"phase": "Healthy", "converged": "true", "primaryRegion": regionA, "desiredPrimaryRegion": regionA, "group": "acme-shop"}
	for k, v := range want {
		if r.Properties[k] != v {
			t.Errorf("property %s = %q, want %q", k, r.Properties[k], v)
		}
	}
	if !r.Time.Time.Equal(backupNow) || !r.NextChange.IsZero() {
		t.Errorf("time %v next %v, want the clock's time and no next change", r.Time, r.NextChange)
	}
}

// TestContinuityHealthyRefs: the ref names the Application by namespace and
// name; a bare name names one in the Continuum's namespace; spaces around
// the ref are not part of it; a Continuum of another Application, a
// malformed ref and no Continuum leave the Application ungoverned, one skip
// row with no evidence.
func TestContinuityHealthyRefs(t *testing.T) {
	healthy := continuumStatus("Healthy", true, "")
	for _, c := range []struct {
		name   string
		crs    []*unstructured.Unstructured
		result Result
	}{
		{"namespace and name from another namespace", []*unstructured.Unstructured{continuum("continuum", "shop", "acme/shop", healthy)}, ResultPass},
		{"a bare name in the Application's namespace", []*unstructured.Unstructured{continuum("acme", "shop-dr", "shop", healthy)}, ResultPass},
		{"spaces around namespace and name", []*unstructured.Unstructured{continuum("continuum", "shop", " acme/shop\t", healthy)}, ResultPass},
		{"spaces around a bare name", []*unstructured.Unstructured{continuum("acme", "shop-dr", " shop ", healthy)}, ResultPass},
		{"a bare name in another namespace", []*unstructured.Unstructured{continuum("other", "shop", "shop", healthy)}, ResultSkip},
		{"another Application", []*unstructured.Unstructured{continuum("acme", "web", "acme/web", healthy)}, ResultSkip},
		{"the same name in another namespace", []*unstructured.Unstructured{continuum("acme", "shop", "other/shop", healthy)}, ResultSkip},
		{"no ref", []*unstructured.Unstructured{continuum("acme", "shop", "", healthy)}, ResultSkip},
		{"an empty namespace", []*unstructured.Unstructured{continuum("acme", "shop", "/shop", healthy)}, ResultSkip},
		{"an empty name", []*unstructured.Unstructured{continuum("acme", "shop", "acme/", healthy)}, ResultSkip},
		{"three parts", []*unstructured.Unstructured{continuum("acme", "shop", "acme/shop/x", healthy)}, ResultSkip},
		{"no Continuum", nil, ResultSkip},
	} {
		rows := judge(c.crs...)
		if len(rows) != 1 || rows[0].Result != c.result {
			t.Errorf("%s: %+v, want one %s row", c.name, rows, c.result)
			continue
		}
		r := rows[0]
		if c.result == ResultSkip && (r.Evidence != nil || r.Properties != nil ||
			r.Message != "no Continuum governs the Application acme/shop: it has no continuity to judge" ||
			r.Policy != CheckContinuityHealthy || r.Rule != CheckContinuityHealthy || r.Resource.Name != "shop" || r.Namespace != "acme" ||
			!r.Time.Time.Equal(backupNow)) {
			t.Errorf("%s: skip row %+v, want the Application acme/shop with no evidence and the sentence that no Continuum governs it", c.name, r)
		}
	}
}

// TestContinuityHealthyWorstOfSeveral: several Continuums of one Application
// give one row, of the worst of them; ties go to the first by namespace and
// name, whichever is listed first.
func TestContinuityHealthyWorstOfSeveral(t *testing.T) {
	ok := continuum("acme", "a-ok", "acme/shop", continuumStatus("Healthy", true, ""))
	moving := continuum("acme", "b-moving", "acme/shop", continuumStatus("Transitioning", false, "traffic-off"))
	broken := continuum("acme", "c-broken", "acme/shop", continuumStatus("Failed", false, "the data primary did not promote"))
	alsoMoving := continuum("acme", "a-moving", "acme/shop", continuumStatus("Pending", false, ""))
	// lastByName is first by namespace (acme before continuum) and last by name.
	lastByName := continuum("acme", "z-moving", "acme/shop", continuumStatus("Pending", false, ""))
	otherNamespace := continuum("continuum", "a-moving", "acme/shop", continuumStatus("Transitioning", false, "traffic-off"))
	// aaa/z and bbb/a: the namespace decides the tie, where the name would
	// decide it the other way (mutant: keyLess with the namespaces reversed).
	aaaZ := continuum("aaa", "z", "acme/shop", continuumStatus("Pending", false, ""))
	bbbA := continuum("bbb", "a", "acme/shop", continuumStatus("Pending", false, ""))
	for _, c := range []struct {
		name     string
		crs      []*unstructured.Unstructured
		result   Result
		evidence string // namespace/name
	}{
		{"fail over warn and pass", []*unstructured.Unstructured{ok, broken, moving}, ResultFail, "acme/c-broken"},
		{"warn over pass", []*unstructured.Unstructured{moving, ok}, ResultWarn, "acme/b-moving"},
		{"a tie by name, the winner listed last", []*unstructured.Unstructured{moving, alsoMoving, ok}, ResultWarn, "acme/a-moving"},
		{"a tie by name, the winner listed first", []*unstructured.Unstructured{alsoMoving, moving, ok}, ResultWarn, "acme/a-moving"},
		{"a tie by namespace before name, the winner listed last", []*unstructured.Unstructured{otherNamespace, lastByName}, ResultWarn, "acme/z-moving"},
		{"a tie by namespace before name, the winner listed first", []*unstructured.Unstructured{lastByName, otherNamespace}, ResultWarn, "acme/z-moving"},
		{"aaa/z against bbb/a, the winner listed last", []*unstructured.Unstructured{bbbA, aaaZ}, ResultWarn, "aaa/z"},
		{"aaa/z against bbb/a, the winner listed first", []*unstructured.Unstructured{aaaZ, bbbA}, ResultWarn, "aaa/z"},
	} {
		rows := judge(c.crs...)
		if len(rows) != 1 || rows[0].Result != c.result || rows[0].Evidence == nil ||
			rows[0].Evidence.Namespace+"/"+rows[0].Evidence.Name != c.evidence ||
			!strings.Contains(rows[0].Message, "the Continuum "+c.evidence+" ") {
			t.Errorf("%s: %+v, want one %s row with the evidence %s", c.name, rows, c.result, c.evidence)
		}
	}
}

// TestContinuityHealthyOtherObjects: only an Application of apps.openova.io
// has a row; when the Continuums cannot be listed the row is error, the kind
// named unread, never the skip that no Continuum governs the Application.
func TestContinuityHealthyOtherObjects(t *testing.T) {
	e := NewContinuityEvaluator(Config{Now: fixedNow})
	crs := []*unstructured.Unstructured{continuum("acme", "shop", "acme/shop", continuumStatus("Degraded", false, ""))}
	snap := &fakeSnapshot{by: map[string][]*unstructured.Unstructured{"continuum": crs}}
	for _, target := range []*unstructured.Unstructured{
		crs[0],
		obj("argoproj.io/v1alpha1", "Application", "acme", "shop", nil, nil, nil),
		statefulSet("acme", "shop", nil),
		nil,
	} {
		if rows := e.Evaluate(context.Background(), snap, target); rows != nil {
			t.Errorf("target %v: rows %+v, want none", target, rows)
		}
	}
	unread := &fakeSnapshot{by: map[string][]*unstructured.Unstructured{"application": {application("acme", "shop")}}}
	rows := e.Evaluate(context.Background(), unread, application("acme", "shop"))
	if len(rows) != 1 {
		t.Fatalf("Continuums not listed: rows %+v, want one error row", rows)
	}
	if r := rows[0]; r.Result != ResultError || r.Evidence != nil || len(r.Properties) != 1 || r.Properties["unread"] != "continuum" ||
		r.Message != "the kind continuum is unread (kind not registered): the continuity of the Application acme/shop is not measured" ||
		r.Policy != CheckContinuityHealthy || r.Rule != CheckContinuityHealthy || r.Resource.Kind != "Application" || r.Resource.Name != "shop" ||
		r.Namespace != "acme" || !r.Time.Time.Equal(backupNow) {
		t.Errorf("Continuums not listed: %+v, want one error row of the Application acme/shop naming the kind continuum unread", r)
	}
	if rows := e.Evaluate(context.Background(), snap, application("acme", "shop")); len(rows) != 1 || rows[0].Result != ResultFail {
		t.Errorf("the Application acme/shop over a Degraded Continuum: %+v, want one fail", rows)
	}
}

// TestContinuityHealthyAffected: an event of an Application affects itself;
// one of a Continuum affects the Application its ref names; nothing else.
func TestContinuityHealthyAffected(t *testing.T) {
	e := NewContinuityEvaluator(Config{Now: fixedNow})
	shop := SubjectKey{Kind: "application", Namespace: "acme", Name: "shop"}
	for _, c := range []struct {
		name string
		ev   Event
		want []SubjectKey
	}{
		{"an Application", Event{Kind: "application", Object: application("acme", "shop")}, []SubjectKey{shop}},
		{"a Continuum by namespace and name", Event{Kind: "continuum", Object: continuum("continuum", "x", "acme/shop", nil)}, []SubjectKey{shop}},
		{"a Continuum by a bare name", Event{Kind: "continuum", Object: continuum("acme", "x", "shop", nil)}, []SubjectKey{shop}},
		{"a deleted Continuum", Event{Kind: "continuum", Object: continuum("acme", "x", "acme/shop", nil), Deleted: true}, []SubjectKey{shop}},
		{"a Continuum with no ref", Event{Kind: "continuum", Object: continuum("acme", "x", "", nil)}, nil},
		{"another kind", Event{Kind: "statefulset", Object: statefulSet("acme", "shop", nil)}, nil},
		{"no object", Event{Kind: "continuum"}, nil},
	} {
		got := e.Affected(nil, c.ev)
		if len(got) != len(c.want) || (len(got) == 1 && got[0] != c.want[0]) {
			t.Errorf("%s: affected %v, want %v", c.name, got, c.want)
		}
	}
}

// TestEngine_ContinuumEventsJudgeTheApplication: through the engine, the
// Application's row follows its Continuum: a Continuum that turns Degraded
// publishes the fail, and a deleted Continuum turns the row to skip, since
// no Continuum governs the Application any more.
func TestEngine_ContinuumEventsJudgeTheApplication(t *testing.T) {
	app := application("acme", "shop")
	cr := continuum("acme", "shop", "acme/shop", continuumStatus("Healthy", true, ""))
	snap := &fakeSnapshot{by: map[string][]*unstructured.Unstructured{"application": {app}, "continuum": {cr}}}
	rec := &recorder{}
	events := make(chan Event)
	cfg := Config{Logger: quietLogger(), Now: fixedNow}
	_, stop := runEngine(t, cfg, []Evaluator{NewContinuityEvaluator(cfg)}, rec, map[string]*fakeSnapshot{"alpha": snap}, events)
	t.Cleanup(stop)
	settle := func() {
		for range 2 {
			events <- Event{Cluster: "alpha", Kind: "settle"}
		}
	}
	settle()
	if got := rec.Snapshot(); len(got) != 1 || got[0].report.Result != ResultPass || got[0].report.Resource.Name != "shop" || got[0].report.Deleted {
		t.Fatalf("first judgement %s, want one pass of the Application shop", describe(got))
	}

	// A status-only change of the Continuum that leaves the verdict as it
	// was, in the cache and in the event, publishes nothing (mutant: a row
	// that carries a status field outside the verdict, which changes on
	// every status write).
	for i := range 5 {
		moved := cr.DeepCopy()
		_ = unstructured.SetNestedField(moved.Object, int64(i+1), "status", "observedGeneration")
		_ = unstructured.SetNestedField(moved.Object, "the probe "+strconv.Itoa(i)+" answered", "status", "transition", "message")
		snap.by["continuum"] = []*unstructured.Unstructured{moved}
		events <- Event{Cluster: "alpha", Kind: "continuum", Object: moved}
		settle()
	}
	if got := rec.Snapshot()[1:]; len(got) != 0 {
		t.Fatalf("status-only changes of the Continuum published %s, want nothing", describe(got))
	}

	degraded := continuum("acme", "shop", "acme/shop", continuumStatus("Degraded", false, "the peer region is unreachable"))
	snap.by["continuum"] = []*unstructured.Unstructured{degraded}
	events <- Event{Cluster: "alpha", Kind: "continuum", Object: degraded}
	settle()
	if got := rec.Snapshot()[1:]; len(got) != 1 || got[0].report.Result != ResultFail || got[0].report.Resource.Kind != "Application" || got[0].report.Deleted {
		t.Fatalf("a Degraded Continuum published %s, want one fail of the Application shop", describe(got))
	}

	snap.by["continuum"] = nil
	events <- Event{Cluster: "alpha", Kind: "continuum", Object: degraded, Deleted: true}
	settle()
	if got := rec.Snapshot()[2:]; len(got) != 1 || got[0].report.Deleted || got[0].report.Result != ResultSkip ||
		got[0].report.Resource.Name != "shop" || got[0].report.Policy != CheckContinuityHealthy || got[0].report.Evidence != nil {
		t.Fatalf("deleting the Continuum published %s, want the Application shop judged skip with no evidence", describe(got))
	}
}
