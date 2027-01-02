package remotekeyscope

// The admission rule machine-join-token-scope of bp-machine-operations
// (CLD-607): the account of the controller join-tokens creates and deletes join
// tokens that end, and the two objects it publishes, and no other Secret or
// ConfigMap. Evaluated like the other rules of this package, on a render of
// platform/machine-operations/chart.

import (
	"bytes"
	"context"
	"encoding/base64"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"

	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apiserver/pkg/admission"
	"k8s.io/apiserver/pkg/admission/plugin/policy/validating"
	celconfig "k8s.io/apiserver/pkg/apis/cel"
	"k8s.io/apiserver/pkg/authentication/user"
)

const (
	joinTokenScope = "machine-join-token-scope"
	joinTokenMaker = saPrefix + "machine-ops:machine-controller-join-tokens"
	agentGroup     = "system:bootstrappers:k3s:default-node-token"
	// machineOpsChart is bp-machine-operations, from the folder of this package.
	machineOpsChart = "../../../../platform/machine-operations/chart"
)

func renderJoinTokenScope(t *testing.T) *admissionregistrationv1.ValidatingAdmissionPolicy {
	t.Helper()
	// The chart includes the library secrets-lib, and charts/ is gitignored.
	if out, err := exec.Command("sh", helmDep, "build", machineOpsChart).CombinedOutput(); err != nil {
		t.Fatalf("sh %s build %s: %v\n%s", helmDep, machineOpsChart, err, out)
	}
	var stderr bytes.Buffer
	// The values the rule reads are the release's namespace alone; the others
	// are what the chart refuses to render without.
	cmd := exec.Command("helm", "template", "mo", machineOpsChart, "--namespace", "machine-ops",
		"--show-only", "templates/join-token-scope.yaml", "--set", "enabled=true", "--set", "image=registry.example/catalyst-api:test",
		"--set", "runner.image=registry.example/machine-runner@sha256:0", "--set", "evidence.endpoint=http://s3.example", "--set", "evidence.region=region-1")
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("helm template: %v\n%s", err, stderr.String())
	}
	pol, bind := decodeNamed(t, out, joinTokenScope)
	if !slices.Equal(bind.Spec.ValidationActions, []admissionregistrationv1.ValidationAction{admissionregistrationv1.Deny}) || bind.Spec.PolicyName != joinTokenScope || bind.Spec.MatchResources != nil {
		t.Errorf("the binding does not enforce the rule everywhere: %+v", bind.Spec)
	}
	if pol.Spec.FailurePolicy == nil || *pol.Spec.FailurePolicy != admissionregistrationv1.Fail {
		t.Error("a rule that cannot be evaluated lets the request through")
	}
	if c := pol.Spec.MatchConditions; len(c) != 1 || c[0].Expression != "request.userInfo.username == '"+joinTokenMaker+"'" {
		t.Errorf("the rule is not the one of %s alone: %+v", joinTokenMaker, c)
	}
	rules := pol.Spec.MatchConstraints.ResourceRules
	if len(rules) != 1 || !slices.Equal(rules[0].Resources, []string{"secrets", "configmaps"}) ||
		!slices.Equal(rules[0].Operations, []admissionregistrationv1.OperationType{admissionregistrationv1.Create, admissionregistrationv1.Update, admissionregistrationv1.Delete}) {
		t.Errorf("the rule does not judge each write of Secrets and ConfigMaps: %+v", rules)
	}
	return pol
}

// joinRequest is one request of the account.
type joinRequest struct {
	name  string
	op    admission.Operation
	obj   *unstructured.Unstructured
	admit bool
}

// joinToken is the Secret the controller makes, as the API server hands it to
// the rule: with its creation time. change edits it.
func joinToken(change func(data, labels map[string]any, obj *unstructured.Unstructured)) *unstructured.Unstructured {
	created := time.Date(2027, 1, 1, 10, 0, 0, 0, time.UTC)
	data := map[string]any{"token-id": b64("abc123"), "token-secret": b64("0123456789abcdef"), "auth-extra-groups": b64(agentGroup),
		"usage-bootstrap-authentication": b64("true"), "expiration": b64(created.Add(22 * time.Hour).Format(time.RFC3339))}
	labels := map[string]any{"app.kubernetes.io/managed-by": "machine-controller-join-tokens"}
	obj := scopedObject("Secret", "kube-system", "bootstrap-token-abc123", map[string]any{"type": "bootstrap.kubernetes.io/token"})
	if change != nil {
		change(data, labels, obj)
	}
	obj.Object["data"] = data
	meta := obj.Object["metadata"].(map[string]any)
	meta["labels"], meta["creationTimestamp"] = labels, created.Format(time.RFC3339)
	return obj
}

func b64(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) }

func joinTable() []joinRequest {
	type m = map[string]any
	obj := func(kind, ns, name string) *unstructured.Unstructured { return scopedObject(kind, ns, name, nil) }
	end := func(text string) func(m, m, *unstructured.Unstructured) {
		return func(data, _ m, _ *unstructured.Unstructured) { data["expiration"] = b64(text) }
	}
	opaque := func(_, _ m, o *unstructured.Unstructured) { o.Object["type"] = "Opaque" }
	foreign := func(_, labels m, _ *unstructured.Unstructured) { delete(labels, "app.kubernetes.io/managed-by") }
	return []joinRequest{
		{"a join token", admission.Create, joinToken(nil), true},
		{"the question whether a name is taken", admission.Create, joinToken(func(data, _ m, _ *unstructured.Unstructured) { delete(data, "token-secret") }), true},
		{"its own join token taken back", admission.Delete, joinToken(nil), true},
		{"its own join token changed", admission.Update, joinToken(nil), false},
		{"a join token that ends after a day", admission.Create, joinToken(end("2027-01-02T10:00:00Z")), true},
		{"a join token that ends a second later", admission.Create, joinToken(end("2027-01-02T10:00:01Z")), false},
		{"a join token without an end", admission.Create, joinToken(func(data, _ m, _ *unstructured.Unstructured) { delete(data, "expiration") }), false},
		{"a join token with an end nobody can read", admission.Create, joinToken(end("tomorrow")), false},
		{"a join token that ends next year", admission.Create, joinToken(end("2028-01-01T20:00:00Z")), false},
		{"a join token with no second in its end", admission.Create, joinToken(end("2027-01-02T08:00Z")), false},
		{"a join token with more behind its end", admission.Create, joinToken(end("2027-01-02T08:00:00Zx")), false},
		{"a join token with an end that lacks its last character", admission.Create, joinToken(end("2027-01-02T08:00:00")), false},
		{"a join token with an end that is not base64", admission.Create, joinToken(func(data, _ m, _ *unstructured.Unstructured) { data["expiration"] = "2027-01-02T08:00:00Z" }), false},
		{"a token for the group of a server", admission.Create, joinToken(func(data, _ m, _ *unstructured.Unstructured) {
			data["auth-extra-groups"] = b64("system:bootstrappers:kubeadm:x")
		}), false},
		{"a token for two groups", admission.Create, joinToken(func(data, _ m, _ *unstructured.Unstructured) {
			data["auth-extra-groups"] = b64(agentGroup + ",system:bootstrappers:other")
		}), false},
		{"a token without a group", admission.Create, joinToken(func(data, _ m, _ *unstructured.Unstructured) { delete(data, "auth-extra-groups") }), false},
		{"a Secret of another type under that name", admission.Create, joinToken(opaque), false},
		{"somebody else's join token taken back", admission.Delete, joinToken(foreign), false},
		{"a join token without the label", admission.Create, joinToken(foreign), false},
		{"a join token in another namespace", admission.Create, joinToken(func(_, _ m, o *unstructured.Unstructured) { o.SetNamespace("default") }), false},
		{"another Secret of kube-system", admission.Delete, obj("Secret", "kube-system", "k3s-serving"), false},
		{"a token of a service account", admission.Create, scopedObject("Secret", "kube-system", "x", m{"type": "kubernetes.io/service-account-token"}), false},
		{"a ConfigMap of kube-system with that name", admission.Create, obj("ConfigMap", "kube-system", "bootstrap-token-abc123"), false},
		{"the Secret of the pools made", admission.Create, obj("Secret", "catalyst-infra", "k3s-join-pools"), true},
		{"the Secret of the pools renewed", admission.Update, obj("Secret", "catalyst-infra", "k3s-join-pools"), true},
		{"the Secret of the pools removed", admission.Delete, obj("Secret", "catalyst-infra", "k3s-join-pools"), true},
		{"the record made", admission.Create, obj("ConfigMap", "catalyst-infra", "join-tokens"), true},
		{"the lasting join token", admission.Create, obj("Secret", "catalyst-infra", "k3s-join"), false},
		{"a Secret with the record's name", admission.Create, obj("Secret", "catalyst-infra", "join-tokens"), false},
		{"a ConfigMap with the name of the Secret of the pools", admission.Create, obj("ConfigMap", "catalyst-infra", "k3s-join-pools"), false},
		{"another ConfigMap of catalyst-infra", admission.Create, obj("ConfigMap", "catalyst-infra", "infrastructure-facts"), false},
		{"the Secret of the pools in another namespace", admission.Create, obj("Secret", "default", "k3s-join-pools"), false},
	}
}

// judge says whether the rule admits r. A rule that cannot be evaluated refuses
// (failurePolicy Fail), and admits nothing here either.
func (r joinRequest) judge(c compiled) (bool, string) {
	gvr, _ := scopedResource(r.obj.GetKind())
	var obj, old runtime.Object
	var opts runtime.Object = &metav1.CreateOptions{}
	switch r.op {
	case admission.Create:
		obj = r.obj
	case admission.Update:
		obj, old, opts = r.obj, r.obj, &metav1.UpdateOptions{}
	case admission.Delete:
		old, opts = r.obj, &metav1.DeleteOptions{}
	}
	attr := admission.NewAttributesRecord(obj, old, r.obj.GroupVersionKind(), r.obj.GetNamespace(), r.obj.GetName(), gvr, "", r.op, opts, false, &user.DefaultInfo{Name: joinTokenMaker})
	res := c.validator.Validate(context.Background(), gvr, &admission.VersionedAttributes{Attributes: attr, VersionedKind: r.obj.GroupVersionKind(), VersionedObject: obj, VersionedOldObject: old},
		nil, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: r.obj.GetNamespace()}}, celconfig.RuntimeCELCostBudget, nil)
	if len(res.Decisions) != c.n || c.n == 0 {
		return false, "not every validation was evaluated"
	}
	for _, d := range res.Decisions {
		if d.Evaluation == validating.EvalError || d.Action == validating.ActionDeny {
			return false, d.Message
		}
	}
	return true, ""
}

func joinWrong(c compiled) []string {
	var out []string
	for _, r := range joinTable() {
		admitted, why := r.judge(c)
		switch {
		case admitted != r.admit:
			out = append(out, r.name+": "+why)
		case strings.Contains(why, "0123456789abcdef"), strings.Contains(why, b64("0123456789abcdef")):
			out = append(out, r.name+": the refusal holds the token: "+why)
		}
	}
	return out
}

func TestJoinTokenScope(t *testing.T) {
	pol := renderJoinTokenScope(t)
	c := compile(pol, true)
	if len(c.errs) > 0 {
		t.Fatalf("the rule does not compile: %v", c.errs)
	}
	for _, line := range joinWrong(c) {
		t.Error(line)
	}
	// Each validation taken out once, and each part of what a token is: the
	// table turns red, so none of them is there for nothing.
	always := func(p *admissionregistrationv1.ValidatingAdmissionPolicy, i int) {
		p.Spec.Validations[i].Expression = "true"
	}
	for i := range pol.Spec.Validations {
		mutant := pol.DeepCopy()
		always(mutant, i)
		if m := compile(mutant, true); len(m.errs) > 0 || len(joinWrong(m)) == 0 {
			t.Errorf("without validation %d the table does not turn red (%v)", i, m.errs)
		}
	}
	for _, part := range []string{
		"variables.subject.metadata.?labels[?'app.kubernetes.io/managed-by'].orValue('') == 'machine-controller-join-tokens'",
		"variables.subject.?type.orValue('') == 'bootstrap.kubernetes.io/token'",
		"request.namespace == 'kube-system'", "request.namespace == 'catalyst-infra'",
		"variables.subject.metadata.name == 'k3s-join-pools'", "variables.subject.metadata.name == 'join-tokens'",
	} {
		mutant, found := pol.DeepCopy(), false
		for i, v := range mutant.Spec.Variables {
			if strings.Contains(v.Expression, part) {
				mutant.Spec.Variables[i].Expression, found = strings.Replace(v.Expression, part, "true", 1), true
			}
		}
		if m := compile(mutant, true); !found || len(m.errs) > 0 || len(joinWrong(m)) == 0 {
			t.Errorf("without %q the table does not turn red (found %t, %v)", part, found, m.errs)
		}
	}
}
