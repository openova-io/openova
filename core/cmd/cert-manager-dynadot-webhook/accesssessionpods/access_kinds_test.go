package accesssessionpods

// The admission policy access-kinds-writers of bp-guacamole, evaluated with
// the Kubernetes admission evaluator as the pod policy is in
// session_pods_test.go. This file holds the rule of the architect's decision of
// 14 December on targets of kind web (ACC-211): a host of the cluster's domain
// names a Service of the target's OWN namespace. The definition cannot see the
// namespace, so this policy, which reads request.namespace, refuses a Service
// of another namespace at the door, as the access controller's Validate does
// after it (TestTargetWebOfAnotherNamespacesService of
// core/controllers/access/internal/controller). It holds as well the one
// writer beside Git (ACC-240): helm-controller, for the targets of the nodes of
// the cluster the chart renders in its release namespace.

import (
	"context"
	"fmt"
	"reflect"
	"sort"
	"testing"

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

const (
	kindsName     = "access-kinds-writers"
	kindsTemplate = "templates/admission-kinds.yaml"
	flux          = "system:serviceaccount:flux-system:kustomize-controller"
	// helm applies the targets of the nodes of the cluster (ACC-240), which the
	// chart renders from its value access.nodes.
	helm = "system:serviceaccount:flux-system:helm-controller"

	sayGitOnly      = "AccessTarget may be written only by Git through the Catalyst API"
	sayGrantGitOnly = "AccessGrant may be written only by Git through the Catalyst API"
	sayOwnService   = "a target of kind web names a Service of its own namespace alone"
)

var (
	gvkTarget = schema.GroupVersionKind{Group: "access.openova.io", Version: "v1alpha1", Kind: "AccessTarget"}
	gvrTarget = schema.GroupVersionResource{Group: "access.openova.io", Version: "v1alpha1", Resource: "accesstargets"}
	gvkGrant  = schema.GroupVersionKind{Group: "access.openova.io", Version: "v1alpha1", Kind: "AccessGrant"}
	gvrGrant  = schema.GroupVersionResource{Group: "access.openova.io", Version: "v1alpha1", Resource: "accessgrants"}
)

// nodeTarget is target cp-1 of kind ssh in namespace ns at the address of a
// node; node sets spec.ssh.node when not nil.
func nodeTarget(ns, host string, node any) map[string]any {
	ssh := map[string]any{"host": host, "principals": []any{"catalyst"}}
	if node != nil {
		ssh["node"] = node
	}
	return map[string]any{
		"apiVersion": "access.openova.io/v1alpha1", "kind": "AccessTarget",
		"metadata": map[string]any{"name": "cp-1", "namespace": ns},
		"spec":     map[string]any{"kind": "ssh", "maxDuration": "1h", "ssh": ssh},
	}
}

// webTarget is target web-app of kind web in namespace ns, at the first host,
// allowed the hosts.
func webTarget(ns string, hosts ...string) map[string]any {
	allowed := make([]any, len(hosts))
	for i, h := range hosts {
		allowed[i] = h
	}
	return map[string]any{
		"apiVersion": "access.openova.io/v1alpha1", "kind": "AccessTarget",
		"metadata": map[string]any{"name": "web-app", "namespace": ns},
		"spec": map[string]any{"kind": "web", "maxDuration": "1h",
			"web": map[string]any{"url": "https://" + hosts[0] + "/", "allowedHosts": allowed}},
	}
}

// targetRequest is one request on a target: the operation, the user, the
// target and, for an update, the target as it was.
type targetRequest struct {
	op       admission.Operation
	user     string
	obj, old map[string]any
}

func targetAttributes(r targetRequest) (*admission.VersionedAttributes, string) {
	var obj, old runtime.Object
	var opts runtime.Object = &metav1.CreateOptions{}
	named := r.obj
	switch r.op {
	case admission.Delete:
		old, opts = &unstructured.Unstructured{Object: r.obj}, &metav1.DeleteOptions{}
	case admission.Update:
		obj, old, opts = &unstructured.Unstructured{Object: r.obj}, &unstructured.Unstructured{Object: r.old}, &metav1.UpdateOptions{}
	default:
		obj = &unstructured.Unstructured{Object: r.obj}
	}
	u := unstructured.Unstructured{Object: named}
	gvk, gvr := gvkTarget, gvrTarget
	if u.GetKind() == gvkGrant.Kind {
		gvk, gvr = gvkGrant, gvrGrant
	}
	attr := admission.NewAttributesRecord(obj, old, gvk, u.GetNamespace(), u.GetName(), gvr, "", r.op, opts, false,
		&user.DefaultInfo{Name: r.user})
	return &admission.VersionedAttributes{Attributes: attr, VersionedKind: gvk, VersionedObject: obj, VersionedOldObject: old}, u.GetNamespace()
}

// targetRefusals evaluates the request and returns the sentences of the rules
// that refuse it, sorted; a rule that fails to evaluate is an error.
func targetRefusals(c compiled, r targetRequest) ([]string, error) {
	attr, name := targetAttributes(r)
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name}}
	res := c.validator.Validate(context.Background(), attr.GetResource(), attr, nil, ns, celconfig.RuntimeCELCostBudget, nil)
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

type targetRow struct {
	name string
	req  targetRequest
	// want are the sentences that refuse the request; none: admitted.
	want []string
}

func targetRows() []targetRow {
	ssh := map[string]any{
		"apiVersion": "access.openova.io/v1alpha1", "kind": "AccessTarget",
		"metadata": map[string]any{"name": "shell", "namespace": "acme"},
		"spec":     map[string]any{"kind": "ssh", "maxDuration": "1h", "ssh": map[string]any{"host": "shell.acme.svc"}},
	}
	other := webTarget("acme", "site.other.svc")
	node, moved := nodeTarget("guacamole", "10.0.0.11", true), nodeTarget("guacamole", "10.0.0.21", true)
	notNode, nodeFalse := nodeTarget("guacamole", "10.0.0.11", nil), nodeTarget("guacamole", "10.0.0.11", false)
	grant := map[string]any{
		"apiVersion": "access.openova.io/v1alpha1", "kind": "AccessGrant",
		"metadata": map[string]any{"name": "cp-1", "namespace": "guacamole"},
		"spec":     map[string]any{"ssh": map[string]any{"node": true}},
	}
	return []targetRow{
		// The targets of the nodes of the cluster (ACC-240): helm-controller
		// writes them in the release namespace alone.
		{"the chart writes a target of a node", targetRequest{admission.Create, helm, node, nil}, nil},
		{"the chart moves a target of a node to another address", targetRequest{admission.Update, helm, moved, node}, nil},
		{"the chart deletes a target of a node", targetRequest{admission.Delete, helm, node, nil}, nil},
		{"the chart writes a target of a node in another namespace",
			targetRequest{admission.Create, helm, nodeTarget("acme", "10.0.0.11", true), nil}, []string{sayGitOnly}},
		{"the chart deletes a target of a node in another namespace",
			targetRequest{admission.Delete, helm, nodeTarget("acme", "10.0.0.11", true), nil}, []string{sayGitOnly}},
		{"the chart writes a target of kind ssh that is not of a node", targetRequest{admission.Create, helm, notNode, nil}, []string{sayGitOnly}},
		{"the chart writes a target whose ssh.node is false", targetRequest{admission.Create, helm, nodeFalse, nil}, []string{sayGitOnly}},
		{"the chart writes a target of kind web", targetRequest{admission.Create, helm, webTarget("guacamole", "app.acme.example"), nil},
			[]string{sayGitOnly}},
		{"the chart makes a target of a node of another target", targetRequest{admission.Update, helm, node, notNode}, []string{sayGitOnly}},
		{"the chart makes another target of a target of a node", targetRequest{admission.Update, helm, notNode, node}, []string{sayGitOnly}},
		{"the chart makes a target of a node of a target whose ssh.node is false",
			targetRequest{admission.Update, helm, node, nodeFalse}, []string{sayGitOnly}},
		{"the chart deletes a target that is not of a node", targetRequest{admission.Delete, helm, notNode, nil}, []string{sayGitOnly}},
		{"the chart writes a grant", targetRequest{admission.Create, helm, grant, nil}, []string{sayGrantGitOnly}},
		{"another account of Flux writes a target of a node",
			targetRequest{admission.Create, "system:serviceaccount:flux-system:source-controller", node, nil}, []string{sayGitOnly}},
		{"a namespace admin writes a target of a node", targetRequest{admission.Create, "jane", node, nil}, []string{sayGitOnly}},
		{"Git writes a target of a node", targetRequest{admission.Create, flux, node, nil}, nil},
		{"Git writes a target of a public host", targetRequest{admission.Create, flux, webTarget("acme", "app.acme.example"), nil}, nil},
		{"Git writes a target of a Service of its namespace", targetRequest{admission.Create, flux, webTarget("acme", "site.acme.svc"), nil}, nil},
		{"Git writes a target of a Service of its namespace, in the long form, and a public host",
			targetRequest{admission.Create, flux, webTarget("acme", "site.acme.svc.cluster.local", "app.acme.example"), nil}, nil},
		{"Git writes a target of a Service of another namespace", targetRequest{admission.Create, flux, other, nil}, []string{sayOwnService}},
		{"Git writes a target of the secret store's Service, in the long form",
			targetRequest{admission.Create, flux, webTarget("acme", "app.acme.example", "openbao.openbao.svc.cluster.local"), nil}, []string{sayOwnService}},
		{"a namespace whose name ends another's names that other's Service",
			targetRequest{admission.Create, flux, webTarget("cme", "site.acme.svc"), nil}, []string{sayOwnService}},
		{"Git changes a target to a Service of another namespace",
			targetRequest{admission.Update, flux, other, webTarget("acme", "site.acme.svc")}, []string{sayOwnService}},
		{"Git deletes a target of a Service of another namespace", targetRequest{admission.Delete, flux, other, nil}, nil},
		{"the controller writes the metadata of a stored target, spec unchanged", targetRequest{admission.Update, controller, other, other}, nil},
		{"Git writes a target of kind ssh on a host of the cluster's domain", targetRequest{admission.Create, flux, ssh, nil}, nil},
		{"a namespace admin writes a target of a public host", targetRequest{admission.Create, "jane", webTarget("acme", "app.acme.example"), nil},
			[]string{sayGitOnly}},
		{"a namespace admin writes a target of a Service of another namespace", targetRequest{admission.Create, "jane", other, nil},
			[]string{sayGitOnly, sayOwnService}},
	}
}

func checkTargetRows(t *testing.T, c compiled, table []targetRow) {
	t.Helper()
	if len(c.errs) > 0 {
		t.Fatalf("the policy does not compile: %v", c.errs)
	}
	for _, r := range table {
		got, err := targetRefusals(c, r.req)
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

// TestAccessKindsEvaluates: the table, under both cost modes, and the
// sentences of the policy in their order.
func TestAccessKindsEvaluates(t *testing.T) {
	pol, _ := renderPolicy(t, kindsTemplate, kindsName)
	for _, strict := range []bool{false, true} {
		t.Run(fmt.Sprintf("strictCost=%t", strict), func(t *testing.T) { checkTargetRows(t, compile(pol, strict), targetRows()) })
	}
	var said []string
	for _, v := range pol.Spec.Validations {
		said = append(said, v.Message)
	}
	if want := []string{"", sayOwnService}; !reflect.DeepEqual(said, want) {
		t.Errorf("the validations say %q, want %q (the first speaks by its messageExpression)", said, want)
	}
}

// TestEveryAccessKindsRuleHasARow drops each validation in turn: a row must
// then change its verdict.
func TestEveryAccessKindsRuleHasARow(t *testing.T) {
	pol, _ := renderPolicy(t, kindsTemplate, kindsName)
	for i := range pol.Spec.Validations {
		mutant := pol.DeepCopy()
		mutant.Spec.Validations = append(mutant.Spec.Validations[:i:i], mutant.Spec.Validations[i+1:]...)
		c := compile(mutant, true)
		red := 0
		for _, r := range targetRows() {
			got, err := targetRefusals(c, r.req)
			want := append([]string(nil), r.want...)
			sort.Strings(want)
			if err == nil && len(got)+len(want) > 0 && !reflect.DeepEqual(got, want) {
				red++
			}
		}
		if red == 0 {
			t.Errorf("without the rule %d (%q) every row keeps its verdict", i, pol.Spec.Validations[i].Message)
		}
	}
}
