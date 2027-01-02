package remotekeyscope

// The match condition writes-the-spec of the policy release-account of
// bp-kyverno-policies (SEC-665): a release that stands without the account may
// be written again unchanged, and every change of what it installs is judged.
// `kyverno test` has no old object and cannot see an update, and it does not
// compare the text of a refusal.

import (
	"strings"
	"testing"

	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/apiserver/pkg/admission/plugin/policy/validating"
)

const releaseAccountTemplate = "templates/baseline/30-release-account.yaml"

// releaseAccountRule is the rule as the chart renders it. A
// ValidatingAdmissionPolicy has the same variables, conditions and validations.
func releaseAccountRule(t *testing.T) admissionregistrationv1.ValidatingAdmissionPolicy {
	t.Helper()
	out, err := policiesRender.template(t, repoRoot+"/platform/kyverno-policies/chart", "--show-only", releaseAccountTemplate)
	if err != nil {
		t.Fatalf("helm template: %v\n%s", err, out)
	}
	var pol admissionregistrationv1.ValidatingAdmissionPolicy
	if err := utilyaml.Unmarshal(out, &pol); err != nil {
		t.Fatal(err)
	}
	if pol.Name != "release-account" || len(pol.Spec.MatchConditions) != 2 || pol.Spec.MatchConditions[1].Name != "writes-the-spec" {
		t.Fatalf("policy %q has the match conditions %v; want release-account with writes-the-spec as the second", pol.Name, pol.Spec.MatchConditions)
	}
	return pol
}

func TestReleaseAccountJudgesEachChangeOfARelease(t *testing.T) {
	c := asked(t, releaseAccountRule(t).Spec.MatchConditions[1:])

	// The kind stands for a HelmRelease: the condition reads metadata and spec.
	release := func(spec map[string]any) *unstructured.Unstructured {
		return scopedObject("HTTPRoute", "acme", "blog", map[string]any{"spec": spec})
	}
	standing := release(map[string]any{"interval": "10m"})
	deleting := with(with(standing, "2026-12-01T00:00:00Z", "metadata", "deletionTimestamp"), []any{"finalizers.fluxcd.io"}, "metadata", "finalizers")
	gone := deleting.DeepCopy()
	gone.SetFinalizers(nil)
	for _, tc := range []struct {
		name     string
		obj, old *unstructured.Unstructured
		judged   bool
	}{
		{"a new release", standing, nil, true},
		{"written again unchanged", standing, standing, false},
		{"a label added", with(standing, "x", "metadata", "labels", "a"), standing, false},
		{"its status written", with(standing, "1", "status", "lastAttemptedRevision"), standing, false},
		{"its interval changed", release(map[string]any{"interval": "5m"}), standing, true},
		{"the account added", with(standing, "catalyst-release", "spec", "serviceAccountName"), standing, true},
		{"the account taken off", standing, with(standing, "catalyst-release", "spec", "serviceAccountName"), true},
		{"being deleted, the finalizer gone", gone, deleting, false},
		{"being deleted, its values changed", with(deleting, "b", "spec", "values", "a"), deleting, true},
	} {
		d := evaluate(t, c, accountRequest{name: tc.name, user: syncer, obj: tc.obj, old: tc.old})
		if d.Evaluation == validating.EvalError {
			t.Errorf("%s: evaluation error: %s", tc.name, d.Message)
		} else if judged := d.Action == validating.ActionDeny; judged != tc.judged {
			t.Errorf("%s: the engine is asked: %t, want %t", tc.name, judged, tc.judged)
		}
	}
}

// Who suspends, resumes and repairs one of the platform's three releases by
// hand, and what a refusal tells the others.
func TestReleaseAccountOfThePlatformsReleases(t *testing.T) {
	pol := releaseAccountRule(t)
	pol.Spec.MatchConditions = pol.Spec.MatchConditions[1:] // the test's namespace has no labels
	c := compile(&pol, true)
	if len(c.errs) > 0 {
		t.Fatal(strings.Join(c.errs, "\n"))
	}
	release := func(name, source, sourceNamespace string) *unstructured.Unstructured {
		return scopedObject("HTTPRoute", "acme", name, map[string]any{"spec": map[string]any{
			"interval": "10m",
			"chart": map[string]any{"spec": map[string]any{"chart": name, "sourceRef": map[string]any{
				"kind": "HelmRepository", "name": source, "namespace": sourceNamespace}}},
		}})
	}
	agent := release("bp-kagent", "bp-flux", "flux-system")
	agent = with(with(agent, "flux-system", "spec", "storageNamespace"), "bp-kagent-acme", "spec", "releaseName")
	const ofThePlatform = "only a cluster administrator (group system:masters) changes it"
	const account = "serviceAccountName: catalyst-release"
	administrator := accountRequest{user: "system:admin", groups: []string{"system:masters", "system:authenticated"}}
	somebody := accountRequest{user: "olivia@acme.example", groups: []string{"system:authenticated"}}
	check := func(what string, as accountRequest, obj, old *unstructured.Unstructured, says, not string) {
		t.Helper()
		as.name, as.obj, as.old = what, obj, old
		d := evaluate(t, c, as)
		switch {
		case d.Evaluation == validating.EvalError:
			t.Errorf("%s as %s: evaluation error: %s", what, as.user, d.Message)
		case (d.Action == validating.ActionDeny) != (says != ""):
			t.Errorf("%s as %s: refused: %t (%s)", what, as.user, d.Action == validating.ActionDeny, d.Message)
		case says != "" && (!strings.Contains(d.Message, says) || strings.Contains(d.Message, not)):
			t.Errorf("%s as %s: the refusal says %q; want %q and not %q", what, as.user, d.Message, says, not)
		}
	}
	for _, r := range []*unstructured.Unstructured{
		release("bp-keycloak", "bp-keycloak", "flux-system"), release("vcluster", "loft", "vcluster-system"), agent,
	} {
		suspended, changed := with(r, true, "spec", "suspend"), with(r, "5m", "spec", "interval")
		for _, w := range []struct {
			what     string
			obj, old *unstructured.Unstructured
		}{
			{"created", r, nil}, {"suspended", suspended, r}, {"resumed", r, suspended}, {"changed", changed, r},
		} {
			check(r.GetName()+" "+w.what, administrator, w.obj, w.old, "", "")
			check(r.GetName()+" "+w.what, somebody, w.obj, w.old, ofThePlatform, account)
		}
		other := with(r, "another", "spec", "chart", "spec", "sourceRef", "name")
		check(r.GetName()+" from another source", administrator, other, r, ofThePlatform, account)
	}
	check("another release without the account", administrator, release("blog", "bp-blog", "flux-system"), nil, account, ofThePlatform)
	check("another release without the account", somebody, release("blog", "bp-blog", "flux-system"), nil, account, ofThePlatform)
}
