// Package agentpods evaluates the admission policy agent-pods of
// bp-kyverno-policies (ADR-0051, condition 3) with the evaluator of the API
// server itself: k8s.io/apiserver compiles and runs the rendered policy, its
// match condition included. No cluster is started.
//
// The policy fails closed, so the first thing to know is whom it judges:
// TestOtherPodsAreNeverJudged. TestRequests sends the allowed Pod and one Pod
// for each forbidden property, and TestEveryRuleHasARow drops each rule in
// turn: a rule that no row needs is a rule that nothing proves.
package agentpods

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"

	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/intstr"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/apiserver/pkg/admission"
	plugincel "k8s.io/apiserver/pkg/admission/plugin/cel"
	"k8s.io/apiserver/pkg/admission/plugin/policy/generic"
	"k8s.io/apiserver/pkg/admission/plugin/policy/matching"
	"k8s.io/apiserver/pkg/admission/plugin/policy/validating"
	"k8s.io/apiserver/pkg/admission/plugin/webhook/matchconditions"
	celconfig "k8s.io/apiserver/pkg/apis/cel"
	"k8s.io/apiserver/pkg/authentication/user"
	"k8s.io/apiserver/pkg/cel/environment"
)

const (
	chartDir = "../../../../platform/kyverno-policies/chart"
	helmDep  = "../../../../scripts/helm-dep.sh"
	// The chart whose spawner is the account the policy knows.
	agenityChart = "../../../../products/agenity/chart"
	tmpl         = "templates/agent-pod-admission.yaml"
	component    = "app.kubernetes.io/component"
	orgNS        = "acme"
	spawner      = "system:serviceaccount:acme:bp-agenity-pods"
	admin        = "someone@example.org"
	kubelet      = "system:node:node-1"
	collector    = "system:serviceaccount:kube-system:generic-garbage-collector"
	image        = "ghcr.io/agenity-org/agenity-agent:0.18.0"
	digest       = "@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

	creator  = "only the account that starts agent Pods creates a Pod with the label app.kubernetes.io/component: agent-pod"
	lock     = "the label app.kubernetes.io/component: agent-pod is never added, changed or removed on an existing Pod"
	noChange = "the account that starts agent Pods changes no existing Pod"
	deletes  = "the account that starts agent Pods deletes agent Pods only"
	place    = "agent Pods are started and deleted only in the Organization's namespace that holds the starting account"
	labels   = "an agent Pod carries the label app.kubernetes.io/component: agent-pod and only the labels of an agent Pod"
	// #nosec G101 -- the text of a rule, not a credential.
	token = "an agent Pod gets no service-account token: automountServiceAccountToken is false and no service account is named"
	// #nosec G101 -- the text of a rule, not a credential.
	secrets   = "an agent Pod refers to no Secret: no imagePullSecrets, no envFrom and no env valueFrom"
	volumes   = "every volume of an agent Pod is an emptyDir with a sizeLimit, on disk or in memory"
	host      = "an agent Pod shares no namespace of the host: no hostNetwork, hostPID or hostIPC"
	ports     = "an agent Pod opens no port: no ports, no hostPort, and no probe or lifecycle hook"
	images    = "an agent Pod runs only images from the allowed sources, by a fixed tag or a digest"
	privilege = "an agent Pod has no privilege: not privileged, no privilege escalation, not root, all capabilities dropped and none added"
	started   = "the containers, debug containers and tolerations of a started agent Pod never change"
	limits    = "every container of an agent Pod has a limit for cpu, memory and ephemeral-storage, and for nothing else"
	node      = "an agent Pod sets no nodeName, tolerates no taint of a reserved node and has the priority class catalyst-org-agent"
)

var (
	gvkPod        = schema.GroupVersionKind{Version: "v1", Kind: "Pod"}
	gvrPod        = schema.GroupVersionResource{Version: "v1", Resource: "pods"}
	objInterfaces = admission.NewObjectInterfacesFromScheme(runtime.NewScheme())

	depsOnce sync.Once
	depsOut  []byte
	depsErr  error
)

func helmTemplate(t *testing.T, extra ...string) ([]byte, string, error) {
	t.Helper()
	depsOnce.Do(func() {
		if built, _ := filepath.Glob(filepath.Join(chartDir, "charts", "*")); len(built) == 0 {
			depsOut, depsErr = exec.Command("sh", helmDep, "build", chartDir).CombinedOutput()
		}
	})
	if depsErr != nil {
		t.Fatalf("sh %s build %s: %v\n%s", helmDep, chartDir, depsErr, depsOut)
	}
	args := append([]string{"template", "kyverno-policies", chartDir, "--namespace", "kyverno", "--show-only", tmpl}, extra...)
	// #nosec G204 -- the arguments are constants of this test.
	cmd := exec.Command("helm", args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	return out, stderr.String(), err
}

func render(t *testing.T, extra ...string) (*admissionregistrationv1.ValidatingAdmissionPolicy, *admissionregistrationv1.ValidatingAdmissionPolicyBinding) {
	t.Helper()
	out, stderr, err := helmTemplate(t, extra...)
	if err != nil {
		t.Fatalf("helm template: %v\n%s", err, stderr)
	}
	pol := &admissionregistrationv1.ValidatingAdmissionPolicy{}
	bind := &admissionregistrationv1.ValidatingAdmissionPolicyBinding{}
	dec := utilyaml.NewYAMLOrJSONDecoder(bytes.NewReader(out), 4096)
	for {
		var doc map[string]any
		if err := dec.Decode(&doc); errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			t.Fatalf("the render is not YAML: %v", err)
		}
		var into any
		switch doc["kind"] {
		case "ValidatingAdmissionPolicy":
			into = pol
		case "ValidatingAdmissionPolicyBinding":
			into = bind
		default:
			continue
		}
		if err := runtime.DefaultUnstructuredConverter.FromUnstructuredWithValidation(doc, into, true); err != nil {
			t.Fatalf("%v does not decode as admissionregistration.k8s.io/v1: %v", doc["kind"], err)
		}
	}
	if pol.Name != "agent-pods" || bind.Name != "agent-pods" {
		t.Fatalf("the render holds no policy or no binding named agent-pods")
	}
	// The API server's defaults: every namespace and object, equivalent resources.
	mc := pol.Spec.MatchConstraints
	mc.NamespaceSelector, mc.ObjectSelector = &metav1.LabelSelector{}, &metav1.LabelSelector{}
	equivalent := admissionregistrationv1.Equivalent
	mc.MatchPolicy = &equivalent
	return pol, bind
}

// compile compiles the policy as compilePolicy of the validating admission plugin does it.
func compile(t *testing.T, pol *admissionregistrationv1.ValidatingAdmissionPolicy) validating.Validator {
	t.Helper()
	withAuthz := plugincel.OptionalVariableDeclarations{HasAuthorizer: true, StrictCost: true}
	env, err := plugincel.NewCompositionEnv(plugincel.VariablesTypeName, environment.MustBaseEnvSet(environment.DefaultCompatibilityVersion(), true))
	if err != nil {
		t.Fatal(err)
	}
	c := plugincel.NewCompositedCompilerFromTemplate(env)
	check := func(what string, res plugincel.CompilationResult) {
		if res.Error != nil {
			t.Errorf("%s does not compile: %v", what, res.Error)
		}
	}
	// The match conditions are compiled before the variables: they cannot use one.
	var conditions []plugincel.ExpressionAccessor
	for _, m := range pol.Spec.MatchConditions {
		cond := (*matchconditions.MatchCondition)(&m)
		check("match condition "+m.Name, c.CompileCELExpression(cond, withAuthz, environment.StoredExpressions))
		conditions = append(conditions, cond)
	}
	matcher := matchconditions.NewMatcher(c.Compile(conditions, withAuthz, environment.StoredExpressions), pol.Spec.FailurePolicy, "policy", "validate", pol.Name)
	for _, v := range pol.Spec.Variables {
		check("variable "+v.Name, c.CompileAndStoreVariable(&validating.Variable{Name: v.Name, Expression: v.Expression}, withAuthz, environment.StoredExpressions))
	}
	var validations []plugincel.ExpressionAccessor
	for _, v := range pol.Spec.Validations {
		cond := &validating.ValidationCondition{Expression: v.Expression, Message: v.Message, Reason: v.Reason}
		check("rule "+v.Message, c.CompileCELExpression(cond, withAuthz, environment.StoredExpressions))
		validations = append(validations, cond)
	}
	if t.Failed() {
		t.FailNow()
	}
	return validating.NewValidator(c.Compile(validations, withAuthz, environment.StoredExpressions), matcher,
		c.Compile(nil, withAuthz, environment.StoredExpressions),
		c.Compile(make([]plugincel.ExpressionAccessor, len(validations)), plugincel.OptionalVariableDeclarations{StrictCost: true}, environment.StoredExpressions),
		pol.Spec.FailurePolicy)
}

// request is one request on a Pod. A deletion holds the Pod in old alone.
type request struct {
	op       admission.Operation
	sub      string
	user     string
	obj, old *corev1.Pod
}

func toUnstructured(t *testing.T, p *corev1.Pod) *unstructured.Unstructured {
	t.Helper()
	m, err := runtime.DefaultUnstructuredConverter.ToUnstructured(p)
	if err != nil {
		t.Fatal(err)
	}
	return &unstructured.Unstructured{Object: m}
}

// decide evaluates the request. judged is false where the match condition
// keeps the policy away from it; refused holds the sentences of the refusals.
func decide(t *testing.T, v validating.Validator, r request, tier string) (judged bool, refused []string) {
	t.Helper()
	ns := orgNS
	var obj, old runtime.Object
	if r.old != nil {
		ns, old = r.old.Namespace, toUnstructured(t, r.old)
	}
	if r.obj != nil {
		ns, obj = r.obj.Namespace, toUnstructured(t, r.obj)
	}
	var opts runtime.Object = &metav1.CreateOptions{}
	switch r.op {
	case admission.Update:
		opts = &metav1.UpdateOptions{}
	case admission.Delete:
		opts = &metav1.DeleteOptions{}
	}
	attr := admission.NewAttributesRecord(obj, old, gvkPod, ns, "pod", gvrPod, r.sub, r.op, opts, false, &user.DefaultInfo{Name: r.user})
	va := &admission.VersionedAttributes{Attributes: attr, VersionedKind: gvkPod, VersionedObject: obj, VersionedOldObject: old}
	nsObj := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}
	if tier != "" {
		nsObj.Labels = map[string]string{"openova.io/tier": tier}
	}
	res := v.Validate(context.Background(), gvrPod, va, nil, nsObj, celconfig.RuntimeCELCostBudget, nil)
	for _, d := range res.Decisions {
		if d.Evaluation == validating.EvalError {
			t.Errorf("a rule fails to evaluate, so the request is refused for no rule's reason: %s", d.Message)
		}
		if d.Action == validating.ActionDeny {
			refused = append(refused, d.Message)
		}
	}
	sort.Strings(refused)
	return len(res.Decisions) > 0, refused
}

func emptyDir(name, size string, medium corev1.StorageMedium) corev1.Volume {
	q := resource.MustParse(size)
	return corev1.Volume{Name: name, VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{Medium: medium, SizeLimit: &q}}}
}

// agentPod is the Pod the starter asks for, with what the cluster itself adds
// before the policy reads it.
func agentPod() *corev1.Pod {
	yes, no, id, secs := true, false, int64(1000), int64(300)
	return &corev1.Pod{
		TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Pod"},
		ObjectMeta: metav1.ObjectMeta{
			Name: "agenity-order-1", Namespace: orgNS,
			Annotations: map[string]string{"agenity.org/name": "reviewer"},
			Labels: map[string]string{
				component: "agent-pod", "app.kubernetes.io/name": "agenity-agent", "app.kubernetes.io/managed-by": "agenity",
				"agenity.org/pods-of": "agenity", "agenity.org/order": "1", "agenity.org/runs": "agent",
				"catalyst.openova.io/application": "agenity-agent", "policy.cilium.io/enforced": "true",
			},
			OwnerReferences: []metav1.OwnerReference{{APIVersion: "v1", Kind: "ServiceAccount", Name: "bp-agenity-pods", UID: "u"}},
		},
		Spec: corev1.PodSpec{
			RestartPolicy: corev1.RestartPolicyNever, ServiceAccountName: "default",
			AutomountServiceAccountToken: &no, EnableServiceLinks: &no, PriorityClassName: "catalyst-org-agent",
			SecurityContext: &corev1.PodSecurityContext{RunAsNonRoot: &yes, RunAsUser: &id, RunAsGroup: &id, FSGroup: &id,
				SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault}},
			Containers: []corev1.Container{{
				Name: "main", Image: image, Args: []string{"agenity", "elsewhere"}, WorkingDir: "/workspace",
				Env: []corev1.EnvVar{{Name: "AGENITY_LINE", Value: "line"}},
				Resources: corev1.ResourceRequirements{
					Requests: corev1.ResourceList{"cpu": resource.MustParse("500m"), "memory": resource.MustParse("4Gi")},
					Limits:   corev1.ResourceList{"cpu": resource.MustParse("2"), "memory": resource.MustParse("4Gi"), "ephemeral-storage": resource.MustParse("10Gi")},
				},
				SecurityContext: &corev1.SecurityContext{AllowPrivilegeEscalation: &no, Privileged: &no, ReadOnlyRootFilesystem: &yes,
					Capabilities: &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}}},
				VolumeMounts: []corev1.VolumeMount{{Name: "workspace", MountPath: "/workspace"}, {Name: "claude", MountPath: "/home/agent/.claude"}},
			}},
			Volumes: []corev1.Volume{emptyDir("workspace", "10Gi", ""), emptyDir("claude", "512Mi", corev1.StorageMediumMemory)},
			Tolerations: []corev1.Toleration{
				{Key: "node.kubernetes.io/not-ready", Operator: corev1.TolerationOpExists, Effect: corev1.TaintEffectNoExecute, TolerationSeconds: &secs},
				{Key: "node.kubernetes.io/unreachable", Operator: corev1.TolerationOpExists, Effect: corev1.TaintEffectNoExecute, TolerationSeconds: &secs},
			},
		},
	}
}

// databasePod is a Pod of the same namespace that is no agent.
func databasePod() *corev1.Pod {
	return &corev1.Pod{
		TypeMeta:   metav1.TypeMeta{APIVersion: "v1", Kind: "Pod"},
		ObjectMeta: metav1.ObjectMeta{Name: "orders-db-1", Namespace: orgNS, Labels: map[string]string{component: "database"}},
		Spec:       corev1.PodSpec{HostNetwork: true, Containers: []corev1.Container{{Name: "postgres", Image: "example.org/postgres"}}},
	}
}

type edit func(p *corev1.Pod)

func with(p *corev1.Pod, edits ...edit) *corev1.Pod {
	p = p.DeepCopy()
	for _, e := range edits {
		e(p)
	}
	return p
}

// mainC edits the agent's container.
func mainC(f func(c *corev1.Container)) edit {
	return func(p *corev1.Pod) { f(&p.Spec.Containers[0]) }
}

// initC adds a second, first-running container with the edit: every rule on a
// container holds for it as well.
func initC(f func(c *corev1.Container)) edit {
	return func(p *corev1.Pod) {
		c := *p.Spec.Containers[0].DeepCopy()
		c.Name = "first"
		f(&c)
		p.Spec.InitContainers = []corev1.Container{c}
	}
}

func setLabel(k, v string) edit { return func(p *corev1.Pod) { p.Labels[k] = v } }

type row struct {
	name string
	req  request
	tier string // the namespace's label; "org" where empty, none where "-"
	want string // the sentence of the one rule that refuses it; admitted where empty
}

func (r row) run(t *testing.T, v validating.Validator) []string {
	tier := r.tier
	switch tier {
	case "":
		tier = "org"
	case "-":
		tier = ""
	}
	_, refused := decide(t, v, r.req, tier)
	return refused
}

func rows() []row {
	create := func(e ...edit) request {
		return request{op: admission.Create, user: spawner, obj: with(agentPod(), e...)}
	}
	update := func(usr, sub string, old *corev1.Pod, e ...edit) request {
		return request{op: admission.Update, sub: sub, user: usr, old: old, obj: with(old, e...)}
	}
	remove := func(usr string, old *corev1.Pod) request {
		return request{op: admission.Delete, user: usr, old: old}
	}
	yes, no, zero := true, false, resource.MustParse("0")
	probe := &corev1.Probe{ProbeHandler: corev1.ProbeHandler{HTTPGet: &corev1.HTTPGetAction{Host: "127.0.0.1", Port: intstr.FromInt32(10250)}}}
	limit := func(k corev1.ResourceName, q string) edit {
		return mainC(func(c *corev1.Container) { c.Resources.Limits[k] = resource.MustParse(q) })
	}
	noLimit := func(k corev1.ResourceName) edit {
		return mainC(func(c *corev1.Container) { delete(c.Resources.Limits, k) })
	}
	img := func(i string) edit { return mainC(func(c *corev1.Container) { c.Image = i }) }
	seccomp := &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeUnconfined}
	apparmor := &corev1.AppArmorProfile{Type: corev1.AppArmorProfileTypeUnconfined}
	selinux := &corev1.SELinuxOptions{Type: "spc_t"}
	unmasked := corev1.UnmaskedProcMount
	fromSecret := corev1.EnvVar{Name: "X", ValueFrom: &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{Key: "k"}}}
	otherNS := func(p *corev1.Pod) { p.Namespace = "beta" }

	out := []row{
		// Admitted.
		{name: "the allowed form", req: create()},
		{name: "the allowed form in a corporate Organization", req: create(), tier: "corporate"},
		{name: "a digest beside the tag", req: create(img(image + digest))},
		{name: "a digest alone", req: create(img("ghcr.io/agenity-org/agenity-agent" + digest))},
		{name: "a first container of the same form", req: create(initC(func(*corev1.Container) {}))},
		{name: "no volume", req: create(func(p *corev1.Pod) { p.Spec.Volumes = nil })},
		{name: "the starter deletes an agent Pod", req: remove(spawner, agentPod())},
		{name: "the node reports the status", req: update(kubelet, "status", agentPod(), func(p *corev1.Pod) { p.Status.Phase = corev1.PodRunning })},
		{name: "the status of a Pod whose image is no longer allowed", req: update(kubelet, "status", with(agentPod(), img("example.org/old:1")), func(p *corev1.Pod) { p.Status.Phase = corev1.PodFailed })},
		{name: "somebody writes an annotation", req: update(admin, "", agentPod(), func(p *corev1.Pod) { p.Annotations["note"] = "x" })},

		// Who.
		{name: "somebody else creates an agent Pod", req: request{op: admission.Create, user: admin, obj: agentPod()}, want: creator},
		{name: "an account whose name only holds the starter's", req: request{op: admission.Create, user: spawner + "-2", obj: agentPod()}, want: creator},
		{name: "an account whose name ends like the starter's", req: request{op: admission.Create, user: "system:serviceaccount:acme:x-bp-agenity-pods", obj: agentPod()}, want: creator},
		{name: "a user who is no service account", req: request{op: admission.Create, user: "bp-agenity-pods", obj: agentPod()}, want: creator},
		{name: "a controller creates an agent Pod", req: request{op: admission.Create, user: "system:serviceaccount:kube-system:replicaset-controller", obj: agentPod()}, want: creator},
		{name: "the label is added", req: update(admin, "", databasePod(), setLabel(component, "agent-pod")), want: lock},
		{name: "the label is changed", req: update(admin, "", agentPod(), setLabel(component, "database")), want: lock},
		{name: "the label is removed", req: update(admin, "", agentPod(), func(p *corev1.Pod) { delete(p.Labels, component) }), want: lock},
		{name: "every label is removed", req: update(admin, "", agentPod(), func(p *corev1.Pod) { p.Labels = nil }), want: lock},
		{name: "the label is removed through the status", req: update(kubelet, "status", agentPod(), func(p *corev1.Pod) { delete(p.Labels, component) }), want: lock},
		{name: "the starter changes an agent Pod", req: update(spawner, "", agentPod(), func(p *corev1.Pod) { p.Annotations["note"] = "x" }), want: noChange},
		{name: "the starter changes a database Pod", req: update(spawner, "", databasePod(), func(p *corev1.Pod) { p.Finalizers = []string{"x/y"} }), want: noChange},
		{name: "the starter deletes a database Pod", req: remove(spawner, databasePod()), want: deletes},
		{name: "the starter deletes a Pod without labels", req: remove(spawner, with(databasePod(), func(p *corev1.Pod) { p.Labels = nil })), want: deletes},
		{name: "the starter deletes a collection", req: request{op: admission.Delete, user: spawner}, want: deletes},

		// Where.
		{name: "in another Organization's namespace", req: create(otherNS), want: place},
		{name: "in a namespace of the platform", req: create(), tier: "-", want: place},
		{name: "a deletion in another Organization's namespace", req: remove(spawner, with(agentPod(), otherNS)), want: place},

		// The label and its neighbours.
		{name: "no component label", req: create(func(p *corev1.Pod) { delete(p.Labels, component) }), want: labels},
		{name: "no label at all", req: create(func(p *corev1.Pod) { p.Labels = nil }), want: labels},
		{name: "a foreign label", req: create(setLabel("cnpg.io/cluster", "orders-db")), want: labels},
		{name: "the name of another application", req: create(setLabel("app.kubernetes.io/name", "agenity")), want: labels},
		{name: "another application's ownership label", req: create(setLabel("catalyst.openova.io/application", "wordpress")), want: labels},
		{name: "another run kind", req: create(setLabel("agenity.org/runs", "program")), want: labels},

		// Token.
		{name: "a service account", req: create(func(p *corev1.Pod) { p.Spec.ServiceAccountName = "bp-agenity-pods" }), want: token},
		{name: "a mounted token", req: create(func(p *corev1.Pod) { p.Spec.AutomountServiceAccountToken = &yes }), want: token},
		{name: "a token by default", req: create(func(p *corev1.Pod) { p.Spec.AutomountServiceAccountToken = nil }), want: token},

		// Secret.
		{name: "imagePullSecrets", req: create(func(p *corev1.Pod) { p.Spec.ImagePullSecrets = []corev1.LocalObjectReference{{Name: "s"}} }), want: secrets},

		// Volumes: every other kind is a row below.
		{name: "an emptyDir without a limit", req: create(func(p *corev1.Pod) { p.Spec.Volumes[0].EmptyDir.SizeLimit = nil }), want: volumes},
		{name: "an emptyDir with the limit 0", req: create(func(p *corev1.Pod) { p.Spec.Volumes[0].EmptyDir.SizeLimit = &zero }), want: volumes},
		{name: "an emptyDir of huge pages", req: create(func(p *corev1.Pod) { p.Spec.Volumes[0].EmptyDir.Medium = corev1.StorageMediumHugePages }), want: volumes},

		// Host.
		{name: "hostNetwork", req: create(func(p *corev1.Pod) { p.Spec.HostNetwork = true }), want: host},
		{name: "hostPID", req: create(func(p *corev1.Pod) { p.Spec.HostPID = true }), want: host},
		{name: "hostIPC", req: create(func(p *corev1.Pod) { p.Spec.HostIPC = true }), want: host},

		// Images.
		{name: "no tag", req: create(img("ghcr.io/agenity-org/agenity-agent")), want: images},
		{name: "the tag latest", req: create(img("ghcr.io/agenity-org/agenity-agent:latest")), want: images},
		{name: "another repository", req: create(img("ghcr.io/agenity-org/agenity:0.18.0")), want: images},
		{name: "a repository that begins like the allowed one", req: create(img("ghcr.io/agenity-org/agenity-agent-x:1")), want: images},
		{name: "a repository below the allowed one", req: create(img("ghcr.io/agenity-org/agenity-agent/x:1")), want: images},
		{name: "the allowed path at another registry", req: create(img("example.org/ghcr.io/agenity-org/agenity-agent:1")), want: images},

		// Privilege of the Pod.
		{name: "seccomp Unconfined on the Pod", req: create(func(p *corev1.Pod) { p.Spec.SecurityContext.SeccompProfile = seccomp }), want: privilege},
		{name: "AppArmor Unconfined on the Pod", req: create(func(p *corev1.Pod) { p.Spec.SecurityContext.AppArmorProfile = apparmor }), want: privilege},
		{name: "a SELinux type on the Pod", req: create(func(p *corev1.Pod) { p.Spec.SecurityContext.SELinuxOptions = selinux }), want: privilege},
		{name: "windowsOptions on the Pod", req: create(func(p *corev1.Pod) {
			p.Spec.SecurityContext.WindowsOptions = &corev1.WindowsSecurityContextOptions{HostProcess: &yes}
		}), want: privilege},
		{name: "root may run", req: create(func(p *corev1.Pod) { p.Spec.SecurityContext.RunAsNonRoot = nil }), want: privilege},
		{name: "no security context of the Pod", req: create(func(p *corev1.Pod) { p.Spec.SecurityContext = nil }), want: privilege},

		// A started Pod.
		{name: "another image in a started Pod", req: update(admin, "", agentPod(), img(image+"-x")), want: started},
		{name: "a first container's image in a started Pod", req: update(admin, "", with(agentPod(), initC(func(*corev1.Container) {})), func(p *corev1.Pod) { p.Spec.InitContainers[0].Image = "example.org/x:1" }), want: started},
		{name: "a debug container", req: update(admin, "ephemeralcontainers", agentPod(), func(p *corev1.Pod) {
			p.Spec.EphemeralContainers = []corev1.EphemeralContainer{{EphemeralContainerCommon: corev1.EphemeralContainerCommon{Name: "d", Image: image}}}
		}), want: started},
		{name: "a resize", req: update(admin, "resize", agentPod(), limit("cpu", "64")), want: started},
		{name: "a toleration in a started Pod", req: update(admin, "", agentPod(), func(p *corev1.Pod) {
			p.Spec.Tolerations = append(p.Spec.Tolerations, corev1.Toleration{Operator: corev1.TolerationOpExists})
		}), want: started},

		// Limits.
		{name: "no cpu limit", req: create(noLimit("cpu")), want: limits},
		{name: "no memory limit", req: create(noLimit("memory")), want: limits},
		{name: "no disk limit", req: create(noLimit("ephemeral-storage")), want: limits},
		{name: "a cpu limit of 0", req: create(limit("cpu", "0")), want: limits},
		{name: "a device", req: create(limit("example.org/gpu", "1")), want: limits},
		{name: "a resource claim", req: create(func(p *corev1.Pod) { p.Spec.ResourceClaims = []corev1.PodResourceClaim{{Name: "gpu"}} }), want: limits},

		// Node.
		{name: "a named node", req: create(func(p *corev1.Pod) { p.Spec.NodeName = "control-plane-1" }), want: node},
		// Without the class no quota counts it as an agent: it would take the whole plan.
		{name: "no priority class", req: create(func(p *corev1.Pod) { p.Spec.PriorityClassName = "" }), want: node},
		{name: "a priority of the system", req: create(func(p *corev1.Pod) { p.Spec.PriorityClassName = "system-node-critical" }), want: node},
		// The first leaves the customer's plan-quota for the platform's, the second may evict ordinary Pods.
		{name: "the platform's priority class in an Organization", req: create(func(p *corev1.Pod) { p.Spec.PriorityClassName = "catalyst-org-platform" }), want: node},
		{name: "the priority class of the control plane", req: create(func(p *corev1.Pod) { p.Spec.PriorityClassName = "catalyst-control-plane" }), want: node},
		{name: "any other priority class", req: create(func(p *corev1.Pod) { p.Spec.PriorityClassName = "x" }), want: node},
		{name: "a toleration of the control plane", req: create(func(p *corev1.Pod) {
			p.Spec.Tolerations = append(p.Spec.Tolerations, corev1.Toleration{Key: "node-role.kubernetes.io/control-plane", Effect: corev1.TaintEffectNoSchedule})
		}), want: node},
		{name: "a toleration of everything", req: create(func(p *corev1.Pod) {
			p.Spec.Tolerations = []corev1.Toleration{{Operator: corev1.TolerationOpExists, Effect: corev1.TaintEffectNoExecute}}
		}), want: node},
	}

	// Each property of a container, on the agent's container and on a first one.
	for _, c := range []struct {
		name string
		f    func(c *corev1.Container)
		want string
	}{
		{"envFrom a Secret", func(c *corev1.Container) {
			c.EnvFrom = []corev1.EnvFromSource{{SecretRef: &corev1.SecretEnvSource{}}}
		}, secrets},
		{"env from a Secret", func(c *corev1.Container) { c.Env = append(c.Env, fromSecret) }, secrets},
		{"a port", func(c *corev1.Container) { c.Ports = []corev1.ContainerPort{{ContainerPort: 8080}} }, ports},
		{"a hostPort", func(c *corev1.Container) { c.Ports = []corev1.ContainerPort{{ContainerPort: 8080, HostPort: 8080}} }, ports},
		{"a liveness probe", func(c *corev1.Container) { c.LivenessProbe = probe }, ports},
		{"a readiness probe", func(c *corev1.Container) { c.ReadinessProbe = probe }, ports},
		{"a startup probe", func(c *corev1.Container) { c.StartupProbe = probe }, ports},
		{"a lifecycle hook", func(c *corev1.Container) {
			c.Lifecycle = &corev1.Lifecycle{PostStart: &corev1.LifecycleHandler{HTTPGet: probe.HTTPGet}}
		}, ports},
		{"an image of somewhere else", func(c *corev1.Container) { c.Image = "example.org/x:1" }, images},
		{"privileged", func(c *corev1.Container) { c.SecurityContext.Privileged = &yes }, privilege},
		{"privilege escalation", func(c *corev1.Container) { c.SecurityContext.AllowPrivilegeEscalation = &yes }, privilege},
		{"privilege escalation by default", func(c *corev1.Container) { c.SecurityContext.AllowPrivilegeEscalation = nil }, privilege},
		{"root", func(c *corev1.Container) { c.SecurityContext.RunAsNonRoot = &no }, privilege},
		{"an added capability", func(c *corev1.Container) { c.SecurityContext.Capabilities.Add = []corev1.Capability{"NET_RAW"} }, privilege},
		{"capabilities not dropped", func(c *corev1.Container) { c.SecurityContext.Capabilities.Drop = nil }, privilege},
		{"an unmasked /proc", func(c *corev1.Container) { c.SecurityContext.ProcMount = &unmasked }, privilege},
		{"seccomp Unconfined", func(c *corev1.Container) { c.SecurityContext.SeccompProfile = seccomp }, privilege},
		{"AppArmor Unconfined", func(c *corev1.Container) { c.SecurityContext.AppArmorProfile = apparmor }, privilege},
		{"a SELinux type", func(c *corev1.Container) { c.SecurityContext.SELinuxOptions = selinux }, privilege},
		{"windowsOptions", func(c *corev1.Container) {
			c.SecurityContext.WindowsOptions = &corev1.WindowsSecurityContextOptions{HostProcess: &yes}
		}, privilege},
		{"no security context", func(c *corev1.Container) { c.SecurityContext = nil }, privilege},
		{"no resources", func(c *corev1.Container) { c.Resources = corev1.ResourceRequirements{} }, limits},
	} {
		out = append(out, row{name: c.name, req: create(mainC(c.f)), want: c.want},
			row{name: c.name + " in a first container", req: create(initC(c.f)), want: c.want})
	}

	// Every kind of volume the API knows, by reflection, but emptyDir.
	kinds := reflect.TypeOf(corev1.VolumeSource{})
	for i := range kinds.NumField() {
		if kinds.Field(i).Name == "EmptyDir" {
			continue
		}
		src := reflect.New(kinds).Elem()
		src.Field(i).Set(reflect.New(kinds.Field(i).Type.Elem()))
		vs := src.Interface().(corev1.VolumeSource)
		out = append(out, row{name: "a volume of the kind " + kinds.Field(i).Name, want: volumes,
			req: create(func(p *corev1.Pod) {
				p.Spec.Volumes = append(p.Spec.Volumes, corev1.Volume{Name: "v", VolumeSource: vs})
			})})
	}
	return out
}

// The account that starts agent Pods is the one the chart of the agent workspace
// gives its spawner, whatever its release is called: the policy judges it as the
// starter, so its agent Pod is admitted, and any other Pod it creates or deletes
// is refused.
func TestTheSpawnersAccountIsTheStarter(t *testing.T) {
	pol, _ := render(t)
	v := compile(t, pol)
	for _, release := range []string{"agenity", "bp-agenity", "team-one", "bp-agenity-two", "my-bp-agenity-x"} {
		t.Run(release, func(t *testing.T) {
			// #nosec G204 -- the arguments are constants of this test.
			out, err := exec.Command("helm", "template", release, agenityChart, "--namespace", orgNS,
				"--api-versions", "cilium.io/v2", "-f", filepath.Join(agenityChart, "ci", "agent-pods-values.yaml"),
				"--show-only", "templates/agent-pods.yaml").Output()
			if err != nil {
				t.Fatalf("helm template: %v", err)
			}
			account := ""
			dec := utilyaml.NewYAMLOrJSONDecoder(bytes.NewReader(out), 4096)
			for {
				var doc unstructured.Unstructured
				if err := dec.Decode(&doc.Object); errors.Is(err, io.EOF) {
					break
				} else if err != nil {
					t.Fatal(err)
				}
				if doc.GetKind() == "ServiceAccount" {
					account = doc.GetName()
				}
			}
			if account == "" {
				t.Fatal("the chart renders no service account for its spawner")
			}
			usr := "system:serviceaccount:" + orgNS + ":" + account
			if _, refused := decide(t, v, request{op: admission.Create, user: usr, obj: agentPod()}, "org"); len(refused) != 0 {
				t.Errorf("the agent Pod of %s is refused: %v", usr, refused)
			}
			if _, refused := decide(t, v, request{op: admission.Delete, user: usr, old: databasePod()}, "org"); !reflect.DeepEqual(refused, []string{deletes}) {
				t.Errorf("the deletion of a database Pod by %s: refused by %v, want %q", usr, refused, deletes)
			}
			yes := true
			bare := with(databasePod(), func(p *corev1.Pod) {
				p.Labels = nil
				p.Spec.Containers[0].SecurityContext = &corev1.SecurityContext{Privileged: &yes}
				p.Spec.Volumes = []corev1.Volume{{Name: "v", VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{SecretName: "any"}}}}
			})
			_, refused := decide(t, v, request{op: admission.Create, user: usr, obj: bare}, "org")
			for _, rule := range []string{labels, privilege, volumes} {
				if !slices.Contains(refused, rule) {
					t.Errorf("a privileged Pod without labels that mounts a Secret, by %s: refused by %q, want %q among them", usr, refused, rule)
				}
			}
		})
	}
}

func TestRequests(t *testing.T) {
	pol, bind := render(t)
	if pol.Spec.FailurePolicy == nil || *pol.Spec.FailurePolicy != admissionregistrationv1.Fail {
		t.Error("the policy does not fail closed")
	}
	if pol.Spec.ParamKind != nil || bind.Spec.ParamRef != nil {
		t.Error("the policy reads a parameter object: a missing one would refuse every request it judges")
	}
	if bind.Spec.PolicyName != pol.Name || bind.Spec.MatchResources != nil ||
		!reflect.DeepEqual(bind.Spec.ValidationActions, []admissionregistrationv1.ValidationAction{admissionregistrationv1.Deny}) {
		t.Errorf("the binding does not deny everywhere: %+v", bind.Spec)
	}
	v := compile(t, pol)
	for _, r := range rows() {
		t.Run(r.name, func(t *testing.T) {
			var want []string
			if r.want != "" {
				want = []string{r.want}
			}
			if got := r.run(t, v); !reflect.DeepEqual(got, want) {
				t.Errorf("refused by\n  %s\nwant\n  %s", strings.Join(got, "\n  "), strings.Join(want, "\n  "))
			}
		})
	}
}

// TestOtherPodsAreNeverJudged: the policy fails closed, so a Pod that is no
// agent must not reach a rule at all, whoever asks and whatever its form is.
func TestOtherPodsAreNeverJudged(t *testing.T) {
	pol, _ := render(t)
	v := compile(t, pol)
	pods := map[string]*corev1.Pod{
		"a database Pod":                  databasePod(),
		"a Pod without labels":            with(databasePod(), func(p *corev1.Pod) { p.Labels = nil }),
		"a Pod without a component label": with(databasePod(), func(p *corev1.Pod) { p.Labels = map[string]string{"app": "x"} }),
		"an empty component label":        with(databasePod(), setLabel(component, "")),
		"an agent Pod but for the label":  with(agentPod(), setLabel(component, "agent-pods")),
		"an empty Pod":                    {},
	}
	users := []string{admin, kubelet, collector, "", "bp-agenity-pods", "system:serviceaccount:acme:default", "system:serviceaccount:acme:agenity-pods",
		"system:serviceaccount:acme:xbp-agenity-pods", "system:serviceaccount:acme:x-bp-agenity-pods", "system:serviceaccount:acme:bp-agenity-pods-2", "x:bp-agenity-pods"}
	for name, pod := range pods {
		for _, usr := range users {
			reqs := []request{
				{op: admission.Create, user: usr, obj: pod},
				{op: admission.Delete, user: usr, old: pod},
				{op: admission.Delete, user: usr},
			}
			for _, sub := range []string{"", "status", "ephemeralcontainers", "resize"} {
				reqs = append(reqs, request{op: admission.Update, sub: sub, user: usr, obj: pod, old: pod})
			}
			for _, r := range reqs {
				if judged, refused := decide(t, v, r, ""); judged {
					t.Errorf("%s: %s %s by %q is judged, refused by %q", name, r.op, r.sub, usr, refused)
				}
			}
		}
	}
	// A clean-up of an agent Pod by the cluster is left alone too.
	for _, usr := range []string{admin, kubelet, collector} {
		if judged, _ := decide(t, v, request{op: admission.Delete, user: usr, old: agentPod()}, "org"); judged {
			t.Errorf("the deletion of an agent Pod by %q is judged", usr)
		}
	}
	// The test can fail: an agent Pod is judged.
	if judged, _ := decide(t, v, request{op: admission.Create, user: admin, obj: agentPod()}, "org"); !judged {
		t.Error("an agent Pod is not judged")
	}
}

// TestEveryRuleHasARow: without a rule, a Pod that only this rule refuses gets in.
func TestEveryRuleHasARow(t *testing.T) {
	pol, _ := render(t)
	for i, rule := range pol.Spec.Validations {
		cut := pol.DeepCopy()
		cut.Spec.Validations = append(cut.Spec.Validations[:i:i], cut.Spec.Validations[i+1:]...)
		v := compile(t, cut)
		needed := false
		for _, r := range rows() {
			if r.want == rule.Message && len(r.run(t, v)) == 0 {
				needed = true
				break
			}
		}
		if !needed {
			t.Errorf("no row needs the rule %q", rule.Message)
		}
	}
}

func TestMatches(t *testing.T) {
	pol, _ := render(t)
	m := generic.NewPolicyMatcher(matching.NewMatcher(nil, nil))
	acc := validating.NewValidatingAdmissionPolicyAccessor(pol)
	for _, c := range []struct {
		op       admission.Operation
		resource string
		sub      string
		match    bool
	}{
		{admission.Create, "pods", "", true},
		{admission.Update, "pods", "", true},
		{admission.Delete, "pods", "", true},
		{admission.Update, "pods", "status", true},
		{admission.Update, "pods", "ephemeralcontainers", true},
		{admission.Update, "pods", "resize", true},
		{admission.Create, "pods", "binding", false},
		{admission.Create, "pods", "eviction", false},
		{admission.Connect, "pods", "exec", false},
		{admission.Create, "secrets", "", false},
	} {
		gvr := schema.GroupVersionResource{Version: "v1", Resource: c.resource}
		attr := admission.NewAttributesRecord(toUnstructured(t, agentPod()), nil, gvkPod, orgNS, "pod", gvr, c.sub, c.op, nil, false, &user.DefaultInfo{Name: admin})
		got, _, _, err := m.DefinitionMatches(attr, objInterfaces, acc)
		if err != nil || got != c.match {
			t.Errorf("%s %s/%s: matched %t (%v), want %t", c.op, c.resource, c.sub, got, err, c.match)
		}
	}
}

// TestLocalRegistry: with the environment's own registry named, its copy of an
// allowed image is allowed, and nothing else of that registry.
func TestLocalRegistry(t *testing.T) {
	const local = "registry.example.org:5000/proxy-ghcr/agenity-org/agenity-agent:0.18.0"
	run := func(v validating.Validator, i string) []string {
		p := with(agentPod(), mainC(func(c *corev1.Container) { c.Image = i }))
		return row{req: request{op: admission.Create, user: spawner, obj: p}}.run(t, v)
	}
	pol, _ := render(t)
	if got := run(compile(t, pol), local); !reflect.DeepEqual(got, []string{images}) {
		t.Errorf("no local registry named, its image is refused by %q", got)
	}
	pol, _ = render(t, "--set", "imageVerification.localRegistryHost=registry.example.org:5000")
	v := compile(t, pol)
	for i, want := range map[string][]string{
		local: nil,
		image: nil,
		"registry.example.org:5000/proxy-ghcr/agenity-org/agenity:0.18.0": {images},
		"registry.example.org:5000/agenity-org/agenity-agent:0.18.0":      {images},
	} {
		if got := run(v, i); !reflect.DeepEqual(got, want) {
			t.Errorf("%s: refused by %q, want %q", i, got, want)
		}
	}
}

// TestBadValuesFailTheRender: a value that could change an expression stops the install.
func TestBadValuesFailTheRender(t *testing.T) {
	for set, want := range map[string]string{
		"agentPods.spawnerServiceAccount=x') || ('": "is not the name of a service account",
		"agentPods.spawnerServiceAccount=":          "is not the name of a service account",
		"agentPods.images[0]=example.org/x":         "is not a repository at ghcr.io",
		"agentPods.images[0]=ghcr.io/x/y:1":         "is not a repository at ghcr.io",
		"imageVerification.localRegistryHost=a'b":   "is not a registry host",
	} {
		if _, stderr, err := helmTemplate(t, "--set", set); err == nil || !strings.Contains(stderr, want) {
			t.Errorf("--set %s: %v, want a failed render that says %q", set, err, want)
		}
	}
}

// The fence, the plan's quota and the billing are tested with the Pods of one
// shared file. It names the Pods by what they really wear: the agent Pod what
// this policy lets its spawner write, the workspace and the spawner what their
// chart renders.
func TestTheSharedPodsWearTheRealLabels(t *testing.T) {
	raw, err := os.ReadFile("../../../controllers/pkg/platformscope/testdata/pods.json")
	if err != nil {
		t.Fatal(err)
	}
	var list []struct {
		Name   string            `json:"name"`
		Labels map[string]string `json:"labels"`
	}
	if err := json.Unmarshal(raw, &list); err != nil {
		t.Fatal(err)
	}
	shared := map[string]map[string]string{}
	for _, p := range list {
		shared[p.Name] = p.Labels
	}
	real := map[string]map[string]string{"agent": agentPod().Labels}
	out, err := exec.Command("helm", "template", "bp-agenity", agenityChart, "--namespace", orgNS,
		"--api-versions", "cilium.io/v2", "-f", agenityChart+"/ci/agent-pods-values.yaml").Output()
	if err != nil {
		t.Fatal(err)
	}
	dec := utilyaml.NewYAMLOrJSONDecoder(bytes.NewReader(out), 4096)
	for {
		var doc unstructured.Unstructured
		if err := dec.Decode(&doc.Object); errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			t.Fatal(err)
		}
		worn, _, err := unstructured.NestedStringMap(doc.Object, "spec", "template", "metadata", "labels")
		if err != nil {
			t.Fatal(err)
		}
		switch {
		case doc.GetKind() == "StatefulSet":
			real["agent-workspace"] = worn
		case doc.GetKind() == "Deployment" && worn["app.kubernetes.io/name"] == "bp-agenity-pods":
			real["agent-spawner"] = worn
		}
	}
	for _, name := range []string{"agent", "agent-workspace", "agent-spawner"} {
		if len(real[name]) == 0 || !reflect.DeepEqual(shared[name], real[name]) {
			t.Errorf("%s: the shared file says %v, the Pod wears %v", name, shared[name], real[name])
		}
	}
}
