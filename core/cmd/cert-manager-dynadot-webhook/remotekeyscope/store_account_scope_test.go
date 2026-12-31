package remotekeyscope

// The admission rule openbao-store-account-scope of bp-openbao: only the
// cluster's own components and Flux act as a service account of the platform's
// core namespaces. Evaluated like the other rules of this package, on a render
// of platform/openbao/chart, with the caller, the operation, the subresource
// and the old object of each request.

import (
	"bytes"
	"context"
	"fmt"
	"os/exec"
	"slices"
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

const (
	accountScopePolicy = "openbao-store-account-scope"
	saPrefix           = "system:serviceaccount:"
	administrator      = saPrefix + "kube-system:parent-bootstrap"
	kubeController     = saPrefix + "kube-system:"
	// ordinary is an account with rights of its own and no part in the rule.
	ordinary = saPrefix + "catalyst:some-program"
)

// scopedKinds is the group, version and resource of each kind of the rule.
var scopedKinds = map[string]schema.GroupVersionResource{
	"Secret":                {Version: "v1", Resource: "secrets"},
	"ConfigMap":             {Version: "v1", Resource: "configmaps"},
	"Pod":                   {Version: "v1", Resource: "pods"},
	"ReplicationController": {Version: "v1", Resource: "replicationcontrollers"},
	"TokenRequest":          {Version: "v1", Resource: "serviceaccounts"},
	"Deployment":            {Group: "apps", Version: "v1", Resource: "deployments"},
	"StatefulSet":           {Group: "apps", Version: "v1", Resource: "statefulsets"},
	"DaemonSet":             {Group: "apps", Version: "v1", Resource: "daemonsets"},
	"ReplicaSet":            {Group: "apps", Version: "v1", Resource: "replicasets"},
	"Job":                   {Group: "batch", Version: "v1", Resource: "jobs"},
	"CronJob":               {Group: "batch", Version: "v1", Resource: "cronjobs"},
}

// accountRequest is one request as the API server hands it to the rule.
type accountRequest struct {
	name   string
	user   string
	groups []string
	obj    *unstructured.Unstructured
	old    *unstructured.Unstructured // set: an update
	sub    string
	admit  bool
}

func renderAccountScope(t *testing.T, ns string, args ...string) (*admissionregistrationv1.ValidatingAdmissionPolicy, *admissionregistrationv1.ValidatingAdmissionPolicyBinding) {
	t.Helper()
	out, err := accountScopeTemplate(t, ns, args...)
	if err != nil {
		t.Fatalf("helm template %v: %v\n%s", args, err, out)
	}
	return decodeNamed(t, out, accountScopePolicy)
}

func accountScopeTemplate(t *testing.T, ns string, args ...string) ([]byte, error) {
	t.Helper()
	openbaoDepsOnce.Do(func() {
		openbaoDepsOut, openbaoDepsErr = exec.Command("sh", helmDep, "build", openbaoChart).CombinedOutput()
	})
	if openbaoDepsErr != nil {
		t.Fatalf("sh %s build %s: %v\n%s", helmDep, openbaoChart, openbaoDepsErr, openbaoDepsOut)
	}
	// #nosec G204 -- the arguments are constants of this test.
	cmd := exec.Command("helm", append([]string{"template", "openbao", openbaoChart, "--namespace", ns,
		"--show-only", "templates/store-account-scope.yaml"}, args...)...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return stderr.Bytes(), err
	}
	return out, nil
}

func scopedObject(kind, ns, name string, body map[string]any) *unstructured.Unstructured {
	gvr, _ := scopedResource(kind)
	api := schema.GroupVersion{Group: gvr.Group, Version: "v1"}.String()
	if kind == "TokenRequest" {
		api = "authentication.k8s.io/v1"
	}
	content := map[string]any{"apiVersion": api, "kind": kind, "metadata": map[string]any{"name": name, "namespace": ns}}
	for k, v := range body {
		content[k] = v
	}
	return &unstructured.Unstructured{Object: content}
}

// podBody is a Pod specification that runs as account; "" leaves it out.
func podBody(account, image string) map[string]any {
	spec := map[string]any{"containers": []any{map[string]any{"name": "main", "image": image}}}
	if account != "" {
		spec["serviceAccountName"] = account
	}
	return spec
}

// workload is an object of kind whose Pods run as account.
func workload(kind, ns, account, image string) *unstructured.Unstructured {
	template := map[string]any{"template": map[string]any{"spec": podBody(account, image)}}
	switch kind {
	case "Pod":
		return scopedObject(kind, ns, "probe", map[string]any{"spec": podBody(account, image)})
	case "CronJob":
		return scopedObject(kind, ns, "probe", map[string]any{"spec": map[string]any{"schedule": "0 0 * * *", "jobTemplate": map[string]any{"spec": template}}})
	}
	return scopedObject(kind, ns, "probe", map[string]any{"spec": template})
}

func secretOf(ns, kind string) *unstructured.Unstructured {
	return scopedObject("Secret", ns, "probe", map[string]any{"type": kind})
}

func tokenRequest(ns, account, boundKind string) *unstructured.Unstructured {
	spec := map[string]any{"audiences": []any{"openbao"}}
	if boundKind != "" {
		spec["boundObjectRef"] = map[string]any{"kind": boundKind, "name": "probe"}
	}
	return scopedObject("TokenRequest", ns, account, map[string]any{"spec": spec})
}

func scripts(name, text string) *unstructured.Unstructured {
	return scopedObject("ConfigMap", "openbao", name, map[string]any{"data": map[string]any{"run.sh": text}})
}

// tokenSecretFor is a token Secret of account.
func tokenSecretFor(ns, account string) *unstructured.Unstructured {
	obj := secretOf(ns, "kubernetes.io/service-account-token")
	obj.SetAnnotations(map[string]string{"kubernetes.io/service-account.name": account})
	return obj
}

func labelled(obj *unstructured.Unstructured) *unstructured.Unstructured {
	out := obj.DeepCopy()
	out.SetLabels(map[string]string{"probe": "yes"})
	return out
}

// evaluate returns the refusing decision of the rule on r, or its admission.
func evaluate(t *testing.T, c compiled, r accountRequest) validating.PolicyDecision {
	t.Helper()
	kind := r.obj.GetKind()
	gvr, ok := scopedResource(kind)
	if !ok {
		t.Fatalf("no resource of kind %q", kind)
	}
	sub := r.sub
	if kind == "TokenRequest" {
		sub = "token"
	}
	gvk := r.obj.GroupVersionKind()
	op, opts, old := admission.Create, runtime.Object(&metav1.CreateOptions{}), runtime.Object(nil)
	if r.old != nil {
		op, opts, old = admission.Update, &metav1.UpdateOptions{}, r.old
	}
	ns := r.obj.GetNamespace()
	attr := admission.NewAttributesRecord(r.obj, old, gvk, ns, r.obj.GetName(), gvr, sub, op, opts, false,
		&user.DefaultInfo{Name: r.user, Groups: r.groups})
	versioned := &admission.VersionedAttributes{Attributes: attr, VersionedKind: gvk, VersionedObject: r.obj, VersionedOldObject: old}
	res := c.validator.Validate(context.Background(), gvr, versioned, nil,
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}, celconfig.RuntimeCELCostBudget, nil)
	if len(res.Decisions) != c.n || c.n == 0 {
		t.Fatalf("%s: %d decisions, want %d", r.name, len(res.Decisions), c.n)
	}
	refusal := res.Decisions[0]
	for _, d := range res.Decisions {
		if d.Evaluation == validating.EvalError {
			return d
		}
		if d.Action == validating.ActionDeny && refusal.Action != validating.ActionDeny {
			refusal = d
		}
	}
	return refusal
}

// wrong lists the requests the rule decides otherwise than the table says.
func wrong(t *testing.T, c compiled, table []accountRequest) []string {
	t.Helper()
	var out []string
	for _, r := range table {
		d := evaluate(t, c, r)
		switch {
		case d.Evaluation == validating.EvalError:
			out = append(out, r.name+": evaluation error: "+d.Message)
		case (d.Action != validating.ActionDeny) != r.admit:
			out = append(out, fmt.Sprintf("%s: action %s (%s), want admit=%t", r.name, d.Action, d.Message, r.admit))
		case !r.admit && !strings.HasSuffix(d.Message, r.user+" is refused"):
			out = append(out, r.name+": the refusal does not name the caller: "+d.Message)
		}
	}
	return out
}

// The account the chart's kubernetesAuth names by default.
const secretOperator = saPrefix + "external-secrets-system:external-secrets"

var podMakers = []string{"Pod", "ReplicationController", "Deployment", "StatefulSet", "DaemonSet", "ReplicaSet", "Job", "CronJob"}

func accountTable() []accountRequest {
	const accountType = "kubernetes.io/service-account-token"
	node := []string{"system:nodes", "system:authenticated"}
	accounts := []string{"system:serviceaccounts", "system:serviceaccounts:catalyst", "system:authenticated"}
	var table []accountRequest
	add := func(admit bool, name, who string, groups []string, obj, old *unstructured.Unstructured) {
		table = append(table, accountRequest{name: name, user: who, groups: groups, obj: obj, old: old, admit: admit})
	}
	for _, ns := range []string{"openbao", "flux-system", "velero", "kube-system"} {
		add(false, ns+": token Secret, ordinary", ordinary, accounts, secretOf(ns, accountType), nil)
		add(false, ns+": token Secret changed, ordinary", ordinary, accounts, labelled(secretOf(ns, accountType)), secretOf(ns, accountType))
		add(true, ns+": other Secret, ordinary", ordinary, accounts, secretOf(ns, "Opaque"), nil)
		add(true, ns+": Secret without a type, ordinary", ordinary, accounts, scopedObject("Secret", ns, "probe", nil), nil)
		add(false, ns+": token request, ordinary", ordinary, accounts, tokenRequest(ns, "victim", ""), nil)
		add(false, ns+": token request, a person", "someone@example.org", []string{"platform-admins"}, tokenRequest(ns, "victim", ""), nil)
		add(false, ns+": token request bound to a Pod, ordinary", ordinary, accounts, tokenRequest(ns, "victim", "Pod"), nil)
		add(true, ns+": token request, the node of the Pod", "system:node:n1", node, tokenRequest(ns, "victim", "Pod"), nil)
		add(false, ns+": token request without a Pod, a node", "system:node:n1", node, tokenRequest(ns, "victim", ""), nil)
		add(false, ns+": a node's name without its group", "system:node:n1", accounts, tokenRequest(ns, "victim", "Pod"), nil)
		add(true, ns+": token request, as itself", saPrefix+ns+":victim", accounts, tokenRequest(ns, "victim", ""), nil)
		for _, kind := range podMakers {
			was := workload(kind, ns, "victim", "a:1")
			add(false, ns+": "+kind+", ordinary", ordinary, accounts, was, nil)
			add(false, ns+": "+kind+" of the default account, ordinary", ordinary, accounts, workload(kind, ns, "", "a:1"), nil)
			add(false, ns+": "+kind+" with another image, ordinary", ordinary, accounts, workload(kind, ns, "victim", "b:1"), was)
			add(false, ns+": "+kind+", a neighbour account", saPrefix+ns+":neighbour", accounts, was, nil)
			add(false, ns+": "+kind+" moved to another account, ordinary", ordinary, accounts, workload(kind, ns, "other", "a:1"), was)
			add(false, ns+": "+kind+" moved to another account, its own", saPrefix+ns+":victim", accounts, workload(kind, ns, "other", "a:1"), was)
			add(true, ns+": "+kind+" labelled, ordinary", ordinary, accounts, labelled(was), was)
			add(true, ns+": "+kind+", as itself", saPrefix+ns+":victim", accounts, was, nil)
			for _, who := range []string{saPrefix + "flux-system:kustomize-controller", saPrefix + "flux-system:helm-controller", administrator} {
				add(true, ns+": "+kind+", "+who, who, accounts, was, nil)
				add(true, ns+": "+kind+" changed, "+who, who, accounts, workload(kind, ns, "victim", "b:1"), was)
			}
			add(true, ns+": "+kind+", system:masters", "system:admin", []string{"system:masters"}, was, nil)
		}
		add(true, ns+": default account as itself", saPrefix+ns+":default", accounts, workload("Pod", ns, "", "a:1"), nil)
		add(true, ns+": Pod of a Job, job-controller", kubeController+"job-controller", accounts, workload("Pod", ns, "victim", "a:1"), nil)
		add(true, ns+": Job of a CronJob, cronjob-controller", kubeController+"cronjob-controller", accounts, workload("Job", ns, "victim", "a:1"), nil)
		add(true, ns+": ReplicaSet, deployment-controller", kubeController+"deployment-controller", accounts, workload("ReplicaSet", ns, "victim", "a:1"), nil)
		add(true, ns+": Pod, replicaset-controller", kubeController+"replicaset-controller", accounts, workload("Pod", ns, "victim", "a:1"), nil)
		add(true, ns+": Pod, statefulset-controller", kubeController+"statefulset-controller", accounts, workload("Pod", ns, "victim", "a:1"), nil)
		add(true, ns+": Pod, daemon-set-controller", kubeController+"daemon-set-controller", accounts, workload("Pod", ns, "victim", "a:1"), nil)
		add(true, ns+": token Secret, controller manager", "system:kube-controller-manager", nil, labelled(secretOf(ns, accountType)), secretOf(ns, accountType))
		add(true, ns+": token request, controller manager", "system:kube-controller-manager", nil, tokenRequest(ns, "victim", ""), nil)
		add(true, ns+": token request, administrator", administrator, accounts, tokenRequest(ns, "victim", ""), nil)
		add(true, ns+": static Pod, a node", "system:node:n1", node, workload("Pod", ns, "", "a:1"), nil)
		add(false, ns+": Pod of an account, a node", "system:node:n1", node, workload("Pod", ns, "victim", "a:1"), nil)
		add(false, ns+": another kube-system account", kubeController+"clusterrole-aggregation-controller", accounts, workload("Pod", ns, "victim", "a:1"), nil)

		// The secret operator signs in to the store as flux-system/eso-reader only.
		add(ns == "flux-system", ns+": token request for the reading account, secret operator", secretOperator, accounts, tokenRequest(ns, "eso-reader", ""), nil)
		for _, other := range []string{"victim", "default", "eso-reader-2", "openbao-config"} {
			add(false, ns+": token request for "+other+", secret operator", secretOperator, accounts, tokenRequest(ns, other, ""), nil)
		}
		for _, other := range []string{ordinary, saPrefix + "external-secrets-system:external-secrets-webhook", saPrefix + "catalyst:external-secrets", saPrefix + ns + ":victim", "external-secrets"} {
			add(false, ns+": token request for the reading account, "+other, other, accounts, tokenRequest(ns, "eso-reader", ""), nil)
		}
		add(false, ns+": token Secret of the reading account, secret operator", secretOperator, accounts, tokenSecretFor(ns, "eso-reader"), nil)
		for _, kind := range podMakers {
			add(false, ns+": "+kind+" under the reading account, secret operator", secretOperator, accounts, workload(kind, ns, "eso-reader", "a:1"), nil)
		}
		add(false, ns+": token request for another account, the reading account", saPrefix+ns+":eso-reader", accounts, tokenRequest(ns, "victim", ""), nil)
	}
	debug := accountRequest{name: "ephemeral container, ordinary", user: ordinary, sub: "ephemeralcontainers",
		old: workload("Pod", "openbao", "victim", "a:1"), obj: workload("Pod", "openbao", "victim", "a:1")}
	if err := unstructured.SetNestedSlice(debug.obj.Object, []any{map[string]any{"name": "x", "image": "b:1"}}, "spec", "ephemeralContainers"); err != nil {
		panic(err)
	}
	table = append(table, debug)

	upgrade := kubeController + "system-upgrade"
	for _, account := range []string{"system-upgrade", "node-ssh-trust", "api-admission-gate", "etcd-snapshot-key"} {
		add(true, "node upgrade Job as "+account, upgrade, accounts, workload("Job", "kube-system", account, "a:1"), nil)
	}
	add(false, "node upgrade controller, another account", upgrade, accounts, workload("Job", "kube-system", "victim", "a:1"), nil)
	add(false, "node upgrade controller, a Pod", upgrade, accounts, workload("Pod", "kube-system", "node-ssh-trust", "a:1"), nil)
	add(false, "node upgrade controller, another namespace", upgrade, accounts, workload("Job", "openbao", "node-ssh-trust", "a:1"), nil)

	// The Job that rewrites the key pair of the etcd snapshots asks for a token of its own
	// account, for the store. Nobody else gets one of it, or a Pod under it.
	add(true, "token request of its own, the snapshot key's account", kubeController+"etcd-snapshot-key", accounts, tokenRequest("kube-system", "etcd-snapshot-key", ""), nil)
	add(false, "token request for another account, the snapshot key's account", kubeController+"etcd-snapshot-key", accounts, tokenRequest("kube-system", "victim", ""), nil)
	for _, user := range []string{ordinary, upgrade, kubeController + "node-ssh-trust"} {
		add(false, "token request for the snapshot key's account, "+user, user, accounts, tokenRequest("kube-system", "etcd-snapshot-key", ""), nil)
		add(false, "a Pod of the snapshot key's account, "+user, user, accounts, workload("Pod", "kube-system", "etcd-snapshot-key", "a:1"), nil)
	}

	// The release from the parent makes the installation's own login of each
	// further region, region-peer, with the login it replaces, and makes it
	// anew with itself.
	for _, name := range []string{"handover-peer", "region-peer"} {
		peer := kubeController + name
		add(true, "token Secret of the region's login, "+name, peer, accounts, tokenSecretFor("kube-system", "region-peer"), nil)
		add(false, "token Secret of the replaced login, "+name, peer, accounts, tokenSecretFor("kube-system", "handover-peer"), nil)
		add(false, "token Secret of another account, "+name, peer, accounts, tokenSecretFor("kube-system", "victim"), nil)
		add(false, "token Secret without an account, "+name, peer, accounts, secretOf("kube-system", accountType), nil)
		add(false, "token Secret changed, "+name, peer, accounts, labelled(tokenSecretFor("kube-system", "region-peer")), tokenSecretFor("kube-system", "region-peer"))
		add(false, "token Secret in another namespace, "+name, peer, accounts, tokenSecretFor("openbao", "region-peer"), nil)
		add(false, "a Job of another account, "+name, peer, accounts, workload("Job", "kube-system", "victim", "a:1"), nil)
	}
	add(false, "token Secret of the region's login, ordinary", ordinary, accounts, tokenSecretFor("kube-system", "region-peer"), nil)
	add(false, "token Secret of its own, another account", kubeController+"victim", accounts, tokenSecretFor("kube-system", "victim"), nil)

	for _, name := range []string{"openbao-config", "openbao-config-desired", "openbao-config-reconciler", "openbao-sso-configure",
		"openbao-pki-bootstrap-script", "openbao-restore-drill-script", "openbao-backup-script", "openbao-seal-config"} {
		add(false, name+" created, ordinary", ordinary, accounts, scripts(name, "x"), nil)
		add(false, name+" changed, ordinary", ordinary, accounts, scripts(name, "y"), scripts(name, "x"))
		add(true, name+" labelled, ordinary", ordinary, accounts, labelled(scripts(name, "x")), scripts(name, "x"))
		add(true, name+" changed, Flux", saPrefix+"flux-system:helm-controller", accounts, scripts(name, "y"), scripts(name, "x"))
		add(true, name+" changed, administrator", administrator, accounts, scripts(name, "y"), scripts(name, "x"))
	}
	add(true, "another ConfigMap, ordinary", ordinary, accounts, scripts("notes", "y"), scripts("notes", "x"))

	// A specification near the size limit of what runs there stays inside the cost budget.
	big := func(image string) *unstructured.Unstructured {
		obj := workload("Deployment", "openbao", "victim", image)
		env := make([]any, 0, 400)
		for i := range 400 {
			env = append(env, map[string]any{"name": fmt.Sprintf("NAME_%d", i), "value": strings.Repeat("v", 200)})
		}
		box := map[string]any{"name": "main", "image": image, "env": env}
		if err := unstructured.SetNestedSlice(obj.Object, []any{box, box, box, box, box}, "spec", "template", "spec", "containers"); err != nil {
			panic(err)
		}
		return obj
	}
	add(true, "large Deployment labelled", ordinary, accounts, labelled(big("a:1")), big("a:1"))
	add(false, "large Deployment changed", ordinary, accounts, big("b:1"), big("a:1"))
	return table
}

func TestStoreAccountScopeEvaluates(t *testing.T) {
	pol, bind := renderAccountScope(t, "openbao")
	if bind.Spec.PolicyName != pol.Name || !slices.Equal(bind.Spec.ValidationActions, []admissionregistrationv1.ValidationAction{admissionregistrationv1.Deny}) {
		t.Errorf("binding: policyName %q actions %v, want %q [Deny]", bind.Spec.PolicyName, bind.Spec.ValidationActions, pol.Name)
	}
	if pol.Spec.FailurePolicy == nil || *pol.Spec.FailurePolicy != admissionregistrationv1.Fail {
		t.Errorf("failurePolicy %v, want Fail", pol.Spec.FailurePolicy)
	}
	if bind.Spec.MatchResources != nil {
		t.Errorf("the binding narrows the rule: %v", bind.Spec.MatchResources)
	}
	sel := pol.Spec.MatchConstraints.NamespaceSelector
	if sel == nil || len(sel.MatchExpressions) != 1 || sel.MatchExpressions[0].Key != "kubernetes.io/metadata.name" ||
		sel.MatchExpressions[0].Operator != metav1.LabelSelectorOpIn ||
		!slices.Equal(sel.MatchExpressions[0].Values, []string{"openbao", "flux-system", "velero", "kube-system"}) {
		t.Errorf("namespaceSelector %v", sel)
	}
	matched := map[string]bool{}
	for _, r := range pol.Spec.MatchConstraints.ResourceRules {
		for _, res := range r.Resources {
			create := slices.Contains(r.Operations, admissionregistrationv1.Create)
			update := slices.Contains(r.Operations, admissionregistrationv1.Update)
			matched[r.APIGroups[0]+"/"+res] = create && (update || res == "serviceaccounts/token")
		}
	}
	for kind, gvr := range scopedKinds {
		res := gvr.Resource
		if kind == "TokenRequest" {
			res += "/token"
		}
		if !matched[gvr.Group+"/"+res] {
			t.Errorf("%s/%s is not matched on create and update", gvr.Group, res)
		}
	}
	if !matched["/pods/ephemeralcontainers"] {
		t.Error("pods/ephemeralcontainers is not matched")
	}
	for _, strict := range []bool{true, false} {
		c := compile(pol, strict)
		if len(c.errs) > 0 {
			t.Fatalf("strictCost=%t: %s", strict, strings.Join(c.errs, "\n"))
		}
		for _, w := range wrong(t, c, accountTable()) {
			t.Errorf("strictCost=%t: %s", strict, w)
		}
	}
}

func TestStoreAccountScopeValues(t *testing.T) {
	pol, _ := renderAccountScope(t, "store", "--set", "storeAccountScope.administrator=")
	if got := pol.Spec.MatchConstraints.NamespaceSelector.MatchExpressions[0].Values[0]; got != "store" {
		t.Errorf("the release's namespace is not in the rule: %q", got)
	}
	c := compile(pol, true)
	if len(c.errs) > 0 {
		t.Fatal(strings.Join(c.errs, "\n"))
	}
	none := accountRequest{name: "no administrator", user: administrator, obj: workload("Job", "store", "victim", "a:1")}
	if w := wrong(t, c, []accountRequest{none}); len(w) > 0 {
		t.Error(w)
	}
	for _, bad := range []string{"system:serviceaccounts", "system:serviceaccounts:catalyst", "system:masters", "system:serviceaccount:catalyst:*", "a b"} {
		if out, err := accountScopeTemplate(t, "openbao", "--set-string", "storeAccountScope.administrator="+bad); err == nil || !strings.Contains(string(out), "exact name of one user") {
			t.Errorf("administrator %q renders (%v): %s", bad, err, out)
		}
	}
	if out, err := accountScopeTemplate(t, "openbao", "--set", "storeAccountScope.administrator={a,b}"); err == nil || !strings.Contains(string(out), "one user name, not a list") {
		t.Errorf("a list of administrators renders (%v): %s", err, out)
	}
	moved, _ := renderAccountScope(t, "openbao", "--set", "kubernetesAuth.serviceAccountName=reader,kubernetesAuth.serviceAccountNamespace=secrets")
	c = compile(moved, true)
	if len(c.errs) > 0 {
		t.Fatal(strings.Join(c.errs, "\n"))
	}
	table := []accountRequest{
		{name: "the named secret operator", user: saPrefix + "secrets:reader", obj: tokenRequest("flux-system", "eso-reader", ""), admit: true},
		{name: "the default secret operator, another one is named", user: secretOperator, obj: tokenRequest("flux-system", "eso-reader", "")},
	}
	if w := wrong(t, c, table); len(w) > 0 {
		t.Error(w)
	}
}

// Each validation is needed: without it the table no longer holds.
func TestStoreAccountScopeHarnessCanFail(t *testing.T) {
	pol, _ := renderAccountScope(t, "openbao")
	for i := range pol.Spec.Validations {
		mutant := pol.DeepCopy()
		mutant.Spec.Validations[i].Expression = "true"
		if len(wrong(t, compile(mutant, true), accountTable())) == 0 {
			t.Errorf("the table holds without validation %d", i)
		}
	}
	for i, v := range pol.Spec.Variables {
		if !slices.Contains([]string{"byCluster", "byFlux", "byAdministrator", "byNode", "asItself", "nodeUpgrade", "renewsHandoverPeer", "readsForSecretOperator"}, v.Name) {
			continue
		}
		for _, value := range []string{"true", "false"} {
			mutant := pol.DeepCopy()
			mutant.Spec.Variables[i].Expression = value
			if len(wrong(t, compile(mutant, true), accountTable())) == 0 {
				t.Errorf("the table holds with %s = %s", v.Name, value)
			}
		}
	}
}
