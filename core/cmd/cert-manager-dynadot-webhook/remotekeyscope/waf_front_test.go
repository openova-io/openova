package remotekeyscope

// The admission rule openova-webapplicationfirewall of bp-crossplane-claims,
// evaluated (NET-626, ADR-0050): the front listener of waf-coraza holds the
// one HTTPS port of the region's edge nodes, so a region accepts one such
// object, for the shared Gateway and under its name.

import (
	"context"
	"os/exec"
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

const claimsChart = "../../../../platform/crossplane-claims/chart"

// renderFirewallRule renders the rule for a pack whose default implementation is def.
func renderFirewallRule(t *testing.T, def string) *admissionregistrationv1.ValidatingAdmissionPolicy {
	t.Helper()
	if out, err := exec.Command("sh", helmDep, "build", claimsChart).CombinedOutput(); err != nil {
		t.Fatalf("helm-dep.sh build %s: %v\n%s", claimsChart, err, out)
	}
	out, err := exec.Command("helm", "template", "claims", claimsChart, "--show-only", "templates/policies/waf-admission.yaml",
		"--set", "defaults.waf="+def).CombinedOutput() // #nosec G204 -- fixed helm arguments of this test
	if err != nil {
		t.Fatalf("helm template: %v\n%s", err, out)
	}
	pol, _ := decodeNamed(t, out, "openova-webapplicationfirewall")
	return pol
}

// firewall is an object ns/name for the Gateway gateway; crossplane is its spec.crossplane, nil for none.
func firewall(ns, name, gateway string, crossplane map[string]any) map[string]any {
	spec := map[string]any{
		"gatewayRef": map[string]any{"name": gateway},
		"mode":       "detect",
		"level":      int64(1),
		"ruleSet":    map[string]any{"version": "4.14.0"},
	}
	if crossplane != nil {
		spec["crossplane"] = crossplane
	}
	return map[string]any{
		"apiVersion": "compose.openova.io/v1alpha1",
		"kind":       "WebApplicationFirewall",
		"metadata":   map[string]any{"name": name, "namespace": ns, "creationTimestamp": "2026-12-28T10:00:00Z"},
		"spec":       spec,
	}
}

func implementation(name string) map[string]any {
	return map[string]any{"compositionRef": map[string]any{"name": name}}
}

// firewallRefusals returns the sentences that refuse writing obj over old (nil: a create).
func firewallRefusals(t *testing.T, c compiled, obj, old map[string]any) []string {
	t.Helper()
	gvk := schema.GroupVersionKind{Group: "compose.openova.io", Version: "v1alpha1", Kind: "WebApplicationFirewall"}
	gvr := gvk.GroupVersion().WithResource("webapplicationfirewalls")
	u := &unstructured.Unstructured{Object: obj}
	var before runtime.Object
	var opts runtime.Object = &metav1.CreateOptions{}
	op := admission.Create
	if old != nil {
		before, opts, op = &unstructured.Unstructured{Object: old}, &metav1.UpdateOptions{}, admission.Update
	}
	attr := &admission.VersionedAttributes{
		Attributes: admission.NewAttributesRecord(u, before, gvk, u.GetNamespace(), u.GetName(), gvr, "", op, opts, false,
			&user.DefaultInfo{Name: "writer"}),
		VersionedKind: gvk, VersionedObject: u, VersionedOldObject: before,
	}
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: u.GetNamespace()}}
	var out []string
	for _, d := range c.validator.Validate(context.Background(), gvr, attr, nil, ns, celconfig.RuntimeCELCostBudget, nil).Decisions {
		if d.Evaluation == validating.EvalError {
			t.Fatalf("a rule fails to evaluate: %s", d.Message)
		}
		if d.Action == validating.ActionDeny {
			out = append(out, d.Message)
		}
	}
	return out
}

func TestOneFirewallListenerPerRegion(t *testing.T) {
	const shared = "cilium-gateway"
	coraza, native := implementation("waf-coraza"), implementation("waf-native")
	selector := map[string]any{"compositionSelector": map[string]any{"matchLabels": map[string]any{"a": "b"}}}
	standing := firewall("kube-system", "gateway-firewall", shared, coraza)
	rows := []struct {
		name, def string
		obj, old  map[string]any
		refused   bool
	}{
		{"the shared Gateway's own object", "waf-coraza", firewall("kube-system", shared, shared, coraza), nil, false},
		{"the same without an implementation: the default", "waf-coraza", firewall("kube-system", shared, shared, nil), nil, false},
		{"a second object for the shared Gateway", "waf-coraza", firewall("kube-system", "second", shared, coraza), nil, true},
		{"a second object on the default", "waf-coraza", firewall("kube-system", "second", shared, nil), nil, true},
		{"a second object by a selector", "waf-native", firewall("kube-system", "second", shared, selector), nil, true},
		{"another Gateway", "waf-coraza", firewall("kube-system", "cilium-gateway-cons", "cilium-gateway-console", coraza), nil, true},
		{"another Gateway under the shared name", "waf-coraza", firewall("kube-system", shared, "cilium-gateway-console", coraza), nil, true},
		{"a Gateway of the same name elsewhere", "waf-coraza", firewall("other", shared, shared, coraza), nil, true},
		{"the provider's own firewall", "waf-coraza", firewall("other", "second", "another", native), nil, false},
		{"the provider's own firewall as the default", "waf-native", firewall("other", "second", "another", nil), nil, false},
		{"coraza named where the provider's is the default", "waf-native", firewall("other", "second", "another", coraza), nil, true},
		{"a standing object stays editable", "waf-coraza", firewall("kube-system", "gateway-firewall", shared, coraza), standing, false},
		{"Crossplane writes the reference it chose", "waf-coraza", standing, firewall("kube-system", "gateway-firewall", shared, nil), false},
		{"a standing object moves to another Gateway", "waf-coraza", firewall("kube-system", "gateway-firewall", "another", coraza), standing, true},
		{"a provider's firewall turns into a listener", "waf-coraza", standing, firewall("kube-system", "gateway-firewall", shared, native), true},
	}
	policies := map[string]*admissionregistrationv1.ValidatingAdmissionPolicy{}
	for _, def := range []string{"waf-coraza", "waf-native"} {
		policies[def] = renderFirewallRule(t, def)
	}
	// wrong counts the rows a form of the rule decides wrongly.
	wrong := func(drop bool) []string {
		var out []string
		for _, r := range rows {
			pol := policies[r.def].DeepCopy()
			if drop {
				pol.Spec.Validations = pol.Spec.Validations[:len(pol.Spec.Validations)-1]
			}
			c := compile(pol, true)
			if len(c.errs) > 0 {
				t.Fatalf("the rule does not compile: %s", strings.Join(c.errs, "; "))
			}
			got := firewallRefusals(t, c, r.obj, r.old)
			if (len(got) > 0) != r.refused || (r.refused && !strings.Contains(got[0], "a region has one such firewall")) {
				out = append(out, r.name+": refused by "+strings.Join(got, " | "))
			}
		}
		return out
	}
	for _, w := range wrong(false) {
		t.Error(w)
	}
	if n := len(wrong(true)); n == 0 {
		t.Error("without its last validation the policy still decides every row: the table proves nothing")
	}
}
