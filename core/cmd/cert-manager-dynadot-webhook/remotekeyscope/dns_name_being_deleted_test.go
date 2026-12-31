package remotekeyscope

// The match conditions of the policy dns-name-ownership of bp-kyverno-policies
// (SEC-659): the engine is asked about an object that states a name for the DNS
// publisher, and about one that is being deleted only when those names change.
// `kyverno test` has no old object and cannot see an update.

import (
	"testing"

	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/apiserver/pkg/admission/plugin/policy/validating"
)

const dnsNameTemplate = "templates/baseline/29-dns-name-ownership.yaml"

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
	} {
		d := evaluate(t, c, accountRequest{name: tc.name, user: syncer, obj: tc.obj, old: tc.old})
		if d.Evaluation == validating.EvalError {
			t.Errorf("%s: evaluation error: %s", tc.name, d.Message)
		} else if judged := d.Action == validating.ActionDeny; judged != tc.judged {
			t.Errorf("%s: the engine is asked: %t, want %t", tc.name, judged, tc.judged)
		}
	}
}
