package intent

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
)

// decision is a decision of kind about acme, numbered seq.
func decision(kind string, seq int64) Decision {
	return Decision{DecisionID: "dec-" + kind, Sequence: seq, Organization: "acme", Decision: kind, Reason: "invoice 7 is overdue", Actor: "system:serviceaccount:chargeback:chargeback"}
}

// Each decision sets the fields of its mapping and nothing else of the spec,
// records its identifier and sequence on the file, and commits once with the
// trailer Decision-Id, Via event by default.
func TestApplyEntitlementDecisionSetsTheFieldsOfEachDecision(t *testing.T) {
	until := time.Date(2026, 11, 1, 4, 0, 0, 0, time.FixedZone("Muscat", 4*3600))
	start := organization("acme")
	start.Object["spec"].(map[string]interface{})["suspendReason"] = "an older reason"
	start.Object["spec"].(map[string]interface{})["overageStopReason"] = "an older stop"
	cases := []struct {
		dec   Decision
		set   map[string]interface{} // fields of the spec the decision sets
		drop  []string               // fields it removes
		actor string                 // the annotation that names the actor
	}{
		{decision(DecisionSuspend, 3), map[string]interface{}{"suspended": true, "suspendReason": "invoice 7 is overdue"}, nil, SuspendActorAnnotation},
		{decision(DecisionResume, 3), map[string]interface{}{"suspended": false}, []string{"suspendReason"}, SuspendActorAnnotation},
		{func() Decision { d := decision(DecisionOverageStop, 3); d.Until = &until; return d }(),
			map[string]interface{}{"overageStoppedUntil": "2026-11-01T00:00:00Z", "overageStopReason": "invoice 7 is overdue"}, nil, OverageStopActorAnnotation},
		{decision(DecisionOverageResume, 3), map[string]interface{}{}, []string{"overageStoppedUntil", "overageStopReason"}, OverageStopActorAnnotation},
		{func() Decision { d := decision(DecisionPlanChange, 3); d.PlanSlug = "m"; return d }(), map[string]interface{}{"planSlug": "m"}, nil, ""},
	}
	for _, tc := range cases {
		f, _, d := newTest(t)
		putOrgFile(t, f, start)
		out, err := ApplyEntitlementDecision(context.Background(), d, tc.dec)
		if err != nil {
			t.Fatalf("%s: %v", tc.dec.Decision, err)
		}
		if !out.Applied || out.Noop || out.State != "" {
			t.Fatalf("%s: outcome %+v; want applied", tc.dec.Decision, out)
		}
		file, _ := orgFileOf(t, f, "acme")
		want := map[string]interface{}{}
		for k, v := range start.Object["spec"].(map[string]interface{}) {
			want[k] = v
		}
		for k, v := range tc.set {
			want[k] = v
		}
		for _, k := range tc.drop {
			delete(want, k)
		}
		if !reflect.DeepEqual(file.Object["spec"], want) {
			t.Fatalf("%s: the spec of the file\n%v\nwant\n%v", tc.dec.Decision, file.Object["spec"], want)
		}
		ann := file.GetAnnotations()
		if ann[DecisionIDAnnotation] != "dec-"+tc.dec.Decision || ann[DecisionSeqAnnotation] != "3" {
			t.Fatalf("%s: annotations %v; want the decision's identifier and sequence 3", tc.dec.Decision, ann)
		}
		for _, a := range []string{SuspendActorAnnotation, OverageStopActorAnnotation} {
			if got, want := ann[a], map[bool]string{true: tc.dec.Actor}[a == tc.actor]; got != want {
				t.Fatalf("%s: annotation %s is %q; want %q", tc.dec.Decision, a, got, want)
			}
		}
		commits := f.Commits()
		if len(commits) != 1 || !strings.HasPrefix(commits[0].Message, "Apply "+tc.dec.Decision+" to Organization acme\n") ||
			!strings.Contains(commits[0].Message, "\nDecision-Id: dec-"+tc.dec.Decision) || !strings.Contains(commits[0].Message, "\nRequested-Via: event\n") ||
			commits[0].Author != commits[0].Committer {
			t.Fatalf("%s: commits %+v; want one commit by the robot with the trailer Decision-Id, Via event", tc.dec.Decision, commits)
		}
	}
}

// A decision commits with the author and Via it names.
func TestApplyEntitlementDecisionCommitsAsItsAuthorAndVia(t *testing.T) {
	f, _, d := newTest(t)
	putOrgFile(t, f, organization("acme"))
	dec := decision(DecisionSuspend, 1)
	dec.Author, dec.Via = testUser, gitwrite.ViaAPI
	if _, err := ApplyEntitlementDecision(context.Background(), d, dec); err != nil {
		t.Fatal(err)
	}
	if c := f.Commits(); len(c) != 1 || c[0].Author != testUser || !strings.Contains(c[0].Message, "\nRequested-Via: api\n") {
		t.Fatalf("commits %+v; want one by %v, Via api", c, testUser)
	}
}

// A redelivered decision, and one older than the file's, commit nothing: the
// file keeps the fields of the newest decision.
func TestApplyEntitlementDecisionIgnoresASequenceTheFileHasPassed(t *testing.T) {
	f, _, d := newTest(t)
	putOrgFile(t, f, organization("acme"))
	second := decision(DecisionSuspend, 2)
	if _, err := ApplyEntitlementDecision(context.Background(), d, second); err != nil {
		t.Fatal(err)
	}
	_, sha := orgFileOf(t, f, "acme")
	for _, dec := range []Decision{second, decision(DecisionResume, 1), decision(DecisionResume, 2)} {
		out, err := ApplyEntitlementDecision(context.Background(), d, dec)
		if err != nil {
			t.Fatalf("%s %d: %v", dec.Decision, dec.Sequence, err)
		}
		if !out.Noop || out.Commit != "" || !out.Applied || out.ETag != sha || len(out.Targets) != 1 || out.Targets[0].Path != orgDir+"/acme.yaml" {
			t.Fatalf("%s %d: outcome %+v; want a no-op on the file %s", dec.Decision, dec.Sequence, out, sha)
		}
	}
	file, _ := orgFileOf(t, f, "acme")
	if s := file.Object["spec"].(map[string]interface{})["suspended"]; s != true || file.GetAnnotations()[DecisionSeqAnnotation] != "2" || len(f.Commits()) != 1 {
		t.Fatalf("suspended %v, decision-seq %q, %d commits; want the suspend of sequence 2 and its one commit",
			s, file.GetAnnotations()[DecisionSeqAnnotation], len(f.Commits()))
	}
	if out, err := ApplyEntitlementDecision(context.Background(), d, decision(DecisionResume, 3)); err != nil || out.Noop {
		t.Fatalf("a newer decision: %+v %v; want a commit", out, err)
	}
	if file, _ := orgFileOf(t, f, "acme"); file.Object["spec"].(map[string]interface{})["suspended"] != false {
		t.Fatalf("the resume of sequence 3 is not on the file: %v", file.Object["spec"])
	}
}

// An Organization that runs without a file (the storefront created it after
// the adoption) is adopted first; neither a file nor a live object is
// gitwrite.ErrNotFound and commits nothing.
func TestApplyEntitlementDecisionAdoptsALiveOrganizationWithoutAFile(t *testing.T) {
	f, c, d := newTest(t)
	c.set(organization("acme"))
	if _, err := ApplyEntitlementDecision(context.Background(), d, decision(DecisionSuspend, 1)); err != nil {
		t.Fatal(err)
	}
	commits := f.Commits()
	if len(commits) != 2 || !strings.HasPrefix(commits[0].Message, "Adopt existing Organizations\n") || !strings.HasPrefix(commits[1].Message, "Apply suspend to Organization acme\n") {
		t.Fatalf("commits %+v; want the adoption and then the decision", commits)
	}
	if file, _ := orgFileOf(t, f, "acme"); file.Object["spec"].(map[string]interface{})["suspended"] != true {
		t.Fatalf("the file of acme: %v; want suspended", file.Object["spec"])
	}
	dec := decision(DecisionSuspend, 1)
	dec.Organization = "ghost"
	if _, err := ApplyEntitlementDecision(context.Background(), d, dec); !errors.Is(err, gitwrite.ErrNotFound) || len(f.Commits()) != 2 {
		t.Fatalf("an Organization that does not exist: %v, %d commits; want ErrNotFound and no commit", err, len(f.Commits()))
	}
}

// A malformed decision, or a file whose decision-seq is not an integer, is
// refused before any commit.
func TestApplyEntitlementDecisionRefusesWhatItCannotOrder(t *testing.T) {
	f, _, d := newTest(t)
	bad := map[string]func(*Decision){
		"no identifier":            func(x *Decision) { x.DecisionID = "" },
		"an identifier of 2 lines": func(x *Decision) { x.DecisionID = "a\nb" },
		"sequence 0":               func(x *Decision) { x.Sequence = 0 },
		"no Organization":          func(x *Decision) { x.Organization = "" },
		"an unknown decision":      func(x *Decision) { x.Decision = "delete" },
		"an overage-stop no until": func(x *Decision) { x.Decision = DecisionOverageStop },
		"a plan-change no plan":    func(x *Decision) { x.Decision = DecisionPlanChange },
	}
	putOrgFile(t, f, organization("acme"))
	for name, edit := range bad {
		dec := decision(DecisionSuspend, 1)
		edit(&dec)
		if _, err := ApplyEntitlementDecision(context.Background(), d, dec); !errors.Is(err, ErrDecision) {
			t.Fatalf("%s: %v; want ErrDecision", name, err)
		}
	}
	obj := organization("acme")
	obj.SetAnnotations(map[string]string{DecisionSeqAnnotation: "seven"})
	putOrgFile(t, f, obj)
	if _, err := ApplyEntitlementDecision(context.Background(), d, decision(DecisionSuspend, 9)); err == nil || !strings.Contains(err.Error(), `"seven", which is not an integer`) {
		t.Fatalf("a file with decision-seq seven: %v; want a refusal", err)
	}
	if n := len(f.Commits()); n != 0 {
		t.Fatalf("%d commits; want none", n)
	}
}
