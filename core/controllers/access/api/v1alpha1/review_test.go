package v1alpha1_test

import (
	"strconv"
	"strings"
	"testing"
	"time"

	structuralschema "k8s.io/apiextensions-apiserver/pkg/apiserver/schema"
	"k8s.io/apiextensions-apiserver/pkg/apiserver/schema/pruning"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"

	accessv1 "github.com/openova-io/openova/core/controllers/access/api/v1alpha1"
)

// reviewed is a pod target whose policy is p; a nil p leaves the policy out.
func reviewed(p map[string]any) map[string]any {
	spec := map[string]any{"kind": "pod", "pod": map[string]any{"selector": map[string]any{"app": "api"}}}
	if p != nil {
		spec["policy"] = p
	}
	return spec
}

// mode is a policy whose review has mode m, with the key strokes recorded or not.
func mode(m string, strokes any) map[string]any {
	p := map[string]any{"review": map[string]any{"mode": m}}
	if strokes != nil {
		p["recording"] = map[string]any{"keystrokes": strokes}
	}
	return p
}

// TestTargetReviewRules proves the review mode of a target (ACC-202): absent it
// is advisory, and enforce, which acts on what is typed, is refused unless the
// key strokes are recorded.
func TestTargetReviewRules(t *testing.T) {
	k := readTargetSchema(t)
	dbOff := mode("off", nil)
	dbOff["maxDuration"] = "55m"
	accepted := map[string]struct {
		spec map[string]any
		mode string
	}{
		"no policy":                       {reviewed(nil), "advisory"},
		"a policy without a review":       {reviewed(map[string]any{}), "advisory"},
		"review off":                      {reviewed(mode("off", nil)), "off"},
		"advisory without key strokes":    {reviewed(mode("advisory", false)), "advisory"},
		"enforce with the key strokes":    {reviewed(mode("enforce", true)), "enforce"},
		"a database target, review off":   {map[string]any{"kind": "database", "database": store(nil), "policy": dbOff}, "off"},
		"a machine, enforce with strokes": {map[string]any{"kind": "ssh", "ssh": machine(nil), "policy": mode("enforce", true)}, "enforce"},
	}
	for name, c := range accepted {
		obj := target(c.spec)
		if errs := k.check(obj); len(errs) != 0 {
			t.Errorf("%s: refused: %v", name, errs)
			continue
		}
		var tg accessv1.AccessTarget
		if err := runtime.DefaultUnstructuredConverter.FromUnstructured(obj, &tg); err != nil {
			t.Fatal(err)
		}
		if got := tg.Spec.Policy.Review.Mode; got != c.mode {
			t.Errorf("%s: mode %q after the defaults, want %q", name, got, c.mode)
		}
		if got, want := tg.Reviewed(), c.mode != "off"; got != want {
			t.Errorf("%s: Reviewed() = %v, want %v", name, got, want)
		}
	}
	strokes := "spec.policy.review.mode enforce needs spec.policy.recording.keystrokes true"
	dbEnforce := mode("enforce", nil)
	dbEnforce["maxDuration"] = "55m"
	refused := map[string]struct {
		spec map[string]any
		want string
	}{
		"enforce, recording absent":     {reviewed(mode("enforce", nil)), strokes},
		"enforce, key strokes false":    {reviewed(mode("enforce", false)), strokes},
		"an unknown mode":               {reviewed(mode("audit", nil)), "spec.policy.review.mode"},
		"a mode in upper case":          {reviewed(mode("Off", nil)), "spec.policy.review.mode"},
		"a database target, enforcing":  {map[string]any{"kind": "database", "database": store(nil), "policy": dbEnforce}, strokes},
		"a machine, enforce no strokes": {map[string]any{"kind": "ssh", "ssh": machine(nil), "policy": mode("enforce", nil)}, strokes},
	}
	for name, c := range refused {
		errs := k.check(target(c.spec))
		if len(errs) == 0 {
			t.Errorf("%s: accepted", name)
			continue
		}
		if got := errs.ToAggregate().Error(); !strings.Contains(got, c.want) {
			t.Errorf("%s: refused for another reason, want %q in: %s", name, c.want, got)
		}
	}
}

// sessionCRD is the AccessSession definition as the chart installs it.
const sessionCRD = "../../../../../platform/guacamole/chart/crds/accesssession.yaml"

// finding is a finding the review rules write; mut changes it.
func finding(id string, mut func(f *accessv1.ReviewFinding)) accessv1.ReviewFinding {
	f := accessv1.ReviewFinding{ID: id, RuleID: "history-wiped", Severity: "medium", OffsetSeconds: 12, Clock: accessv1.ClockSession,
		Evidence: "keys", Source: "rule", Excerpt: "history -c", Action: "none"}
	if mut != nil {
		mut(&f)
	}
	return f
}

// disposed is a finding with a reviewer's decision d and comment c.
func disposed(by, d, c string, at metav1.Time) accessv1.ReviewFinding {
	return finding("history-wiped-12", func(f *accessv1.ReviewFinding) {
		f.Disposition = &accessv1.FindingDisposition{By: by, At: at, Decision: d, Comment: c}
	})
}

// TestSessionReviewSchema proves the review the controller writes into a
// session's status, as the Go types put it, is what the definition accepts,
// and that each bound of the definition can fail.
func TestSessionReviewSchema(t *testing.T) {
	k := readSchema(t, sessionCRD)
	at := metav1.NewTime(time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC))
	object := func(r *accessv1.ReviewStatus) map[string]any {
		s := accessv1.AccessSession{
			TypeMeta:   metav1.TypeMeta{APIVersion: "access.openova.io/v1alpha1", Kind: "AccessSession"},
			ObjectMeta: metav1.ObjectMeta{Name: "s-1", Namespace: "acme"},
			Spec: accessv1.AccessSessionSpec{TargetRef: accessv1.LocalRef{Name: "db-1"}, GrantRef: &accessv1.LocalRef{Name: "g-1"},
				Subject: accessv1.Subject{Email: "ana@acme.omani.homes"}, NotAfter: at, Controls: accessv1.SessionControls{Keystrokes: true}},
			Status: accessv1.AccessSessionStatus{Phase: accessv1.PhaseActive, Review: r},
		}
		obj, err := runtime.DefaultUnstructuredConverter.ToUnstructured(&s)
		if err != nil {
			t.Fatal(err)
		}
		return obj
	}
	pending := func(fs ...accessv1.ReviewFinding) *accessv1.ReviewStatus {
		return &accessv1.ReviewStatus{State: accessv1.ReviewStatePending, Verdict: accessv1.Verdict(fs), Findings: fs}
	}
	many := make([]accessv1.ReviewFinding, 0, accessv1.MaxFindings+1)
	for i := range accessv1.MaxFindings + 1 {
		many = append(many, finding("history-wiped-"+strconv.Itoa(i), nil))
	}
	accepted := map[string]*accessv1.ReviewStatus{
		"no review":          nil,
		"one finding":        pending(finding("history-wiped-12", nil)),
		"fifty findings":     pending(many[:accessv1.MaxFindings]...),
		"a disposed finding": pending(disposed("ana@acme.omani.homes", "dismissed", strings.Repeat("c", 300), at)),
		"terminal evidence, no excerpt, an excerpt of 200": pending(finding("history-wiped-12", func(f *accessv1.ReviewFinding) { f.Evidence, f.Excerpt = "terminal", "" }),
			finding("reverse-shell-3", func(f *accessv1.ReviewFinding) {
				f.RuleID, f.Severity, f.Excerpt = "reverse-shell", "critical", strings.Repeat("é", 200)
			})),
		"a summary of 2000, reviewed": {State: accessv1.ReviewStateReviewed, Verdict: "none", Summary: strings.Repeat("s", 2000)},
		"a model's finding on the recording clock": pending(finding("model-42", func(f *accessv1.ReviewFinding) {
			f.RuleID, f.Source, f.Clock, f.OffsetSeconds = "model", "model", accessv1.ClockRecording, 42
		})),
	}
	for name, r := range accepted {
		if errs := k.check(object(r)); len(errs) != 0 {
			t.Errorf("%s: refused: %v", name, errs)
		}
	}
	at0 := "status.review.findings[0]."
	refused := map[string]struct {
		review *accessv1.ReviewStatus
		want   string
	}{
		"fifty-one findings":       {pending(many...), "must have at most 50 items"},
		"one finding twice":        {pending(finding("history-wiped-12", nil), finding("history-wiped-12", nil)), "Duplicate value"},
		"an excerpt of 201":        {pending(finding("history-wiped-12", func(f *accessv1.ReviewFinding) { f.Excerpt = strings.Repeat("a", 201) })), at0 + "excerpt"},
		"an unknown severity":      {pending(finding("history-wiped-12", func(f *accessv1.ReviewFinding) { f.Severity = "severe" })), at0 + "severity"},
		"an unknown evidence":      {pending(finding("history-wiped-12", func(f *accessv1.ReviewFinding) { f.Evidence = "screen" })), at0 + "evidence"},
		"an unknown source":        {pending(finding("history-wiped-12", func(f *accessv1.ReviewFinding) { f.Source = "human" })), at0 + "source"},
		"an unknown clock":         {pending(finding("history-wiped-12", func(f *accessv1.ReviewFinding) { f.Clock = "wall" })), at0 + "clock"},
		"an empty clock":           {pending(finding("history-wiped-12", func(f *accessv1.ReviewFinding) { f.Clock = "" })), at0 + "clock"},
		"an unknown action":        {pending(finding("history-wiped-12", func(f *accessv1.ReviewFinding) { f.Action = "kill" })), at0 + "action"},
		"an id without an offset":  {pending(finding("history-wiped", nil)), at0 + "id"},
		"a negative offset":        {pending(finding("history-wiped-12", func(f *accessv1.ReviewFinding) { f.OffsetSeconds = -1 })), at0 + "offsetSeconds"},
		"a rule id in upper case":  {pending(finding("history-wiped-12", func(f *accessv1.ReviewFinding) { f.RuleID = "History" })), at0 + "ruleId"},
		"an unknown state":         {&accessv1.ReviewStatus{State: "done"}, "status.review.state"},
		"an unknown verdict":       {&accessv1.ReviewStatus{State: "pending", Verdict: "severe"}, "status.review.verdict"},
		"a summary of 2001":        {&accessv1.ReviewStatus{State: "reviewed", Summary: strings.Repeat("s", 2001)}, "status.review.summary"},
		"an unknown decision":      {pending(disposed("ana", "ignored", "", at)), at0 + "disposition.decision"},
		"a comment of 301":         {pending(disposed("ana", "confirmed", strings.Repeat("c", 301), at)), at0 + "disposition.comment"},
		"a disposition without by": {pending(disposed("", "confirmed", "", at)), at0 + "disposition.by"},
	}
	for name, c := range refused {
		errs := k.check(object(c.review))
		if len(errs) == 0 {
			t.Errorf("%s: accepted", name)
			continue
		}
		if got := errs.ToAggregate().Error(); !strings.Contains(got, c.want) {
			t.Errorf("%s: refused for another reason, want %q in: %s", name, c.want, got)
		}
	}
	// A finding written without the key at all: the clock is required, so no
	// reader meets an offset whose start it cannot tell.
	obj := object(pending(finding("history-wiped-12", nil)))
	f0 := obj["status"].(map[string]any)["review"].(map[string]any)["findings"].([]any)[0].(map[string]any)
	delete(f0, "clock")
	if errs := k.check(obj); len(errs) == 0 || !strings.Contains(errs.ToAggregate().Error(), at0+"clock: Required value") {
		t.Errorf("a finding without its clock: %v", errs)
	}
}

// TestVerdictAndCopy proves the verdict is the highest severity among the
// findings, and that a copy of a session shares no finding with the original.
func TestVerdictAndCopy(t *testing.T) {
	sev := func(id, s string) accessv1.ReviewFinding {
		return finding(id, func(f *accessv1.ReviewFinding) { f.Severity = s })
	}
	for want, fs := range map[string][]accessv1.ReviewFinding{
		"none":     nil,
		"low":      {sev("a-1", "low")},
		"high":     {sev("a-1", "low"), sev("a-2", "high"), sev("a-3", "medium")},
		"critical": {sev("a-1", "critical"), sev("a-2", "high")},
	} {
		if got := accessv1.Verdict(fs); got != want {
			t.Errorf("Verdict(%v) = %q, want %q", fs, got, want)
		}
	}
	at := metav1.NewTime(time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC))
	in := &accessv1.AccessSession{Status: accessv1.AccessSessionStatus{Review: &accessv1.ReviewStatus{State: "pending",
		Findings: []accessv1.ReviewFinding{disposed("ana", "confirmed", "", at)}}}}
	out := in.DeepCopy()
	out.Status.Review.State = "reviewed"
	out.Status.Review.Findings[0].Excerpt = "changed"
	out.Status.Review.Findings[0].Disposition.Decision = "dismissed"
	if r := in.Status.Review; r.State != "pending" || r.Findings[0].Excerpt != "history -c" || r.Findings[0].Disposition.Decision != "confirmed" {
		t.Errorf("the copy shares its review with the original: %+v", r)
	}
}

// TestRecordingStatusIsStored proves the definition states every field of a
// sealed recording's status: the API server drops, without an error, a field it
// does not state, and the console would then name too early a day of removal.
func TestRecordingStatusIsStored(t *testing.T) {
	at := metav1.NewTime(time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC))
	obj, err := runtime.DefaultUnstructuredConverter.ToUnstructured(&accessv1.AccessSession{Status: accessv1.AccessSessionStatus{
		Recording: &accessv1.RecordingStatus{State: accessv1.RecordingSealed, Prefix: "p/", ManifestSHA256: "m",
			Streams: []accessv1.RecordingStream{{Name: "screen", Chunks: 1, Bytes: 1, Chain: "c"}}, SealedAt: &at, RetainUntil: &at, LockedUntil: &at}}})
	if err != nil {
		t.Fatal(err)
	}
	recording := map[string]any{"status": map[string]any{"recording": obj["status"].(map[string]any)["recording"]}}
	if dropped := pruning.PruneWithOptions(recording, readSchema(t, sessionCRD).structural, true,
		structuralschema.UnknownFieldPathOptions{TrackUnknownFieldPaths: true}); len(dropped) > 0 {
		t.Errorf("the definition does not state %v", dropped)
	}
}
