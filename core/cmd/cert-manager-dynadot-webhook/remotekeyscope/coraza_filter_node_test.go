package remotekeyscope

// The admission rule coraza-filter-node of the firewall's gate, evaluated
// (NET-626, ADR-0050): the service account that says "this node holds the
// filter file" may patch nodes, and the rule leaves it one label of its own
// node.

import (
	"context"
	"os"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apiserver/pkg/admission"
	"k8s.io/apiserver/pkg/admission/plugin/policy/validating"
	celconfig "k8s.io/apiserver/pkg/apis/cel"
	"k8s.io/apiserver/pkg/authentication/user"
)

const (
	filterNodeGate  = "../../../../clusters/_template/sovereign-firewall/gate/node-label.yaml"
	filterNodeLabel = "catalyst.openova.io/coraza-filter"
)

func TestTheFilterLabellerWritesOneLabelOfItsOwnNode(t *testing.T) {
	raw, err := os.ReadFile(filterNodeGate)
	if err != nil {
		t.Fatal(err)
	}
	pol, bind := decodeNamed(t, raw, "coraza-filter-node")
	if len(bind.Spec.ValidationActions) != 1 || bind.Spec.ValidationActions[0] != "Deny" || bind.Spec.MatchResources != nil {
		t.Fatalf("the binding does not refuse everywhere: %+v", bind.Spec)
	}
	// The condition only narrows the rule to the labeller; the kubelet and the
	// controllers write nodes all the time.
	if c := pol.Spec.MatchConditions; len(c) != 1 ||
		c[0].Expression != "request.userInfo.username == 'system:serviceaccount:kube-system:coraza-filter-node'" {
		t.Fatalf("the rule is for %+v, want the labeller's service account alone", c)
	}
	rule := compile(pol, true)
	if len(rule.errs) != 0 {
		t.Fatalf("the rule does not compile: %v", rule.errs)
	}

	node := func(change func(*corev1.Node)) *corev1.Node {
		n := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "edge-1",
			Labels:      map[string]string{"catalyst.openova.io/node-role": "edge", "a": "b"},
			Annotations: map[string]string{"c": "d"}}}
		if change != nil {
			change(n)
		}
		return n
	}
	placed := func(n *corev1.Node) { n.Labels[filterNodeLabel] = "placed" }
	rows := []struct {
		name     string
		on       string // the node of the token, "" for a token without one
		old, obj *corev1.Node
		refused  string // a part of the message, "" when admitted
	}{
		{"the label on its own node", "edge-1", node(nil), node(placed), ""},
		{"the same again", "edge-1", node(placed), node(placed), ""},
		{"another node", "edge-2", node(nil), node(placed), "only the node it runs on"},
		{"a token without a node", "", node(nil), node(placed), "only the node it runs on"},
		{"a second label", "edge-1", node(nil), node(func(n *corev1.Node) { placed(n); n.Labels["x"] = "y" }), "sets no label but"},
		{"another value of a label", "edge-1", node(nil), node(func(n *corev1.Node) { placed(n); n.Labels["a"] = "z" }), "sets no label but"},
		{"a label removed", "edge-1", node(nil), node(func(n *corev1.Node) { placed(n); delete(n.Labels, "a") }), "sets no label but"},
		{"an annotation", "edge-1", node(nil), node(func(n *corev1.Node) { n.Annotations["c"] = "e" }), "nothing of a node but its label"},
		{"a taint", "edge-1", node(nil), node(func(n *corev1.Node) {
			n.Spec.Taints = []corev1.Taint{{Key: "k", Effect: corev1.TaintEffectNoSchedule}}
		}), "nothing of a node but its label"},
		{"the node cordoned", "edge-1", node(nil), node(func(n *corev1.Node) { n.Spec.Unschedulable = true }), "nothing of a node but its label"},
		{"a finalizer", "edge-1", node(nil), node(func(n *corev1.Node) { n.Finalizers = []string{"x/y"} }), "nothing of a node but its label"},
	}
	gvk := corev1.SchemeGroupVersion.WithKind("Node")
	gvr := corev1.SchemeGroupVersion.WithResource("nodes")
	for _, r := range rows {
		t.Run(r.name, func(t *testing.T) {
			who := &user.DefaultInfo{Name: "system:serviceaccount:kube-system:coraza-filter-node", Extra: map[string][]string{}}
			if r.on != "" {
				who.Extra["authentication.kubernetes.io/node-name"] = []string{r.on}
			}
			attr := &admission.VersionedAttributes{
				Attributes:    admission.NewAttributesRecord(r.obj, r.old, gvk, "", r.obj.Name, gvr, "", admission.Update, &metav1.UpdateOptions{}, false, who),
				VersionedKind: gvk, VersionedObject: r.obj, VersionedOldObject: r.old,
			}
			var denied []string
			for _, d := range rule.validator.Validate(context.Background(), gvr, attr, nil, nil, celconfig.RuntimeCELCostBudget, nil).Decisions {
				if d.Evaluation == validating.EvalError {
					t.Fatalf("the rule fails to evaluate: %s", d.Message)
				}
				if d.Action == validating.ActionDeny {
					denied = append(denied, d.Message)
				}
			}
			switch {
			case r.refused == "" && len(denied) != 0:
				t.Fatalf("refused: %v", denied)
			case r.refused != "" && (len(denied) != 1 || !strings.Contains(denied[0], r.refused)):
				t.Fatalf("refused with %v, want one message with %q", denied, r.refused)
			}
		})
	}
}
