package accesssessionpods

// The admission policy access-session-token of bp-guacamole (ACC-131),
// evaluated with the Kubernetes admission evaluator as the pod policy is in
// session_pods_test.go: a TokenRequest for the service account access-session
// is admitted only when a node asks for it, bound to a pod; a namespace admin
// and the access controller are refused; a TokenRequest for another account
// passes every rule.

import (
	"context"
	"fmt"
	"reflect"
	"sort"
	"testing"

	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	authenticationv1 "k8s.io/api/authentication/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apiserver/pkg/admission"
	"k8s.io/apiserver/pkg/admission/plugin/policy/generic"
	"k8s.io/apiserver/pkg/admission/plugin/policy/matching"
	"k8s.io/apiserver/pkg/admission/plugin/policy/validating"
	celconfig "k8s.io/apiserver/pkg/apis/cel"
	"k8s.io/apiserver/pkg/authentication/user"
)

const (
	fenceName     = "access-session-token"
	fenceTemplate = "templates/admission-session-token.yaml"
	sessionSA     = "access-session"
	targetNS      = "acc-target"
	nodeUser      = "system:node:worker-1"

	sayNodeOnly = "only a node obtains a token of the service account access-session, for a session pod's mount"
	sayPodOnly  = "a token of the service account access-session is bound to a pod"
)

var (
	gvkToken = authenticationv1.SchemeGroupVersion.WithKind("TokenRequest")
	gvrSA    = schema.GroupVersionResource{Version: "v1", Resource: "serviceaccounts"}

	nodeGroups       = []string{"system:nodes", "system:authenticated"}
	controllerGroups = []string{"system:serviceaccounts", "system:serviceaccounts:guacamole", "system:authenticated"}
	adminGroups      = []string{"system:authenticated"}
)

// tokenRequest is one TokenRequest: the account, the requester and its
// groups, and the kind of object the token is bound to ("" for none).
type tokenRequest struct {
	account string
	user    string
	groups  []string
	bound   string
}

func toUnstructuredAny(t *testing.T, o any) *unstructured.Unstructured {
	t.Helper()
	m, err := runtime.DefaultUnstructuredConverter.ToUnstructured(o)
	if err != nil {
		t.Fatal(err)
	}
	return &unstructured.Unstructured{Object: m}
}

func tokenAttributes(t *testing.T, r tokenRequest) *admission.VersionedAttributes {
	t.Helper()
	tr := &authenticationv1.TokenRequest{
		TypeMeta:   metav1.TypeMeta{APIVersion: "authentication.k8s.io/v1", Kind: "TokenRequest"},
		ObjectMeta: metav1.ObjectMeta{Name: r.account, Namespace: targetNS},
		Spec:       authenticationv1.TokenRequestSpec{Audiences: []string{"openbao"}},
	}
	if r.bound != "" {
		tr.Spec.BoundObjectRef = &authenticationv1.BoundObjectReference{Kind: r.bound, APIVersion: "v1", Name: "access-0f1e", UID: "0f1e2d3c"}
	}
	obj := toUnstructuredAny(t, tr)
	attr := admission.NewAttributesRecord(obj, nil, gvkToken, targetNS, r.account, gvrSA, "token", admission.Create,
		&metav1.CreateOptions{}, false, &user.DefaultInfo{Name: r.user, Groups: r.groups})
	return &admission.VersionedAttributes{Attributes: attr, VersionedKind: gvkToken, VersionedObject: obj}
}

// tokenRefusals evaluates the request and returns the sentences of the rules
// that refuse it, sorted; a rule that fails to evaluate is an error.
func tokenRefusals(t *testing.T, c compiled, r tokenRequest) ([]string, error) {
	t.Helper()
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: targetNS}}
	res := c.validator.Validate(context.Background(), gvrSA, tokenAttributes(t, r), nil, ns, celconfig.RuntimeCELCostBudget, nil)
	var out []string
	for _, d := range res.Decisions {
		switch {
		case d.Evaluation == validating.EvalError:
			return nil, fmt.Errorf("a rule fails to evaluate, so the request is refused for no rule's reason: %s", d.Message)
		case d.Action == validating.ActionDeny:
			out = append(out, d.Message)
		}
	}
	sort.Strings(out)
	return out, nil
}

type tokenRow struct {
	name string
	req  tokenRequest
	// want are the sentences that refuse the request; none: admitted.
	want []string
}

func tokenRows() []tokenRow {
	return []tokenRow{
		{"the kubelet asks for the session pod's mount", tokenRequest{sessionSA, nodeUser, nodeGroups, "Pod"}, nil},
		{"a namespace admin asks, bound to the session pod", tokenRequest{sessionSA, "jane", adminGroups, "Pod"}, []string{sayNodeOnly}},
		{"a namespace admin asks, bound to nothing", tokenRequest{sessionSA, "jane", adminGroups, ""}, []string{sayPodOnly, sayNodeOnly}},
		{"the access controller asks, bound to the session pod",
			tokenRequest{sessionSA, controller, controllerGroups, "Pod"}, []string{sayNodeOnly}},
		{"a node asks, bound to nothing", tokenRequest{sessionSA, nodeUser, nodeGroups, ""}, []string{sayPodOnly}},
		{"a node asks, bound to a Secret", tokenRequest{sessionSA, nodeUser, nodeGroups, "Secret"}, []string{sayPodOnly}},
		{"a node's name without the group of the nodes", tokenRequest{sessionSA, nodeUser, adminGroups, "Pod"}, []string{sayNodeOnly}},
		{"the group of the nodes under another name", tokenRequest{sessionSA, "jane", nodeGroups, "Pod"}, []string{sayNodeOnly}},
		{"a requester with no group at all", tokenRequest{sessionSA, nodeUser, nil, "Pod"}, []string{sayNodeOnly}},
		{"a namespace admin asks for another account", tokenRequest{"default", "jane", adminGroups, ""}, nil},
		{"the access controller asks for its own account", tokenRequest{"access-controller", controller, controllerGroups, ""}, nil},
		{"a namespace admin asks for an account whose name starts the same", tokenRequest{"access-session-x", "jane", adminGroups, ""}, nil},
	}
}

func checkTokenRows(t *testing.T, c compiled, table []tokenRow) {
	t.Helper()
	if len(c.errs) > 0 {
		t.Fatalf("the policy does not compile: %v", c.errs)
	}
	for _, r := range table {
		got, err := tokenRefusals(t, c, r.req)
		if err != nil {
			t.Errorf("%s: %v", r.name, err)
			continue
		}
		want := append([]string(nil), r.want...)
		sort.Strings(want)
		if !reflect.DeepEqual(got, want) && (len(got) != 0 || len(want) != 0) {
			t.Errorf("%s: refused by %q, want %q", r.name, got, want)
		}
	}
}

// TestSessionTokenEvaluates: the table, under both cost modes, and the shape
// of the policy and of its binding.
func TestSessionTokenEvaluates(t *testing.T) {
	pol, bind := renderPolicy(t, fenceTemplate, fenceName)
	for _, strict := range []bool{false, true} {
		t.Run(fmt.Sprintf("strictCost=%t", strict), func(t *testing.T) { checkTokenRows(t, compile(pol, strict), tokenRows()) })
	}
	var said []string
	for _, v := range pol.Spec.Validations {
		said = append(said, v.Message)
	}
	if !reflect.DeepEqual(said, []string{sayNodeOnly, sayPodOnly}) {
		t.Errorf("the validations say %q, want %q", said, []string{sayNodeOnly, sayPodOnly})
	}
	if pol.Spec.FailurePolicy == nil || *pol.Spec.FailurePolicy != admissionregistrationv1.Fail {
		t.Errorf("the failure policy is %v, want Fail", pol.Spec.FailurePolicy)
	}
	if pol.Spec.ParamKind != nil || bind.Spec.ParamRef != nil || len(pol.Spec.MatchConditions) != 0 {
		t.Errorf("the policy reads a parameter or narrows its match (paramKind %v, paramRef %v, matchConditions %v)",
			pol.Spec.ParamKind, bind.Spec.ParamRef, pol.Spec.MatchConditions)
	}
	if bind.Spec.PolicyName != fenceName || !reflect.DeepEqual(bind.Spec.ValidationActions, []admissionregistrationv1.ValidationAction{admissionregistrationv1.Deny}) ||
		bind.Spec.MatchResources != nil {
		t.Errorf("the binding is %+v, want policy %s, Deny alone, no narrower match", bind.Spec, fenceName)
	}
}

// TestEveryTokenRuleHasARow drops each validation in turn: a row must then be
// admitted that the policy refuses.
func TestEveryTokenRuleHasARow(t *testing.T) {
	pol, _ := renderPolicy(t, fenceTemplate, fenceName)
	for i := range pol.Spec.Validations {
		mutant := pol.DeepCopy()
		mutant.Spec.Validations = append(mutant.Spec.Validations[:i:i], mutant.Spec.Validations[i+1:]...)
		c := compile(mutant, true)
		red := 0
		for _, r := range tokenRows() {
			got, err := tokenRefusals(t, c, r.req)
			if err == nil && len(got) == 0 && len(r.want) != 0 {
				red++
			}
		}
		if red == 0 {
			t.Errorf("without the rule %q every row keeps its verdict", pol.Spec.Validations[i].Message)
		}
	}
}

// TestSessionTokenMatches: the API server's matcher sends to the policy every
// TokenRequest, in every namespace; not the creation of an account or a pod.
func TestSessionTokenMatches(t *testing.T) {
	pol, _ := renderPolicy(t, fenceTemplate, fenceName)
	m := generic.NewPolicyMatcher(matching.NewMatcher(nil, nil))
	acc := validating.NewValidatingAdmissionPolicyAccessor(pol)
	for _, c := range []struct {
		name  string
		op    admission.Operation
		gvr   schema.GroupVersionResource
		sub   string
		ns    string
		match bool
	}{
		{"a token in the controller's namespace", admission.Create, gvrSA, "token", "guacamole", true},
		{"a token in a target's namespace", admission.Create, gvrSA, "token", targetNS, true},
		{"a token in an Organization's namespace", admission.Create, gvrSA, "token", "acme", true},
		{"create an account", admission.Create, gvrSA, "", targetNS, false},
		{"create a pod", admission.Create, gvrPod, "", targetNS, false},
	} {
		attr := tokenAttributes(t, tokenRequest{sessionSA, "jane", adminGroups, "Pod"})
		rec := admission.NewAttributesRecord(attr.GetObject(), nil, gvkToken, c.ns, sessionSA, c.gvr, c.sub, c.op, nil, false, attr.GetUserInfo())
		got, _, _, err := m.DefinitionMatches(rec, objInterfaces, acc)
		if err != nil || got != c.match {
			t.Errorf("%s: matched %t (%v), want %t", c.name, got, err, c.match)
		}
	}
}
