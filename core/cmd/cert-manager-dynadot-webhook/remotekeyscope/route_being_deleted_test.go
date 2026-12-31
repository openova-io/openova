package remotekeyscope

// The match conditions of the policy route-host-ownership of bp-kyverno-policies
// (SEC-648) on updates of a route that is being deleted. The policy engine copies
// them into its webhook, so the API server decides with them whether the engine
// is asked; `kyverno test` has no old object and cannot see it.

import (
	"strings"
	"testing"

	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/apiserver/pkg/admission/plugin/policy/validating"
)

const ownershipTemplate = "templates/baseline/28-route-host-ownership.yaml"

var policiesRender chartRender

// asked compiles the match conditions into one rule that refuses exactly the
// requests the engine is asked about.
func asked(t *testing.T, conditions []admissionregistrationv1.MatchCondition) compiled {
	t.Helper()
	all := make([]string, 0, len(conditions))
	for _, c := range conditions {
		all = append(all, "("+c.Expression+")")
	}
	fail := admissionregistrationv1.Fail
	pol := &admissionregistrationv1.ValidatingAdmissionPolicy{}
	pol.Spec.FailurePolicy = &fail
	pol.Spec.Validations = []admissionregistrationv1.Validation{{Expression: "!(" + strings.Join(all, " && ") + ")"}}
	c := compile(pol, true)
	if len(c.errs) > 0 {
		t.Fatal(strings.Join(c.errs, "\n"))
	}
	return c
}

func TestRouteOwnershipJudgesARouteThatIsBeingDeleted(t *testing.T) {
	out, err := policiesRender.template(t, repoRoot+"/platform/kyverno-policies/chart", "--show-only", ownershipTemplate)
	if err != nil {
		t.Fatalf("helm template: %v\n%s", err, out)
	}
	var pol admissionregistrationv1.ValidatingAdmissionPolicy
	if err := utilyaml.Unmarshal(out, &pol); err != nil {
		t.Fatal(err)
	}
	if pol.Name != "route-host-ownership" || len(pol.Spec.MatchConditions) != 2 {
		t.Fatalf("policy %q has the match conditions %v; want route-host-ownership with two", pol.Name, pol.Spec.MatchConditions)
	}

	deleting := func(o *unstructured.Unstructured) *unstructured.Unstructured {
		return with(with(o, "2026-12-01T00:00:00Z", "metadata", "deletionTimestamp"), []any{"acme.example/hold"}, "metadata", "finalizers")
	}
	released := func(o *unstructured.Unstructured) *unstructured.Unstructured {
		out := o.DeepCopy()
		out.SetFinalizers(nil)
		return out
	}
	own, console := route("acme", "blog.acme.orgs.example"), route("acme", "console.acme.orgs.example")
	service := with(own, []any{map[string]any{"kind": "Service", "name": "blog"}}, "spec", "parentRefs")
	bare := own.DeepCopy()
	delete(bare.Object, "spec")
	c := asked(t, pol.Spec.MatchConditions)
	for _, tc := range []struct {
		name     string
		obj, old *unstructured.Unstructured
		judged   bool
	}{
		{"a new route", own, nil, true},
		{"another host", console, own, true},
		{"nothing changed", own, own, true},
		{"being deleted, another host", deleting(console), deleting(own), true},
		{"being deleted, no host any more", deleting(route("acme")), deleting(own), true},
		{"being deleted, another host and the finalizer gone", released(deleting(console)), deleting(own), true},
		{"being deleted, from a Service to the Gateway", deleting(own), deleting(service), true},
		{"being deleted, a spec where none was", deleting(console), deleting(bare), true},
		{"being deleted, the finalizer gone", released(deleting(own)), deleting(own), false},
		{"being deleted, the finalizer gone from a route that is not admitted today", released(deleting(console)), deleting(console), false},
		{"being deleted, no old object", deleting(console), nil, false},
		{"a route between Services", service, nil, false},
	} {
		d := evaluate(t, c, accountRequest{name: tc.name, user: syncer, obj: tc.obj, old: tc.old})
		if d.Evaluation == validating.EvalError {
			t.Errorf("%s: evaluation error: %s", tc.name, d.Message)
		} else if judged := d.Action == validating.ActionDeny; judged != tc.judged {
			t.Errorf("%s: the engine is asked: %t, want %t", tc.name, judged, tc.judged)
		}
	}
}
