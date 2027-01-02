// Package agentadmission evaluates the four admission rules of the agent
// platform, native policies: of bp-kyverno-policies
// agent-destinations-own-organization, agent-worker-deployments-bounded
// (AIP-622) and organization-image-path (AIP-633), and of bp-kagent (SEC-636)
// agent-worker-namespace-only (worker_namespace_test.go).
// They are compiled and evaluated as the API server does it (k8s.io/apiserver,
// see ../remotekeyscope), without a cluster: the match constraints, the match
// conditions, the validations and their messages. The workflow
// remote-key-scope-cel.yaml runs it.
package agentadmission

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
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
	// The chart and the tree's one entry point for its dependencies, from the folder of this package.
	chartDir = "../../../../platform/kyverno-policies/chart"
	helmDep  = "../../../../scripts/helm-dep.sh"

	destinations = "agent-destinations-own-organization"
	workers      = "agent-worker-deployments-bounded"

	substrate = "system:serviceaccount:ate-system:ate-controller"
	flux      = "system:serviceaccount:flux-system:helm-controller"
	syncer    = "system:serviceaccount:acme:vc-acme"
	kubeSys   = "system:serviceaccount:kube-system:"
	apiServer = "system:apiserver"
)

// The validations of the first two policies, by their place in the file.
const (
	address = iota
	reference
	handWritten
	controllerEndpoints
	controllerAlias
)

const (
	account = iota
	volumes
	container
)

// What becomes of a request: refused by the validation of that index, or one of these.
const (
	admitted  = -1
	notJudged = -2
)

var templates = map[string]string{
	destinations: "templates/agent-destinations-admission.yaml",
	workers:      "templates/agent-worker-deployments-admission.yaml",
	namespace:    "templates/namespace-admission.yaml",
	imagePath:    "templates/organization-image-path-admission.yaml",
}

var resources = map[string]schema.GroupVersionResource{
	"Agent":               {Group: "api.kagent.dev", Version: "v1alpha3", Resource: "agents"},
	"AgentTemplate":       {Group: "api.kagent.dev", Version: "v1alpha3", Resource: "agenttemplates"},
	"EgressPolicy":        {Group: "api.kagent.dev", Version: "v1alpha3", Resource: "egresspolicies"},
	"Harness":             {Group: "api.kagent.dev", Version: "v1alpha3", Resource: "harnesses"},
	"ModelConfig":         {Group: "api.kagent.dev", Version: "v1alpha3", Resource: "modelconfigs"},
	"ModelProviderConfig": {Group: "api.kagent.dev", Version: "v1alpha3", Resource: "modelproviderconfigs"},
	"RemoteMCPServer":     {Group: "api.kagent.dev", Version: "v1alpha3", Resource: "remotemcpservers"},
	"Endpoints":           {Version: "v1", Resource: "endpoints"},
	"Service":             {Version: "v1", Resource: "services"},
	"EndpointSlice":       {Group: "discovery.k8s.io", Version: "v1", Resource: "endpointslices"},
	"Deployment":          {Group: "apps", Version: "v1", Resource: "deployments"},

	"Pod":                   {Version: "v1", Resource: "pods"},
	"ReplicationController": {Version: "v1", Resource: "replicationcontrollers"},
	"ReplicaSet":            {Group: "apps", Version: "v1", Resource: "replicasets"},
	"StatefulSet":           {Group: "apps", Version: "v1", Resource: "statefulsets"},
	"DaemonSet":             {Group: "apps", Version: "v1", Resource: "daemonsets"},
	"Job":                   {Group: "batch", Version: "v1", Resource: "jobs"},
	"CronJob":               {Group: "batch", Version: "v1", Resource: "cronjobs"},
}

// organizations are the namespaces that the platform labels as an Organization's.
var organizations = []string{"acme", "globex", "nvidia", "proxy-ghcr"}

// built builds the dependencies of a chart once.
var built = map[string]func() error{chartDir: build(chartDir), kagentChart: build(kagentChart)}

func build(chart string) func() error {
	return sync.OnceValue(func() error {
		// #nosec G204 -- the arguments are constants of this test.
		if out, err := exec.Command("sh", helmDep, "build", chart).CombinedOutput(); err != nil {
			return fmt.Errorf("sh %s build %s: %w\n%s", helmDep, chart, err, out)
		}
		return nil
	})
}

// helmTemplate renders a release of chart; args[0] is its name.
func helmTemplate(t *testing.T, chart string, args ...string) []byte {
	t.Helper()
	if err := built[chart](); err != nil {
		t.Fatal(err)
	}
	var stderr bytes.Buffer
	// #nosec G204 -- the arguments are constants of this test.
	cmd := exec.Command("helm", append([]string{"template", args[0], chart}, args[1:]...)...)
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("helm template %v: %v\n%s", args, err, stderr.String())
	}
	return out
}

// render returns the policy, with the defaults of the API server, and its
// binding. values are further arguments of helm.
func render(t *testing.T, name string, values ...string) (*admissionregistrationv1.ValidatingAdmissionPolicy, *admissionregistrationv1.ValidatingAdmissionPolicyBinding) {
	t.Helper()
	chart, args := chartDir, []string{"kyverno-policies", "--namespace", "kyverno"}
	if name == namespace {
		chart, args = kagentChart, append(kitReleases(t)["substrate-crds"], "--set", "namespaceAdmission.previousWorkerDigests={"+earlier+"}")
	}
	out := helmTemplate(t, chart, append(append(args, values...), "--show-only", templates[name])...)
	pol, bind := &admissionregistrationv1.ValidatingAdmissionPolicy{}, &admissionregistrationv1.ValidatingAdmissionPolicyBinding{}
	var kinds []string
	for _, doc := range decode(t, out) {
		u := unstructured.Unstructured{Object: doc}
		var into any = pol
		if u.GetKind() == "ValidatingAdmissionPolicyBinding" {
			into = bind
		}
		if err := runtime.DefaultUnstructuredConverter.FromUnstructuredWithValidation(doc, into, true); err != nil || u.GetName() != name || u.GetAPIVersion() != "admissionregistration.k8s.io/v1" {
			t.Fatalf("%s %s is not %s of admissionregistration.k8s.io/v1: %v", u.GetKind(), u.GetName(), name, err)
		}
		kinds = append(kinds, u.GetKind())
	}
	if !slices.Equal(kinds, []string{"ValidatingAdmissionPolicy", "ValidatingAdmissionPolicyBinding"}) || pol.Spec.MatchConstraints == nil {
		t.Fatalf("%s holds %v, want the policy with its match constraints and the binding", templates[name], kinds)
	}
	return pol, bind
}

func decode(t *testing.T, stream []byte) []map[string]any {
	t.Helper()
	var out []map[string]any
	for dec := utilyaml.NewYAMLOrJSONDecoder(bytes.NewReader(stream), 4096); ; {
		var doc map[string]any
		if err := dec.Decode(&doc); errors.Is(err, io.EOF) {
			return out
		} else if err != nil {
			t.Fatalf("not YAML: %v", err)
		}
		if doc != nil {
			out = append(out, doc)
		}
	}
}

// compiled is a policy compiled as compilePolicy of the admission plugin does
// it, in the environment that checks a new policy.
type compiled struct {
	pol       *admissionregistrationv1.ValidatingAdmissionPolicy
	validator validating.Validator
	errs      []string
}

func compile(in *admissionregistrationv1.ValidatingAdmissionPolicy, strictCost bool) compiled {
	pol := in.DeepCopy()
	// The defaults of the API server (SetDefaults_ValidatingAdmissionPolicy).
	equivalent := admissionregistrationv1.Equivalent
	mc := pol.Spec.MatchConstraints
	mc.NamespaceSelector, mc.ObjectSelector, mc.MatchPolicy = &metav1.LabelSelector{}, &metav1.LabelSelector{}, &equivalent

	vars := plugincel.OptionalVariableDeclarations{HasAuthorizer: true, StrictCost: strictCost}
	messageVars := plugincel.OptionalVariableDeclarations{StrictCost: strictCost}
	base := environment.MustBaseEnvSet(environment.DefaultCompatibilityVersion(), strictCost)
	env, err := plugincel.NewCompositionEnv(plugincel.VariablesTypeName, base)
	if err != nil {
		return compiled{errs: []string{"composition environment: " + err.Error()}}
	}
	out := compiled{pol: pol}
	note := func(what string, err *plugincel.CompilationResult) {
		if err.Error != nil {
			out.errs = append(out.errs, what+": "+err.Error.Error())
		}
	}
	const mode = environment.NewExpressions
	plain := plugincel.NewFilterCompiler(base)
	conditions := make([]plugincel.ExpressionAccessor, len(pol.Spec.MatchConditions))
	for i := range pol.Spec.MatchConditions {
		conditions[i] = (*matchconditions.MatchCondition)(&pol.Spec.MatchConditions[i])
		res := plugincel.NewCompiler(base).CompileCELExpression(conditions[i], vars, mode)
		note("match condition "+pol.Spec.MatchConditions[i].Name, &res)
	}
	c := plugincel.NewCompositedCompilerFromTemplate(env)
	for _, v := range pol.Spec.Variables {
		res := c.CompileAndStoreVariable(&validating.Variable{Name: v.Name, Expression: v.Expression}, vars, mode)
		note("variable "+v.Name, &res)
	}
	validations := make([]plugincel.ExpressionAccessor, len(pol.Spec.Validations))
	messages := make([]plugincel.ExpressionAccessor, len(pol.Spec.Validations))
	for i, v := range pol.Spec.Validations {
		validations[i] = &validating.ValidationCondition{Expression: v.Expression, Message: v.Message, Reason: v.Reason}
		res := c.CompileCELExpression(validations[i], vars, mode)
		note(fmt.Sprintf("validation %d", i), &res)
		if v.MessageExpression != "" {
			messages[i] = &validating.MessageExpressionCondition{MessageExpression: v.MessageExpression}
			res := c.CompileCELExpression(messages[i], messageVars, mode)
			note(fmt.Sprintf("message %d", i), &res)
		}
	}
	out.validator = validating.NewValidator(c.Compile(validations, vars, mode),
		matchconditions.NewMatcher(plain.Compile(conditions, vars, mode), pol.Spec.FailurePolicy, "policy", "validate", pol.Name),
		c.Compile(nil, vars, mode), c.Compile(messages, messageVars, mode), pol.Spec.FailurePolicy)
	return out
}

// request is one write: obj replaces old, or is created. want is what becomes of it.
type request struct {
	name     string
	user     string
	obj, old *unstructured.Unstructured
	want     int
}

var (
	matcher       = generic.NewPolicyMatcher(matching.NewMatcher(nil, nil))
	objInterfaces = admission.NewObjectInterfacesFromScheme(runtime.NewScheme())
)

// judge returns what becomes of r and, when it is refused, the message.
func judge(c compiled, r request) (int, string, error) {
	gvk := r.obj.GroupVersionKind()
	gvr, ok := resources[gvk.Kind]
	if !ok {
		return 0, "", fmt.Errorf("no resource of kind %q", gvk.Kind)
	}
	op, opts, old := admission.Create, runtime.Object(&metav1.CreateOptions{}), runtime.Object(nil)
	if r.old != nil {
		op, opts, old = admission.Update, &metav1.UpdateOptions{}, r.old
	}
	// A debug container reaches a running Pod by its subresource only.
	subresource := ""
	if _, debug, _ := unstructured.NestedSlice(r.obj.Object, "spec", "ephemeralContainers"); debug && r.old != nil {
		subresource = "ephemeralcontainers"
	}
	ns := r.obj.GetNamespace()
	attr := admission.NewAttributesRecord(r.obj, old, gvk, ns, r.obj.GetName(), gvr, subresource, op, opts, false, &user.DefaultInfo{Name: r.user})
	matches, _, _, err := matcher.DefinitionMatches(attr, objInterfaces, validating.NewValidatingAdmissionPolicyAccessor(c.pol))
	if err != nil {
		return 0, "", err
	}
	if !matches {
		return notJudged, "", nil
	}
	versioned := &admission.VersionedAttributes{Attributes: attr, VersionedKind: gvk, VersionedObject: r.obj, VersionedOldObject: old}
	namespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}
	if slices.Contains(organizations, ns) {
		namespace.Labels = map[string]string{"openova.io/organization": ns}
	}
	res := c.validator.Validate(context.Background(), gvr, versioned, nil,
		namespace, celconfig.RuntimeCELCostBudget, nil)
	if len(res.Decisions) == 0 {
		return notJudged, "", nil
	}
	got, message := admitted, ""
	for i, d := range res.Decisions {
		// An error refuses the request too; it is never a verdict of the rule.
		if d.Evaluation == validating.EvalError {
			return 0, "", fmt.Errorf("evaluation error: %s", d.Message)
		}
		if d.Action == validating.ActionDeny && got == admitted {
			got, message = i, d.Message
		}
	}
	return got, message, nil
}

// wrong lists the requests that end otherwise than the table says.
func wrong(c compiled, table []request) []string {
	var out []string
	for _, r := range table {
		got, message, err := judge(c, r)
		if err != nil {
			out = append(out, r.name+": "+err.Error())
		} else if got != r.want {
			out = append(out, fmt.Sprintf("%s: %d (%s), want %d", r.name, got, message, r.want))
		}
	}
	return out
}

func labelled(o *unstructured.Unstructured) *unstructured.Unstructured {
	c := o.DeepCopy()
	c.SetLabels(map[string]string{"app.kubernetes.io/part-of": "cilium"})
	return c
}

// agentObjects reads the cases of testdata/agent-objects.yaml.
func agentObjects(t *testing.T) []request {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", "agent-objects.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	wants := map[string]int{"admit": admitted, "refuse": address, "refuse-reference": reference, "skip": notJudged}
	var out []request
	for _, doc := range decode(t, raw) {
		word, _ := doc["want"].(string)
		want, ok := wants[word]
		if !ok {
			t.Fatalf("want %q is none of %v", word, wants)
		}
		delete(doc, "want")
		r := request{user: "someone@example.test", obj: &unstructured.Unstructured{Object: doc}, want: want}
		r.name = r.obj.GetKind() + "/" + r.obj.GetName()
		if want == notJudged {
			r.old = r.obj.DeepCopy()
		}
		out = append(out, r)
	}
	return out
}

func toUnstructured(t *testing.T, kind string, o runtime.Object) *unstructured.Unstructured {
	t.Helper()
	m, err := runtime.DefaultUnstructuredConverter.ToUnstructured(o)
	if err != nil {
		t.Fatal(err)
	}
	u := &unstructured.Unstructured{Object: m}
	u.SetGroupVersionKind(resources[kind].GroupVersion().WithKind(kind))
	u.SetNamespace("acme")
	return u
}

func endpoints(t *testing.T, name string, ports ...int32) *unstructured.Unstructured {
	t.Helper()
	o := &corev1.Endpoints{ObjectMeta: metav1.ObjectMeta{Name: name}, Subsets: []corev1.EndpointSubset{{Addresses: []corev1.EndpointAddress{{IP: "192.0.2.7"}}}}}
	for _, p := range ports {
		o.Subsets[0].Ports = append(o.Subsets[0].Ports, corev1.EndpointPort{Port: p})
	}
	return toUnstructured(t, "Endpoints", o)
}

// slice is an EndpointSlice of the Service service; a port 0 is one without a number.
func slice(t *testing.T, service string, ports ...int32) *unstructured.Unstructured {
	t.Helper()
	o := &discoveryv1.EndpointSlice{ObjectMeta: metav1.ObjectMeta{Name: "slice-1", Labels: map[string]string{discoveryv1.LabelServiceName: service}},
		AddressType: discoveryv1.AddressTypeIPv4, Endpoints: []discoveryv1.Endpoint{{Addresses: []string{"192.0.2.7"}}}}
	for _, p := range ports {
		if p == 0 {
			o.Ports = append(o.Ports, discoveryv1.EndpointPort{})
		} else {
			o.Ports = append(o.Ports, discoveryv1.EndpointPort{Port: &p})
		}
	}
	return toUnstructured(t, "EndpointSlice", o)
}

func service(t *testing.T, name string, spec corev1.ServiceSpec) *unstructured.Unstructured {
	t.Helper()
	return toUnstructured(t, "Service", &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: spec})
}

// deleting is o with a finalizer, on its way out.
func deleting(o *unstructured.Unstructured) *unstructured.Unstructured {
	c := o.DeepCopy()
	now := metav1.Now()
	c.SetDeletionTimestamp(&now)
	c.SetFinalizers([]string{"example.test/hold"})
	return c
}

// aroundTheAddress is every request on what stands behind an address, and on
// the ways around the policy itself.
func aroundTheAddress(t *testing.T, objects []request) []request {
	t.Helper()
	find := func(name string) *unstructured.Unstructured {
		i := slices.IndexFunc(objects, func(r request) bool { return r.obj.GetName() == name })
		if i < 0 {
			t.Fatalf("no case %s", name)
		}
		return objects[i].obj
	}
	other, public := find("other-origin"), find("public-origin")
	capitals := other.DeepCopy()
	capitals.Object["spec"] = map[string]any{"destinations": []any{map[string]any{"origin": "HTTP://KAGENT-Controller.Other.SVC.cluster.local"}}}
	alias := corev1.ServiceSpec{Type: corev1.ServiceTypeExternalName, ExternalName: "kagent-controller.other.svc.cluster.local"}
	own := corev1.ServiceSpec{Type: corev1.ServiceTypeClusterIP, Selector: map[string]string{"app": "kagent-controller"}, Ports: []corev1.ServicePort{{Port: 8083}}}
	bare := &unstructured.Unstructured{Object: map[string]any{"metadata": map[string]any{"name": "x"}}}
	bare.SetGroupVersionKind(resources["EndpointSlice"].GroupVersion().WithKind("EndpointSlice"))
	bare.SetNamespace("acme")
	empty := bare.DeepCopy()
	empty.SetGroupVersionKind(resources["Endpoints"].GroupVersion().WithKind("Endpoints"))
	out := []request{
		{"the label that exempts from the policy engine", flux, labelled(other), nil, address},
		{"another controller in capitals, with no port", flux, capitals, nil, address},
		{"changed to another controller", flux, other, public, address},
		{"changed to another controller while it is being deleted", flux, deleting(other), deleting(public), address},
		{"a finalizer taken from an old object", flux, deleting(other), deleting(other), notJudged},

		{"endpoints of a tool", syncer, endpoints(t, "tool", 8080), nil, admitted},
		{"endpoints on 8083", syncer, endpoints(t, "tool", 8083), nil, handWritten},
		{"endpoints on 8083 behind another port", syncer, endpoints(t, "tool", 8080, 8083), nil, handWritten},
		{"endpoints changed to 8083", syncer, endpoints(t, "tool", 8083), endpoints(t, "tool", 8080), handWritten},
		{"endpoints changed to 8083 while they are being deleted", syncer, deleting(endpoints(t, "tool", 8083)), deleting(endpoints(t, "tool", 8080)), handWritten},
		{"endpoints on 8083 with the exempting label", syncer, labelled(endpoints(t, "tool", 8083)), nil, handWritten},
		{"endpoints on 8083 by a person", "someone@example.test", endpoints(t, "tool", 8083), nil, handWritten},
		{"endpoints with no port", syncer, endpoints(t, "tool"), nil, admitted},
		{"endpoints with nothing", syncer, empty, nil, admitted},
		{"endpoints of the own controller", syncer, endpoints(t, "kagent-controller", 9999), nil, controllerEndpoints},
		{"endpoints of the own controller with no port", syncer, endpoints(t, "kagent-controller"), nil, controllerEndpoints},

		{"slice of a tool", syncer, slice(t, "tool", 8080), nil, admitted},
		{"slice on 8083", syncer, slice(t, "tool", 8083), nil, handWritten},
		{"slice on 8083, second port", syncer, slice(t, "tool", 8080, 8083), nil, handWritten},
		{"slice whose port has no number", syncer, slice(t, "tool", 0), nil, handWritten},
		{"slice with ports null", syncer, slice(t, "tool"), nil, admitted},
		{"slice with nothing", syncer, bare, nil, admitted},
		{"slice of the own controller", syncer, slice(t, "kagent-controller", 9999), nil, controllerEndpoints},
		{"slice given to the own controller", syncer, slice(t, "kagent-controller", 9999), slice(t, "tool", 9999), controllerEndpoints},

		{"the own controller's Service", flux, service(t, "kagent-controller", own), nil, admitted},
		{"another Service on 8083", flux, service(t, "tool", own), nil, admitted},
		{"another alias", flux, service(t, "tool", alias), nil, admitted},
		{"the own controller's Service as an alias", flux, service(t, "kagent-controller", alias), nil, controllerAlias},
		{"the own controller's Service made an alias", syncer, service(t, "kagent-controller", alias), service(t, "kagent-controller", own), controllerAlias},
		{"the alias by the controller manager", "system:kube-controller-manager", service(t, "kagent-controller", alias), nil, controllerAlias},
	}
	for _, who := range []string{apiServer, "system:kube-controller-manager", kubeSys + "endpoint-controller", kubeSys + "endpointslice-controller",
		kubeSys + "endpointslicemirroring-controller", "system:serviceaccount:velero:velero"} {
		out = append(out,
			request{"endpoints of the own controller by " + who, who, endpoints(t, "kagent-controller", 8083), nil, notJudged},
			request{"slice of the own controller by " + who, who, slice(t, "kagent-controller", 8083), slice(t, "kagent-controller", 8083), notJudged},
			request{"another controller's address by " + who, who, other, nil, address})
	}
	for _, who := range []string{kubeSys + "default", "system:serviceaccount:acme:endpointslice-controller", "endpointslice-controller"} {
		out = append(out, request{"slice on 8083 by " + who, who, slice(t, "tool", 8083), nil, handWritten})
	}
	return out
}

func destinationTable(t *testing.T) []request {
	t.Helper()
	objects := agentObjects(t)
	return append(objects, aroundTheAddress(t, objects)...)
}

// deployment is the worker Deployment of testdata, changed by f and renamed.
func deployment(t *testing.T, name string, f func(pod, worker map[string]any)) *unstructured.Unstructured {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", "worker-deployment.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	o := &unstructured.Unstructured{Object: decode(t, raw)[0]}
	o.SetName(name)
	pod := o.Object["spec"].(map[string]any)["template"].(map[string]any)["spec"].(map[string]any)
	pod["serviceAccountName"] = name
	if f != nil {
		f(pod, pod["containers"].([]any)[0].(map[string]any))
	}
	return o
}

type fields = map[string]any

func add(m fields, key string, v any) {
	list, _ := m[key].([]any)
	m[key] = append(list, v)
}

func volume(source string, body fields) func(pod, worker fields) {
	return func(pod, _ fields) { add(pod, "volumes", fields{"name": "extra", source: body}) }
}

func projection(source string, body fields) func(pod, worker fields) {
	return volume("projected", fields{"sources": []any{fields{source: body}}})
}

func image(ref string) func(pod, worker fields) {
	return func(_, worker fields) { worker["image"] = ref }
}

func deploymentTable(t *testing.T) []request {
	t.Helper()
	b, c := strings.Repeat("b", 64), strings.Repeat("c", 64)
	shell := "registry.example.test/tools/shell@sha256:" + c
	runsAs := func(name string) func(pod, worker fields) {
		return func(pod, _ fields) { pod["serviceAccountName"] = name }
	}
	cases := []struct {
		name string
		f    func(pod, worker fields)
		want int
	}{
		{"agents-acme", nil, admitted},
		{"agents-micro", func(pod, worker fields) {
			worker["image"] = "registry.example.test/substrate/ateworker-microvm@sha256:" + b
			volume("hostPath", fields{"path": "/dev/net/tun", "type": "CharDevice"})(pod, worker)
		}, admitted},
		{"atenet-egress", runsAs("agents-acme"), account},
		{"agents-as-the-signer", runsAs("podcertificate-controller"), account},
		{"agents-as-another", runsAs("agents-acme"), account},
		{"agents-secret", volume("secret", fields{"secretName": "s"}), volumes},
		{"agents-configmap", volume("configMap", fields{"name": "c"}), volumes},
		{"agents-csi", volume("csi", fields{"driver": "secrets-store.csi.k8s.io", "readOnly": true,
			"volumeAttributes": fields{"secretProviderClass": "podcertificate-controller-ca-pools"}}), volumes},
		{"agents-projected-secret", projection("secret", fields{"name": "s"}), volumes},
		{"agents-projected-token", projection("serviceAccountToken", fields{"path": "token"}), volumes},
		{"agents-other-signer", projection("podCertificate", fields{"signerName": "servicedns.podcert.ate.dev/identity", "keyType": "ECDSAP256"}), volumes},
		{"agents-node-path", volume("hostPath", fields{"path": "/"}), volumes},
		{"agents-env-secret", func(_, worker fields) {
			add(worker, "env", fields{"name": "KEY", "valueFrom": fields{"secretKeyRef": fields{"name": "s", "key": "k"}}})
		}, container},
		{"agents-env-from", func(_, worker fields) {
			add(worker, "envFrom", fields{"secretRef": fields{"name": "s"}})
		}, container},
		{"agents-other-image", image(shell), container},
		{"agents-image-by-tag", image("registry.example.test/substrate/ateworker-gvisor:v1.0.0"), container},
		{"agents-privileged", func(_, worker fields) { worker["securityContext"] = fields{"privileged": true} }, container},
		{"agents-host-network", func(pod, _ fields) { pod["hostNetwork"] = true }, container},
		{"agents-init-container", func(pod, _ fields) { add(pod, "initContainers", fields{"name": "i", "image": shell}) }, container},
	}
	var table []request
	for _, x := range cases {
		table = append(table, request{x.name, substrate, deployment(t, x.name, x.f), nil, x.want})
	}
	elsewhere := deployment(t, "elsewhere", runsAs("default"))
	elsewhere.SetNamespace("acme")
	table = append(table, request{"another namespace", substrate, elsewhere, nil, notJudged})
	for _, x := range cases {
		table = append(table, request{x.name + " by another account", flux, deployment(t, x.name, x.f), nil, notJudged})
	}
	// Beyond the 39 of the first form.
	good := deployment(t, "agents-acme", nil)
	secret := deployment(t, "agents-acme", volume("secret", fields{"secretName": "s"}))
	return append(table,
		request{"the label that exempts from the policy engine", substrate, labelled(secret), nil, volumes},
		request{"changed to mount a Secret", substrate, secret, good, volumes},
		request{"changed to mount a Secret while it is being deleted", substrate, deleting(secret), deleting(good), volumes},
	)
}

func tables(t *testing.T) map[string][]request {
	t.Helper()
	return map[string][]request{destinations: destinationTable(t), workers: deploymentTable(t), namespace: namespaceTable(t)}
}

// The API server takes the policies, and each request of the tables ends as its table says.
func TestRequests(t *testing.T) {
	for name, table := range tables(t) {
		pol, _ := render(t, name)
		for _, strict := range []bool{false, true} {
			c := compile(pol, strict)
			if len(c.errs) > 0 {
				t.Fatalf("%s (strict cost %t) does not compile:\n%s", name, strict, strings.Join(c.errs, "\n"))
			}
			if bad := wrong(c, table); len(bad) > 0 {
				t.Errorf("%s (strict cost %t):\n%s", name, strict, strings.Join(bad, "\n"))
			}
		}
		refused := 0
		for _, r := range table {
			if r.want >= 0 {
				refused++
			}
		}
		t.Logf("%s: %d requests, %d of them refused", name, len(table), refused)
	}
}

// Nothing narrows a policy but what its file explains: no selector, so no
// label, no exclusion and no parameter, and an error refuses.
func TestShape(t *testing.T) {
	for name := range templates {
		pol, bind := render(t, name)
		s, b := pol.Spec, bind.Spec
		if s.FailurePolicy == nil || *s.FailurePolicy != admissionregistrationv1.Fail || s.ParamKind != nil {
			t.Errorf("%s: failurePolicy %v, paramKind %v, want Fail and none", name, s.FailurePolicy, s.ParamKind)
		}
		if mc := s.MatchConstraints; mc.NamespaceSelector != nil || mc.ObjectSelector != nil || mc.MatchPolicy != nil || len(mc.ExcludeResourceRules) > 0 {
			t.Errorf("%s narrows its match: %+v", name, mc)
		}
		if b.PolicyName != name || b.ParamRef != nil || b.MatchResources != nil || !slices.Equal(b.ValidationActions, []admissionregistrationv1.ValidationAction{admissionregistrationv1.Deny}) {
			t.Errorf("%s: the binding is %+v, want this policy in Deny with nothing narrowed", name, b)
		}
		for i, v := range s.Validations {
			if v.Message == "" || strings.Contains(v.Message, "\n") {
				t.Errorf("%s: validation %d has no message of one line: %q", name, i, v.Message)
			}
		}
	}
}

// The refusal names the address without the user in front of it.
func TestMessage(t *testing.T) {
	pol, _ := render(t, destinations)
	c := compile(pol, true)
	for _, r := range agentObjects(t) {
		if r.want != address {
			continue
		}
		_, message, err := judge(c, r)
		if err != nil || !strings.HasPrefix(message, "This agent object may not reach `") || !strings.Contains(message, "kagent-controller.acme.svc.cluster.local. Name") {
			t.Errorf("%s: %q (%v)", r.name, message, err)
		}
		if r.obj.GetName() == "user-in-front" && !strings.HasPrefix(message, "This agent object may not reach `kagent-controller.other.svc.cluster.local`: ") {
			t.Errorf("the message shows the user part: %q", message)
		}
	}
}

// A model with many headers stays inside the cost budget of one request.
func TestLargeObject(t *testing.T) {
	pol, _ := render(t, destinations)
	headers := fields{}
	for i := range 500 {
		headers[fmt.Sprintf("x-header-%d", i)] = "https://models.example.test/" + strings.Repeat("v", 200)
	}
	o := &unstructured.Unstructured{Object: fields{"apiVersion": "api.kagent.dev/v1alpha3", "kind": "ModelConfig",
		"metadata": fields{"name": "large", "namespace": "acme"}, "spec": fields{"provider": "OpenAI", "defaultHeaders": headers}}}
	many := endpoints(t, "tool", 8080)
	subset := many.Object["subsets"].([]any)[0]
	for range 1000 {
		add(many.Object, "subsets", subset)
	}
	table := []request{{"large ModelConfig", flux, o, nil, admitted}, {"many endpoints", syncer, many, nil, admitted}}
	if bad := wrong(compile(pol, true), table); len(bad) > 0 {
		t.Error(strings.Join(bad, "\n"))
	}
}

// Each rule decides something: without it, requests of the table end otherwise.
func TestEachRuleIsNeeded(t *testing.T) {
	type policy = admissionregistrationv1.ValidatingAdmissionPolicy
	without := func(i int) func(p *policy) {
		return func(p *policy) { p.Spec.Validations[i].Expression = "true" }
	}
	replace := func(variable, was, is string) func(p *policy) {
		return func(p *policy) {
			for i := range p.Spec.Variables {
				if v := &p.Spec.Variables[i]; v.Name == variable && strings.Contains(v.Expression, was) {
					v.Expression = strings.Replace(v.Expression, was, is, 1)
					return
				}
			}
			t.Fatalf("variable %s does not hold %q", variable, was)
		}
	}
	inValidation := func(i int, was, is string) func(p *policy) {
		return func(p *policy) {
			v := &p.Spec.Validations[i]
			if !strings.Contains(v.Expression, was) {
				t.Fatalf("validation %d does not hold %q", i, was)
			}
			v.Expression = strings.Replace(v.Expression, was, is, 1)
		}
	}
	condition := func(i int, is string) func(p *policy) {
		return func(p *policy) { p.Spec.MatchConditions[i].Expression = is }
	}
	noResource := func(name string) func(p *policy) {
		return func(p *policy) {
			for i := range p.Spec.MatchConstraints.ResourceRules {
				r := &p.Spec.MatchConstraints.ResourceRules[i]
				if j := slices.Index(r.Resources, name); j >= 0 {
					r.Resources = slices.Delete(r.Resources, j, j+1)
					return
				}
			}
			t.Fatalf("no resource rule names %s", name)
		}
	}
	type mutant struct {
		policy, name string
		change       func(p *policy)
	}
	mutants := []mutant{
		{destinations, "the verdict on addresses", without(address)},
		{destinations, "the clause on port 8083", replace("refused", `a.matches(r':0*8083([^0-9]|$)')`, "false")},
		{destinations, "the own controller's exception from it", replace("refused", `!a.matches(r'^://kagent-controller\.'`, `!a.matches(r'^://no-controller\.'`)},
		{destinations, "the clause on the controller's name", replace("refused", `a.matches(r'^://(.*@)?(kagent-controller\.[a-z0-9-]+`, `a.matches(r'^://(.*@)?(no-controller\.[a-z0-9-]+`)},
		{destinations, "the clause on wildcards", replace("refused", `|\*(\.[a-z0-9-]+)*\.(svc`, `|no(\.[a-z0-9-]+)*\.(svc`)},
		{destinations, "capitals read as small letters", replace("authorities", ".lowerAscii()", "")},
		{destinations, "an address without a scheme", replace("written", "(object.spec.url.contains('//') ? '' : '://')", "''")},
		{destinations, "the host of ollama without a scheme", replace("written", "'://' + object.spec.?ollama", "'' + object.spec.?ollama")},
		{destinations, "the plugins of a template", replace("sources", " + variables.template.?plugins.orValue([])", "")},
		{destinations, "the s3 sources", replace("sources", "a.?source.?bucket.?s3.?endpoint.orValue('')", "''")},
		{destinations, "the inline template of an agent", replace("template", "object.spec.?template.?inline.orValue(dyn({}))", "dyn({})")},
		{destinations, "the address in a ConfigMap", without(reference)},
		{destinations, "hand-written endpoints on 8083", without(handWritten)},
		{destinations, "a slice's port without a number", replace("ports", "p.?port.orValue(8083)", "p.?port.orValue(0)")},
		{destinations, "null in place of a slice's ports", replace("ports", "object.?ports.orValue(null) == null ? [] :", "")},
		{destinations, "the endpoints of the own controller", without(controllerEndpoints)},
		{destinations, "the own controller's Service as an alias", without(controllerAlias)},
		{destinations, "the alias only, not the Service", inValidation(controllerAlias, "object.spec.?type.orValue('') != 'ExternalName'", "false")},
		{destinations, "a change while it is being deleted", condition(0, "!has(object.metadata.deletionTimestamp)")},
		{destinations, "the end of a deletion", condition(0, "true")},
		{destinations, "the cluster's endpoint controllers let in", condition(1, "true")},
		{workers, "name and account", without(account)},
		{workers, "volumes", without(volumes)},
		{workers, "image, environment, privileges", without(container)},
		{workers, "the image", inValidation(container, `c.image.matches(r'(^|/)ateworker-[a-z]+@sha256:[0-9a-f]{64}$')`, "true")},
		{workers, "the init containers", replace("containers", " + variables.pod.?initContainers.orValue([])", "")},
		{workers, "the signer of the certificate", inValidation(volumes, "s.podCertificate.signerName == 'podidentity.podcert.ate.dev/identity'", "true")},
		{workers, "the requester", condition(0, "request.namespace == 'ate-system'")},
		{workers, "the namespace", condition(0, "request.userInfo.username == '"+substrate+"'")},
		{workers, "the match on deployments", noResource("deployments")},

		{namespace, "the writers", without(writer)},
		{namespace, "the form of a worker", without(workerForm)},
		{namespace, "the form of a part", without(partForm)},
		{namespace, "the paths of the host", without(hostPath)},
		{namespace, "nothing of the node", without(nodeShare)},
		{namespace, "the worker's account", inValidation(workerForm, "variables.account == variables.pool", "true")},
		{namespace, "the name of a pool", inValidation(workerForm, "variables.pool.startsWith('agents-')", "true")},
		{namespace, "the worker's image", inValidation(workerForm, "c.image in variables.workerImages", "true")},
		{namespace, "the worker's image in full", inValidation(workerForm, "c.image in variables.workerImages", "variables.workerImages.exists(i, c.image.startsWith(i.substring(0, i.indexOf('@'))))")},
		{namespace, "the accounts of the parts", inValidation(partForm, "variables.account in variables.partImages", "true")},
		{namespace, "the moving tag of a part", inValidation(partForm, "['', ':latest']", "[':none']")},
		{namespace, "the image as a volume", inValidation(hostPath, "!has(v.image)", "true")},
		{namespace, "the creation of a Pod only", inValidation(writer, "request.operation == 'CREATE'", "true")},
		{namespace, "the init containers", replace("containers", "variables.pod.?initContainers.orValue([])", "[]")},
		{namespace, "the debug containers", replace("containers", "variables.pod.?ephemeralContainers.orValue([])", "[]")},
		{namespace, "the namespace", condition(0, "true")},
		{namespace, "an update that changes nothing that runs", condition(1, "true")},
		{namespace, "a change of what runs", condition(1, "request.operation == 'CREATE'")},
	}
	for _, name := range []string{"agents", "agenttemplates", "egresspolicies", "harnesses", "modelconfigs", "modelproviderconfigs", "remotemcpservers", "endpoints", "services", "endpointslices"} {
		mutants = append(mutants, mutant{destinations, "the match on " + name, noResource(name)})
	}
	for _, name := range []string{"pods", "pods/ephemeralcontainers", "replicationcontrollers", "deployments", "replicasets", "statefulsets", "daemonsets", "jobs", "cronjobs"} {
		mutants = append(mutants, mutant{namespace, "the match on " + name, noResource(name)})
	}
	all := tables(t)
	for _, m := range mutants {
		pol, _ := render(t, m.policy)
		m.change(pol)
		c := compile(pol, true)
		if len(c.errs) > 0 {
			t.Errorf("%s without %s does not compile: %s", m.policy, m.name, strings.Join(c.errs, "; "))
			continue
		}
		red := wrong(c, all[m.policy])
		if len(red) == 0 {
			t.Errorf("%s without %s: no request of the table changes", m.policy, m.name)
		}
		t.Logf("%s without %s: %d of %d requests red", m.policy, m.name, len(red), len(all[m.policy]))
	}
}
