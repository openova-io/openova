package remotekeyscope

// The admission rule agent-snapshot-location of bp-kagent: the snapshots of an
// Organization's agent workers lie under a path of its own. Evaluated like the
// remote-key rule, on a render of platform/kagent/chart.

import (
	"context"
	"os/exec"
	"reflect"
	"strings"
	"testing"

	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apiserver/pkg/admission"
	"k8s.io/apiserver/pkg/admission/plugin/policy/validating"
	celconfig "k8s.io/apiserver/pkg/apis/cel"
	"k8s.io/apiserver/pkg/authentication/user"
)

// kagentChart is bp-kagent, from the folder of this package.
const kagentChart = "../../../../platform/kagent/chart"

func renderSnapshotRule(t *testing.T) (*admissionregistrationv1.ValidatingAdmissionPolicy, *admissionregistrationv1.ValidatingAdmissionPolicyBinding) {
	t.Helper()
	if out, err := exec.Command("sh", helmDep, "build", kagentChart).CombinedOutput(); err != nil {
		t.Fatalf("sh %s build %s: %v\n%s", helmDep, kagentChart, err, out)
	}
	cmd := exec.Command("helm", "template", "substrate", kagentChart, "--namespace", "ate-system",
		"--set", "cluster=true", "--set", "clusterCRDs=false", "--show-only", "templates/agent-snapshot-location-policy.yaml")
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("%s: %v\n%s", cmd.String(), err, stderr.String())
	}
	return decodeNamed(t, out, "agent-snapshot-location")
}

// snapshots is an object of the kind in the namespace acme whose workers store
// their snapshots at location; "" leaves the location out.
func snapshots(kind, location string) *unstructured.Unstructured {
	policy := map[string]any{}
	if location != "" {
		policy["location"] = location
	}
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "api.kagent.dev/v1alpha3",
		"kind":       kind,
		"metadata":   map[string]any{"name": "kagent-default", "namespace": "acme"},
		"spec":       map[string]any{"substrate": map[string]any{"snapshotPolicy": policy}},
	}}
}

// admits reports whether the rule admits after; before nil is a create.
func admits(t *testing.T, c compiled, before, after *unstructured.Unstructured) bool {
	t.Helper()
	gvk := after.GroupVersionKind()
	gvr := schema.GroupVersionResource{Group: gvk.Group, Version: gvk.Version,
		Resource: map[string]string{"Harness": "harnesses", "SandboxTemplate": "sandboxtemplates"}[gvk.Kind]}
	op, options, old := admission.Create, runtime.Object(&metav1.CreateOptions{}), runtime.Object(nil)
	if before != nil {
		op, options, old = admission.Update, &metav1.UpdateOptions{}, before
	}
	attr := admission.NewAttributesRecord(after, old, gvk, "acme", after.GetName(), gvr, "", op, options, false,
		&user.DefaultInfo{Name: "system:serviceaccount:flux-system:helm-controller"})
	versioned := &admission.VersionedAttributes{Attributes: attr, VersionedKind: gvk, VersionedObject: after, VersionedOldObject: old}
	res := c.validator.Validate(context.Background(), gvr, versioned, nil,
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "acme"}}, celconfig.RuntimeCELCostBudget, nil)
	if len(res.Decisions) != 1 || c.n != 1 {
		t.Fatalf("%d decisions for %d validations, want one: %+v", len(res.Decisions), c.n, res.Decisions)
	}
	return res.Decisions[0].Action == validating.ActionAdmit
}

func TestAgentSnapshotLocation(t *testing.T) {
	pol, bind := renderSnapshotRule(t)
	if pol.Spec.FailurePolicy == nil || *pol.Spec.FailurePolicy != admissionregistrationv1.Fail {
		t.Errorf("failurePolicy %v, want Fail", pol.Spec.FailurePolicy)
	}
	if bind.Spec.PolicyName != pol.Name || !reflect.DeepEqual(bind.Spec.ValidationActions, []admissionregistrationv1.ValidationAction{admissionregistrationv1.Deny}) {
		t.Errorf("the binding is %+v, want Deny for %s", bind.Spec, pol.Name)
	}
	rules := pol.Spec.MatchConstraints.ResourceRules
	if len(rules) != 1 || !reflect.DeepEqual(rules[0].Resources, []string{"harnesses", "sandboxtemplates"}) ||
		!reflect.DeepEqual(rules[0].Operations, []admissionregistrationv1.OperationType{admissionregistrationv1.Create, admissionregistrationv1.Update}) {
		t.Errorf("the rule judges %+v, want creates and updates of the two kinds that name a location", rules)
	}
	const (
		own    = "s3://ate-snapshots/kagent/acme/"
		other  = "s3://ate-snapshots/kagent/beta/"
		shared = "s3://ate-snapshots/kagent/"
		create = "-"
	)
	cases := []struct {
		name, before, after string
		admit               bool
	}{
		{"its own path", create, own, true},
		{"the path of another Organization", create, other, false},
		{"the path all Organizations shared", create, shared, false},
		{"a path below its own", create, own + "more/", false},
		{"its own path without the last slash", create, "s3://ate-snapshots/kagent/acme", false},
		{"another bucket", create, "s3://elsewhere/kagent/acme/", false},
		{"no location", create, "", false},
		{"an earlier object that stays where it is", shared, shared, true},
		{"an earlier object that moves to its own path", shared, own, true},
		{"an earlier object that moves to another Organization's path", shared, other, false},
		{"a move away from its own path", own, shared, false},
	}
	for _, strict := range []bool{false, true} {
		c := compile(pol, strict)
		if len(c.errs) > 0 {
			t.Fatalf("the rule does not compile (strict cost %v): %v", strict, c.errs)
		}
		for _, kind := range []string{"Harness", "SandboxTemplate"} {
			for _, tc := range cases {
				var before *unstructured.Unstructured
				if tc.before != create {
					before = snapshots(kind, tc.before)
				}
				if got := admits(t, c, before, snapshots(kind, tc.after)); got != tc.admit {
					t.Errorf("%s, %s: admitted %v, want %v", kind, tc.name, got, tc.admit)
				}
			}
		}
	}
	// The table can fail: a rule that admits everything is seen.
	open := pol.DeepCopy()
	open.Spec.Validations[0].Expression = "true"
	if !admits(t, compile(open, true), nil, snapshots("Harness", other)) {
		t.Error("the expression true refuses a create: the test does not evaluate the rule")
	}
}
