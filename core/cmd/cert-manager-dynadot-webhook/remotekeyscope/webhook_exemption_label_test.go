package remotekeyscope

// The admission rule webhook-exemption-label of bp-kyverno (SEC-648): the label
// that takes an object out of the policy engine's webhooks is written only by
// the identities that install and run the network agent. Evaluated like the
// other rules of this package, on a render of platform/kyverno/chart; the
// agent's own objects are those of a render of platform/cilium/chart.

import (
	"bytes"
	"fmt"
	"os/exec"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"

	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime/schema"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
)

const (
	exemptionPolicy   = "webhook-exemption-label"
	exemptionTemplate = "templates/webhook-exemption-label.yaml"
	kyvernoChart      = repoRoot + "/platform/kyverno/chart"
	ciliumChart       = repoRoot + "/platform/cilium/chart"
	partOf            = "app.kubernetes.io/part-of"
	helmController    = saPrefix + "flux-system:helm-controller"
	networkOperator   = saPrefix + "kube-system:cilium-operator"
	networkAgent      = saPrefix + "kube-system:cilium"
	// syncer is the account that writes the objects of an Organization's cluster.
	syncer = saPrefix + "acme:vc-vcluster"
)

// exemptionKinds are the kinds of this rule's requests beside those of
// store_account_scope_test.go, whose rule matches none of these.
var exemptionKinds = map[string]schema.GroupVersionResource{
	"HTTPRoute":          {Group: "gateway.networking.k8s.io", Version: "v1", Resource: "httproutes"},
	"Namespace":          {Version: "v1", Resource: "namespaces"},
	"Service":            {Version: "v1", Resource: "services"},
	"Role":               {Group: "rbac.authorization.k8s.io", Version: "v1", Resource: "roles"},
	"RoleBinding":        {Group: "rbac.authorization.k8s.io", Version: "v1", Resource: "rolebindings"},
	"ClusterRole":        {Group: "rbac.authorization.k8s.io", Version: "v1", Resource: "clusterroles"},
	"ClusterRoleBinding": {Group: "rbac.authorization.k8s.io", Version: "v1", Resource: "clusterrolebindings"},
}

// scopedResource is the group, version and resource of a kind of either rule.
func scopedResource(kind string) (schema.GroupVersionResource, bool) {
	if gvr, ok := scopedKinds[kind]; ok {
		return gvr, true
	}
	gvr, ok := exemptionKinds[kind]
	return gvr, ok
}

// chartRender is a render of a chart whose dependencies are built once.
type chartRender struct {
	once sync.Once
	err  error
}

var kyvernoRender, ciliumRender chartRender

func (c *chartRender) template(t *testing.T, chart string, args ...string) ([]byte, error) {
	t.Helper()
	c.once.Do(func() {
		if out, err := exec.Command("sh", helmDep, "build", chart).CombinedOutput(); err != nil {
			c.err = fmt.Errorf("sh %s build %s: %v\n%s", helmDep, chart, err, out)
		}
	})
	if c.err != nil {
		t.Fatal(c.err)
	}
	// #nosec G204 -- the arguments are constants of this test.
	cmd := exec.Command("helm", append([]string{"template", chart}, args...)...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return stderr.Bytes(), err
	}
	return out, nil
}

func renderExemption(t *testing.T, args ...string) *admissionregistrationv1.ValidatingAdmissionPolicy {
	t.Helper()
	out, err := kyvernoRender.template(t, kyvernoChart, append([]string{"--namespace", "kyverno", "--show-only", exemptionTemplate}, args...)...)
	if err != nil {
		t.Fatalf("helm template %v: %v\n%s", args, err, out)
	}
	pol, bind := decodeNamed(t, out, exemptionPolicy)
	if bind.Spec.PolicyName != pol.Name || bind.Spec.MatchResources != nil ||
		!slices.Equal(bind.Spec.ValidationActions, []admissionregistrationv1.ValidationAction{admissionregistrationv1.Deny}) {
		t.Errorf("binding: policyName %q actions %v matchResources %v, want %q [Deny] and none", bind.Spec.PolicyName, bind.Spec.ValidationActions, bind.Spec.MatchResources, pol.Name)
	}
	return pol
}

// agentObjects are the objects of the network agent's chart with the label, as
// Helm sends them: with the annotations of the release cilium/kube-system.
func agentObjects(t *testing.T) []*unstructured.Unstructured {
	t.Helper()
	args := []string{"--name-template", "cilium", "--namespace", "kube-system",
		"--set", "cilium.k8sServiceHost=192.0.2.1,cilium.ipv4NativeRoutingCIDR=198.51.100.0/24,cilium.hubble.relay.enabled=true,cilium.hubble.ui.enabled=true"}
	for _, kind := range []string{"GatewayClass", "Gateway", "HTTPRoute", "GRPCRoute", "TLSRoute", "ReferenceGrant", "BackendTLSPolicy"} {
		args = append(args, "--api-versions", "gateway.networking.k8s.io/v1/"+kind)
	}
	out, err := ciliumRender.template(t, ciliumChart, args...)
	if err != nil {
		t.Fatalf("helm template of the network agent: %v\n%s", err, out)
	}
	var objs []*unstructured.Unstructured
	dec := utilyaml.NewYAMLOrJSONDecoder(bytes.NewReader(out), 4096)
	for {
		var doc map[string]any
		if err := dec.Decode(&doc); err != nil {
			break
		}
		o := &unstructured.Unstructured{Object: doc}
		if doc != nil && o.GetLabels()[partOf] == "cilium" {
			objs = append(objs, annotated(o, "meta.helm.sh/release-name", "cilium", "meta.helm.sh/release-namespace", "kube-system"))
		}
	}
	return objs
}

func annotated(o *unstructured.Unstructured, pairs ...string) *unstructured.Unstructured {
	out, all := o.DeepCopy(), map[string]string{}
	for k, v := range o.GetAnnotations() {
		all[k] = v
	}
	for i := 0; i < len(pairs); i += 2 {
		all[pairs[i]] = pairs[i+1]
	}
	out.SetAnnotations(all)
	return out
}

func partOfAgent(o *unstructured.Unstructured) *unstructured.Unstructured {
	out, all := o.DeepCopy(), map[string]string{partOf: "cilium"}
	for k, v := range o.GetLabels() {
		all[k] = v
	}
	out.SetLabels(all)
	return out
}

func route(ns string, hosts ...any) *unstructured.Unstructured {
	spec := map[string]any{"parentRefs": []any{map[string]any{"name": "cilium-gateway-console", "namespace": "kube-system"}}}
	if len(hosts) > 0 {
		spec["hostnames"] = hosts
	}
	return scopedObject("HTTPRoute", ns, "page", map[string]any{"spec": spec})
}

// with returns o with one more field at path.
func with(o *unstructured.Unstructured, v any, path ...string) *unstructured.Unstructured {
	out := o.DeepCopy()
	if err := unstructured.SetNestedField(out.Object, v, path...); err != nil {
		panic(err)
	}
	return out
}

func exemptionTable(t *testing.T) []accountRequest {
	t.Helper()
	masters := []string{"system:masters", "system:authenticated"}
	var table []accountRequest
	add := func(admit bool, name, who string, groups []string, sub string, obj, old *unstructured.Unstructured) {
		table = append(table, accountRequest{name: name, user: who, groups: groups, sub: sub, obj: obj, old: old, admit: admit})
	}
	console, own, open := route("acme", "console.acme.orgs.example"), route("acme", "blog.acme.orgs.example"), route("acme")

	// An Organization's own objects.
	for name, r := range map[string]*unstructured.Unstructured{"the console's host": console, "no host": open, "its own host": own} {
		add(false, "a labelled route with "+name, syncer, nil, "", partOfAgent(r), nil)
		add(true, "a route without the label, "+name, syncer, nil, "", r, nil)
		add(false, "the label added to a route with "+name, syncer, nil, "", partOfAgent(r), r)
		add(true, "the label taken off a route with "+name, syncer, nil, "", r, partOfAgent(r))
		add(true, "the same labelled route by the operator, "+name, networkOperator, nil, "", partOfAgent(r), nil)
		add(true, "the same labelled route by the agent, "+name, networkAgent, nil, "", partOfAgent(r), nil)
		add(true, "the same labelled route by the administrator, "+name, "system:admin", masters, "", partOfAgent(r), nil)
	}
	for _, kind := range podMakers {
		o := workload(kind, "acme", "", "a:1")
		add(false, "a labelled "+kind, syncer, nil, "", partOfAgent(o), nil)
	}
	add(false, "a labelled Pod by the controller that copies a template", kubeController+"replicaset-controller", nil, "", partOfAgent(workload("Pod", "acme", "", "a:1")), nil)
	add(false, "a labelled ClusterRole", ordinary, nil, "", partOfAgent(scopedObject("ClusterRole", "", "reader", nil)), nil)
	add(false, "a labelled Namespace", saPrefix+"flux-system:kustomize-controller", nil, "", partOfAgent(scopedObject("Namespace", "", "acme", nil)), nil)
	add(false, "a labelled route by a name like the operator's", saPrefix+"acme:cilium-operator", nil, "", partOfAgent(console), nil)

	// Flux writes the releases of the Organizations too: only the agent's own release counts.
	release := func(o *unstructured.Unstructured, name, ns string) *unstructured.Unstructured {
		return annotated(o, "meta.helm.sh/release-name", name, "meta.helm.sh/release-namespace", ns)
	}
	add(false, "a labelled route of another release", helmController, nil, "", release(partOfAgent(console), "blog", "acme"), nil)
	add(false, "a labelled route of a release of the same name", helmController, nil, "", release(partOfAgent(console), "cilium", "acme"), nil)
	add(false, "a labelled route of another release of the agent's namespace", helmController, nil, "", release(partOfAgent(console), "blog", "kube-system"), nil)
	add(false, "a labelled route without a release", helmController, nil, "", partOfAgent(console), nil)
	add(false, "a labelled hook with the annotations of the agent's release", helmController, nil, "", annotated(release(partOfAgent(console), "cilium", "kube-system"), "helm.sh/hook", "post-install"), nil)
	add(false, "the annotations of the agent's release, by an Organization", syncer, nil, "", release(partOfAgent(console), "cilium", "kube-system"), nil)

	// An object that carries the label already.
	was := with(partOfAgent(console), map[string]any{"parents": []any{}}, "status")
	add(true, "a status written by a controller", ordinary, nil, "status", with(was, map[string]any{"parents": []any{"x"}}, "status"), was)
	add(true, "a status of an object without the label", ordinary, nil, "status", with(own, map[string]any{"x": "y"}, "status"), own)
	add(false, "the label added through the status", syncer, nil, "status", partOfAgent(workload("Pod", "acme", "", "a:1")), workload("Pod", "acme", "", "a:1"))
	ns := scopedObject("Namespace", "", "agent-secrets", map[string]any{"spec": map[string]any{"finalizers": []any{"kubernetes"}}})
	add(true, "a labelled Namespace finalized", kubeController+"namespace-controller", nil, "finalize", with(partOfAgent(ns), []any{}, "spec", "finalizers"), partOfAgent(ns))
	add(false, "the label added while a Namespace is finalized", ordinary, nil, "finalize", partOfAgent(ns), ns)
	add(true, "a finalizer added", ordinary, nil, "", with(was, []any{"example.org/x"}, "metadata", "finalizers"), was)
	add(true, "an owner removed", kubeController+"generic-garbage-collector", nil, "", was, with(was, []any{map[string]any{"name": "gone", "uid": "u"}}, "metadata", "ownerReferences"))
	add(true, "nothing changed", syncer, nil, "", was, was)
	add(false, "another host", syncer, nil, "", with(was, []any{"console.beta.orgs.example"}, "spec", "hostnames"), was)
	add(false, "a field added", syncer, nil, "", with(was, "x", "more"), was)
	add(false, "a field removed", syncer, nil, "", was, with(was, "x", "more"))
	add(false, "an annotation changed", syncer, nil, "", annotated(was, "a", "b"), was)
	add(false, "another label changed", syncer, nil, "", with(was, "y", "metadata", "labels", "x"), was)
	add(true, "another host, by the operator", networkOperator, nil, "", with(was, []any{"blog.acme.orgs.example"}, "spec", "hostnames"), was)

	// A large object stays inside the cost budget of the rule.
	large := make([]any, 0, 2000)
	for i := range 2000 {
		large = append(large, map[string]any{"name": fmt.Sprintf("NAME_%d", i), "value": strings.Repeat("v", 200)})
	}
	big := with(was, large, "spec", "rules")
	add(true, "a large object with a finalizer added", ordinary, nil, "", with(big, []any{"example.org/x"}, "metadata", "finalizers"), big)

	// The network agent's own objects, by each identity that installs them.
	objs := agentObjects(t)
	if len(objs) < 20 {
		t.Fatalf("the network agent's chart renders %d objects with the label; the names of its values or the label changed", len(objs))
	}
	for _, o := range objs {
		if _, ok := scopedResource(o.GetKind()); !ok {
			t.Fatalf("no resource of kind %q in this test", o.GetKind())
		}
		name := fmt.Sprintf("the agent's %s %s/%s", o.GetKind(), o.GetNamespace(), o.GetName())
		old := with(o, "before", "metadata", "labels", "helm.sh/chart")
		add(true, name+", Flux", helmController, nil, "", o, nil)
		add(true, name+" upgraded, Flux", helmController, nil, "", o, old)
		add(true, name+", first boot", "system:admin", masters, "", o, nil)
		add(true, name+" upgraded, first boot", "system:admin", masters, "", o, old)
		if o.GetNamespace() == "" || o.GetNamespace() == "cilium-secrets" {
			add(false, name+", ordinary", ordinary, nil, "", o, nil)
		}
	}
	return table
}

// selects says whether the API server asks the rule about r: the namespace of
// the object, and the label on the new or on the old object.
func selects(t *testing.T, pol *admissionregistrationv1.ValidatingAdmissionPolicy, r accountRequest) bool {
	t.Helper()
	inNS, err := metav1.LabelSelectorAsSelector(pol.Spec.MatchConstraints.NamespaceSelector)
	if err != nil {
		t.Fatal(err)
	}
	marked, err := metav1.LabelSelectorAsSelector(pol.Spec.MatchConstraints.ObjectSelector)
	if err != nil {
		t.Fatal(err)
	}
	ns := r.obj.GetNamespace()
	if ns != "" && !inNS.Matches(labels.Set{"kubernetes.io/metadata.name": ns}) {
		return false
	}
	return marked.Matches(labels.Set(r.obj.GetLabels())) || (r.old != nil && marked.Matches(labels.Set(r.old.GetLabels())))
}

// wrongExemption lists the requests that the rule, with its selectors, decides
// otherwise than the table says.
func wrongExemption(t *testing.T, pol *admissionregistrationv1.ValidatingAdmissionPolicy, table []accountRequest) []string {
	t.Helper()
	c := compile(pol, true)
	if len(c.errs) > 0 {
		t.Fatal(strings.Join(c.errs, "\n"))
	}
	var out []string
	var asked []accountRequest
	for _, r := range table {
		if selects(t, pol, r) {
			asked = append(asked, r)
		} else if !r.admit {
			out = append(out, r.name+": the rule is not asked")
		}
	}
	return append(out, wrong(t, c, asked)...)
}

func TestWebhookExemptionLabel(t *testing.T) {
	pol := renderExemption(t)
	if pol.Spec.FailurePolicy == nil || *pol.Spec.FailurePolicy != admissionregistrationv1.Fail {
		t.Errorf("failurePolicy %v, want Fail", pol.Spec.FailurePolicy)
	}
	if len(pol.Spec.MatchConditions) != 0 || len(pol.Spec.MatchConstraints.ExcludeResourceRules) != 0 {
		t.Error("the rule leaves out some requests")
	}
	all := []string{"*"}
	rules := pol.Spec.MatchConstraints.ResourceRules
	if len(rules) != 1 || len(rules[0].ResourceNames) != 0 || !slices.Equal(rules[0].APIGroups, all) || !slices.Equal(rules[0].APIVersions, all) ||
		!slices.Equal(rules[0].Resources, []string{"*", "*/status", "*/finalize"}) ||
		!slices.Equal(rules[0].Operations, []admissionregistrationv1.OperationType{admissionregistrationv1.Create, admissionregistrationv1.Update}) {
		t.Errorf("resourceRules %v, want create and update of every kind and its status", rules)
	}
	for _, w := range wrongExemption(t, pol, exemptionTable(t)) {
		t.Error(w)
	}
}

// The rule locks what the engine leaves out, where the engine is asked: read
// from the configuration the engine itself runs with.
func TestWebhookExemptionLabelFollowsTheExemption(t *testing.T) {
	for _, args := range [][]string{nil, {
		"--set", "kyverno.config.webhooks.objectSelector.matchExpressions[0].key=example.org/agent",
		"--set", "kyverno.config.webhooks.objectSelector.matchExpressions[0].operator=NotIn",
		"--set", "kyverno.config.webhooks.objectSelector.matchExpressions[0].values={one,two}"}} {
		pol := renderExemption(t, args...)
		out, err := kyvernoRender.template(t, kyvernoChart, append([]string{"--namespace", "kyverno", "--name-template", "kyverno", "--show-only", "charts/kyverno/templates/config/configmap.yaml"}, args...)...)
		if err != nil {
			t.Fatalf("the engine's configuration does not render: %v\n%s", err, out)
		}
		var cm map[string]any
		if err := utilyaml.Unmarshal(out, &cm); err != nil {
			t.Fatal(err)
		}
		text, _, _ := unstructured.NestedString(cm, "data", "webhooks")
		var engine struct{ NamespaceSelector, ObjectSelector *metav1.LabelSelector }
		if err := utilyaml.Unmarshal([]byte(text), &engine); err != nil {
			t.Fatalf("webhooks %q: %v", text, err)
		}
		got := pol.Spec.MatchConstraints.ObjectSelector.DeepCopy()
		if engine.ObjectSelector == nil || len(got.MatchExpressions) != 1 || got.MatchExpressions[0].Operator != metav1.LabelSelectorOpIn {
			t.Fatalf("the engine leaves out %v, the rule asks for %v", engine.ObjectSelector, got)
		}
		got.MatchExpressions[0].Operator = metav1.LabelSelectorOpNotIn
		if !reflect.DeepEqual(got, engine.ObjectSelector) {
			t.Errorf("the engine leaves out %v, the rule locks %v", engine.ObjectSelector, got)
		}
		// The rule may judge a namespace more than the engine (its own), never one less.
		judged, err := metav1.LabelSelectorAsSelector(pol.Spec.MatchConstraints.NamespaceSelector)
		if err != nil {
			t.Fatal(err)
		}
		asked, err := metav1.LabelSelectorAsSelector(engine.NamespaceSelector)
		if err != nil {
			t.Fatal(err)
		}
		for _, ns := range []string{"acme", "cilium-secrets", "kyverno", "kube-system", "catalyst-system"} {
			set := labels.Set{"kubernetes.io/metadata.name": ns}
			if asked.Matches(set) && !judged.Matches(set) {
				t.Errorf("the engine is asked in namespace %s and the rule is not", ns)
			}
		}
		if len(args) > 0 {
			c := compile(pol, true)
			if len(c.errs) > 0 {
				t.Fatal(strings.Join(c.errs, "\n"))
			}
			o := workload("Pod", "acme", "", "a:1")
			o.SetLabels(map[string]string{"example.org/agent": "two"})
			if w := wrong(t, c, []accountRequest{{name: "the other label", user: syncer, obj: o}}); len(w) > 0 {
				t.Error(w)
			}
		}
	}
	// An exemption the rule cannot lock, or a lock without writers, does not render.
	const expr = "kyverno.config.webhooks.objectSelector.matchExpressions[0]."
	for arg, want := range map[string]string{
		"kyverno.config.webhooks.objectSelector.matchLabels.a=b":      "locks one label",
		expr + "key=a," + expr + "operator=DoesNotExist":              "another exemption has no lock",
		expr + "key=a," + expr + "operator=In," + expr + "values={b}": "another exemption has no lock",
		"webhookExemptionLabel.accounts=null":                         "who may write the label",
		"webhookExemptionLabel.release.namespace=":                    "who may write the label",
	} {
		if out, err := kyvernoRender.template(t, kyvernoChart, "--namespace", "kyverno", "--show-only", exemptionTemplate, "--set", arg); err == nil || !strings.Contains(string(out), want) {
			t.Errorf("--set %s: %v, want a refusal with %q: %s", arg, err, want, out)
		}
	}
}

// Each part of the rule is needed: without it the table no longer holds.
func TestWebhookExemptionLabelHarnessCanFail(t *testing.T) {
	pol, table := renderExemption(t), exemptionTable(t)
	if w := wrongExemption(t, pol, table); len(w) > 0 {
		t.Fatalf("the table does not hold for the rule itself: %v", w)
	}
	mutate := func(name string, change func(*admissionregistrationv1.ValidatingAdmissionPolicy)) {
		mutant := pol.DeepCopy()
		change(mutant)
		if len(wrongExemption(t, mutant, table)) == 0 {
			t.Errorf("the table holds with %s", name)
		}
	}
	mutate("no validation", func(p *admissionregistrationv1.ValidatingAdmissionPolicy) { p.Spec.Validations[0].Expression = "true" })
	for i, v := range pol.Spec.Variables {
		for _, value := range []string{"true", "false"} {
			mutate(v.Name+" = "+value, func(p *admissionregistrationv1.ValidatingAdmissionPolicy) { p.Spec.Variables[i].Expression = value })
		}
	}
	for _, term := range []string{
		"object.metadata.?labels.orValue({}) == oldObject.metadata.?labels.orValue({}) &&",
		"object.metadata.?annotations.orValue({}) == oldObject.metadata.?annotations.orValue({}) &&",
		"&& oldObject.all(k, k in ['metadata', 'status'] || k in object)",
		"&& object[k] == oldObject[k]",
		"object.metadata.?annotations[?'meta.helm.sh/release-name'].orValue('') == 'cilium' &&",
		"object.metadata.?annotations[?'meta.helm.sh/release-namespace'].orValue('') == 'kube-system' &&",
		"&& !('helm.sh/hook' in object.metadata.?annotations.orValue({}))",
	} {
		mutate("no "+term, func(p *admissionregistrationv1.ValidatingAdmissionPolicy) {
			found := false
			for i := range p.Spec.Variables {
				if strings.Contains(p.Spec.Variables[i].Expression, term) {
					found = true
					p.Spec.Variables[i].Expression = strings.Replace(p.Spec.Variables[i].Expression, term, "", 1)
				}
			}
			if !found {
				t.Errorf("no variable holds %q", term)
			}
		})
	}
}
