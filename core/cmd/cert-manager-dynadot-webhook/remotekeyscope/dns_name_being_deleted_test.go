package remotekeyscope

// The match conditions of the policy dns-name-ownership of bp-kyverno-policies
// (SEC-659): the engine is asked about an object that states a name for the DNS
// publisher, and about one that is being deleted only when those names change.
// `kyverno test` has no old object and cannot see an update.

import (
	"testing"

	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/apiserver/pkg/admission"
	"k8s.io/apiserver/pkg/admission/plugin/policy/validating"
	"k8s.io/apiserver/pkg/admission/plugin/webhook/predicates/rules"
)

const dnsNameTemplate = "templates/baseline/29-dns-name-ownership.yaml"

// The writes the policy judges, by the API server's own matcher of rules. The
// status of a Service is written with the annotations the object carries.
func TestDNSNameOwnershipJudgesEachWriteOfAName(t *testing.T) {
	out, err := policiesRender.template(t, repoRoot+"/platform/kyverno-policies/chart", "--show-only", dnsNameTemplate)
	if err != nil {
		t.Fatalf("helm template: %v\n%s", err, out)
	}
	var pol admissionregistrationv1.ValidatingAdmissionPolicy
	if err := utilyaml.Unmarshal(out, &pol); err != nil {
		t.Fatal(err)
	}
	const gateway = "gateway.networking.k8s.io"
	for _, tc := range []struct {
		op                            admission.Operation
		group, version, resource, sub string
		judged                        bool
	}{
		{admission.Create, "", "v1", "services", "", true},
		{admission.Update, "", "v1", "services", "", true},
		{admission.Update, "", "v1", "services", "status", true},
		{admission.Delete, "", "v1", "services", "", false},
		{admission.Create, gateway, "v1", "httproutes", "", true},
		{admission.Update, gateway, "v1", "httproutes", "", true},
		{admission.Create, gateway, "v1beta1", "httproutes", "", true},
		{admission.Update, gateway, "v1beta1", "httproutes", "", true},
		{admission.Delete, gateway, "v1", "httproutes", "", false},
	} {
		attr := admission.NewAttributesRecord(nil, nil, schema.GroupVersionKind{}, "acme", "page",
			schema.GroupVersionResource{Group: tc.group, Version: tc.version, Resource: tc.resource}, tc.sub, tc.op, nil, false, nil)
		judged := false
		for _, r := range pol.Spec.MatchConstraints.ResourceRules {
			judged = judged || (&rules.Matcher{Rule: r.RuleWithOperations, Attr: attr}).Matches()
		}
		if judged != tc.judged {
			t.Errorf("%s of %s %q in %s: judged: %t, want %t", tc.op, tc.resource, tc.sub, tc.version, judged, tc.judged)
		}
	}
}

func TestDNSNameOwnershipAsksOnlyAboutStatedNames(t *testing.T) {
	out, err := policiesRender.template(t, repoRoot+"/platform/kyverno-policies/chart", "--show-only", dnsNameTemplate)
	if err != nil {
		t.Fatalf("helm template: %v\n%s", err, out)
	}
	var pol admissionregistrationv1.ValidatingAdmissionPolicy
	if err := utilyaml.Unmarshal(out, &pol); err != nil {
		t.Fatal(err)
	}
	if pol.Name != "dns-name-ownership" || len(pol.Spec.MatchConditions) != 2 {
		t.Fatalf("policy %q has the match conditions %v; want dns-name-ownership with two", pol.Name, pol.Spec.MatchConditions)
	}

	const prefix = "external-dns.alpha.kubernetes.io/"
	service := func(annotations ...string) *unstructured.Unstructured {
		o := scopedObject("Service", "acme", "page", map[string]any{"spec": map[string]any{"type": "ExternalName", "externalName": "target.example.net"}})
		for i := 0; i < len(annotations); i += 2 {
			o = with(o, annotations[i+1], "metadata", "annotations", prefix+annotations[i])
		}
		return o
	}
	deleting := func(o *unstructured.Unstructured) *unstructured.Unstructured {
		return with(with(o, "2026-12-01T00:00:00Z", "metadata", "deletionTimestamp"), []any{"acme.example/hold"}, "metadata", "finalizers")
	}
	released := func(o *unstructured.Unstructured) *unstructured.Unstructured {
		out := o.DeepCopy()
		out.SetFinalizers(nil)
		return out
	}
	route := func(annotations ...string) *unstructured.Unstructured {
		o := scopedObject("HTTPRoute", "acme", "page", map[string]any{"spec": map[string]any{"hostnames": []any{"page.acme.orgs.example"}}})
		for i := 0; i < len(annotations); i += 2 {
			o = with(o, annotations[i+1], "metadata", "annotations", prefix+annotations[i])
		}
		return o
	}
	plain, own, other := service(), service("hostname", "mail.acme.orgs.example"), service("hostname", "mail.beta.orgs.example")
	c := asked(t, pol.Spec.MatchConditions)
	for _, tc := range []struct {
		name     string
		obj, old *unstructured.Unstructured
		judged   bool
	}{
		{"no name", plain, nil, false},
		{"another annotation of the publisher", service("ttl", "60"), nil, false},
		{"a name", own, nil, true},
		{"an internal name", service("internal-hostname", "db.acme.orgs.example"), nil, true},
		{"a name added", own, plain, true},
		{"another name", other, own, true},
		{"nothing changed", own, own, true},
		{"the name taken off", plain, own, false},
		{"being deleted, another name", deleting(other), deleting(own), true},
		{"being deleted, a name added", deleting(own), deleting(plain), true},
		{"being deleted, an internal name added", deleting(service("hostname", "mail.acme.orgs.example", "internal-hostname", "db.beta.orgs.example")), deleting(own), true},
		{"being deleted, another name and the finalizer gone", released(deleting(other)), deleting(own), true},
		{"being deleted, the finalizer gone", released(deleting(own)), deleting(own), false},
		{"being deleted, the finalizer gone from a name that is not admitted today", released(deleting(other)), deleting(other), false},
		{"being deleted, no old object", deleting(other), nil, false},
		{"an empty value on a Service", service("hostname", ""), nil, false},
		{"a space on a Service", service("hostname", " "), nil, true},
		{"a route without a name", route(), nil, false},
		{"a name on a route", route("hostname", "page.acme.orgs.example"), nil, true},
		{"an empty value on a route", route("hostname", ""), nil, true},
		{"an empty value added to a route", route("hostname", ""), route(), true},
		{"being deleted, an empty value added to a route", deleting(route("hostname", "")), deleting(route()), true},
		{"being deleted, the finalizer gone from a route with an empty value", released(deleting(route("hostname", ""))), deleting(route("hostname", "")), false},
	} {
		d := evaluate(t, c, accountRequest{name: tc.name, user: syncer, obj: tc.obj, old: tc.old})
		if d.Evaluation == validating.EvalError {
			t.Errorf("%s: evaluation error: %s", tc.name, d.Message)
		} else if judged := d.Action == validating.ActionDeny; judged != tc.judged {
			t.Errorf("%s: the engine is asked: %t, want %t", tc.name, judged, tc.judged)
		}
	}
}
