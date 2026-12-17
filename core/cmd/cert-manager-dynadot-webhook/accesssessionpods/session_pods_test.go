// Package accesssessionpods evaluates the admission policy access-session-pods
// of bp-guacamole (ACC-108) with the Kubernetes admission evaluator, without
// a cluster, as package remotekeyscope does for its rule: this is the one Go
// module whose dependencies hold k8s.io/apiserver.
//
// The test renders platform/guacamole/chart with helm, reads the policy and
// its binding, and compiles the policy as the API server does
// (k8s.io/apiserver pkg/admission/plugin/policy/validating, compilePolicy).
// It decides which requests the policy matches with the API server's matcher
// (pkg/admission/plugin/policy/matching), and evaluates one table of requests
// on pods. The admitted pods are testdata/session-pod.json, for a session of
// kind database (ACC-132) testdata/session-pod-database.json and for a session
// of kind web (ACC-211) testdata/session-pod-web.json, which
// TestPodShape_IsTheAdmittedShape, TestDatabasePodShape_IsTheAdmittedShape and
// TestWebPodShape_IsTheAdmittedShape of core/controllers/access/internal/kinds
// hold equal to the pods the access controller builds. Each other row changes
// one thing and names the one sentence that refuses it; every other rule of
// the policy must admit that row, and no rule may fail to evaluate.
// TestEveryRuleHasARow drops each validation in turn and requires a row to
// turn red, so no rule is without a row that needs it.
//
// session_token_test.go evaluates the policy access-session-token (ACC-131)
// the same way, on TokenRequests for the session account.
//
// The workflow remote-key-scope-cel.yaml runs this package when the chart
// changes.
package accesssessionpods

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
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
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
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
	celconfig "k8s.io/apiserver/pkg/apis/cel"
	"k8s.io/apiserver/pkg/authentication/user"
	"k8s.io/apiserver/pkg/cel/environment"
)

const (
	policyName = "access-session-pods"
	release    = "guacamole"
	releaseNS  = "guacamole"
	template   = "templates/admission-session-pods.yaml"
	// chartDir and helmDep are the chart and the tree's one entry point for
	// its dependencies, from the folder of this package.
	chartDir = "../../../../platform/guacamole/chart"
	helmDep  = "../../../../scripts/helm-dep.sh"
	fixture  = "testdata/session-pod.json"
	// dbFixture is the session pod of kind database (ACC-132).
	dbFixture = "testdata/session-pod-database.json"
	// webFixture is the session pod of kind web (ACC-211).
	webFixture = "testdata/session-pod-web.json"
	// desktopFixture is the session pod of kind database whose tool is the
	// graphical client (ACC-213).
	desktopFixture = "testdata/session-pod-database-desktop.json"

	controller   = "system:serviceaccount:guacamole:access-controller"
	admin        = "system:admin"
	guacdSHA     = "sha256:1111111111111111111111111111111111111111111111111111111111111111"
	agentSHA     = "sha256:2222222222222222222222222222222222222222222222222222222222222222"
	dbProxySHA   = "sha256:4444444444444444444444444444444444444444444444444444444444444444"
	psqlSHA      = "sha256:5555555555555555555555555555555555555555555555555555555555555555"
	browserSHA   = "sha256:7777777777777777777777777777777777777777777777777777777777777777"
	guacdImage   = "ghcr.io/openova-io/openova/guacd@" + guacdSHA
	agentImage   = "ghcr.io/openova-io/openova/access-session-agent@" + agentSHA
	dbProxyImage = "ghcr.io/openova-io/openova/access-db-proxy@" + dbProxySHA
	psqlImage    = "ghcr.io/openova-io/openova/access-tool-psql@" + psqlSHA
	browserImage = "ghcr.io/openova-io/openova/access-browser@" + browserSHA
	desktopSHA   = "sha256:8888888888888888888888888888888888888888888888888888888888888888"
	desktopImage = "ghcr.io/openova-io/openova/access-tool-db-desktop@" + desktopSHA
)

// The sentences of the policy, one per validation, in its order.
const (
	sayCreator    = "only the access controller creates a pod with a session label or the service account access-session"
	sayLabels     = "a session label is never added to, changed on or removed from an existing pod"
	sayOwnLabels  = "a pod of the access controller carries the session label true and its session's UID"
	sayAccount    = "a session pod runs as the service account access-session and mounts no token"
	sayHost       = "a session pod shares no namespace with its node or between its containers"
	sayContainers = "a session pod has exactly the containers guacd and agent, one of kind database also db-proxy and tool, and one of kind web also browser"
	sayImages     = "every container of a session pod runs the image the chart names for it"
	sayHardened   = "no container of a session pod is privileged, may gain privileges or writes its root file system"
	sayCaps       = "every container of a session pod drops all capabilities and adds none"
	sayVolumes    = "a session pod has the volumes rec and tmp (emptyDir), creds (the mount driver and its own mount class) and config (its own annotations), and no other"
	sayCredsMount = "only the agent, and the db-proxy of a pod of kind database, mount the credential volume creds"
	sayBrowserTmp = "the browser of a pod of kind web mounts tmp at /tmp and nothing else"
	sayNode       = "a session pod names no node: no node name, node selector or affinity"
	sayTolerates  = "a session pod tolerates only a not-ready or unreachable node, as the API server adds to every pod"
	sayRunning    = "the containers and tolerations of a session pod do not change"
	sayEphMount   = "an ephemeral container of a session pod mounts no volume"
	sayEphTarget  = "an ephemeral container of a session pod joins no container's processes"
	sayEphPriv    = "an ephemeral container of a session pod is not privileged and adds no capability"
)

var sentences = []string{sayCreator, sayLabels, sayOwnLabels, sayAccount, sayHost, sayContainers, sayImages, sayHardened, sayCaps,
	sayVolumes, sayCredsMount, sayBrowserTmp, sayNode, sayTolerates, sayRunning, sayEphMount, sayEphTarget, sayEphPriv}

var (
	depsOnce sync.Once
	depsOut  []byte
	depsErr  error
)

// render renders the template with the five session images set and returns
// the policy and its binding.
func render(t *testing.T, extra ...string) (*admissionregistrationv1.ValidatingAdmissionPolicy, *admissionregistrationv1.ValidatingAdmissionPolicyBinding) {
	t.Helper()
	return renderPolicy(t, template, policyName, extra...)
}

// renderPolicy renders the chart's template file tmpl and returns the policy
// named name and its binding.
func renderPolicy(t *testing.T, tmpl, name string, extra ...string) (*admissionregistrationv1.ValidatingAdmissionPolicy, *admissionregistrationv1.ValidatingAdmissionPolicyBinding) {
	t.Helper()
	// As tests/render.sh: the dependencies are built once, when charts/ holds none.
	depsOnce.Do(func() {
		if built, _ := filepath.Glob(filepath.Join(chartDir, "charts", "*.tgz")); len(built) == 0 {
			depsOut, depsErr = exec.Command("sh", helmDep, "build", chartDir).CombinedOutput()
		}
	})
	if depsErr != nil {
		t.Fatalf("sh %s build %s: %v\n%s", helmDep, chartDir, depsErr, depsOut)
	}
	args := append([]string{"template", release, chartDir, "--namespace", releaseNS, "--show-only", tmpl,
		"--set", "access.session.images.guacd.digest=" + guacdSHA, "--set", "access.session.images.agent.digest=" + agentSHA,
		"--set", "access.session.images.dbProxy.digest=" + dbProxySHA, "--set", "access.session.images.toolPsql.digest=" + psqlSHA,
		"--set", "access.session.images.browser.digest=" + browserSHA, "--set", "access.session.images.toolDbDesktop.digest=" + desktopSHA}, extra...)
	cmd := exec.Command("helm")
	cmd.Args = append(cmd.Args, args...)
	if cmd.Err != nil {
		t.Fatalf("helm is not on PATH; this test renders the chart with it: %v", cmd.Err)
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("%s: %v\n%s", cmd.String(), err, stderr.String())
	}
	var pol *admissionregistrationv1.ValidatingAdmissionPolicy
	var bind *admissionregistrationv1.ValidatingAdmissionPolicyBinding
	dec := utilyaml.NewYAMLOrJSONDecoder(bytes.NewReader(out), 4096)
	for {
		var doc map[string]any
		if err := dec.Decode(&doc); err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			t.Fatalf("the render is not YAML: %v", err)
		}
		u := unstructured.Unstructured{Object: doc}
		if doc == nil || u.GetName() != name {
			continue
		}
		switch u.GetKind() {
		case "ValidatingAdmissionPolicy":
			pol = &admissionregistrationv1.ValidatingAdmissionPolicy{}
			err = runtime.DefaultUnstructuredConverter.FromUnstructuredWithValidation(doc, pol, true)
		case "ValidatingAdmissionPolicyBinding":
			bind = &admissionregistrationv1.ValidatingAdmissionPolicyBinding{}
			err = runtime.DefaultUnstructuredConverter.FromUnstructuredWithValidation(doc, bind, true)
		}
		if err != nil {
			t.Fatalf("%s %s does not decode as admissionregistration.k8s.io/v1: %v", u.GetKind(), name, err)
		}
	}
	if pol == nil || bind == nil {
		t.Fatalf("the render holds no ValidatingAdmissionPolicy or no binding named %s", name)
	}
	// The API server's defaults (SetDefaults_ValidatingAdmissionPolicy): every
	// namespace and object, equivalent resources.
	mc := pol.Spec.MatchConstraints
	if mc.NamespaceSelector == nil {
		mc.NamespaceSelector = &metav1.LabelSelector{}
	}
	if mc.ObjectSelector == nil {
		mc.ObjectSelector = &metav1.LabelSelector{}
	}
	if mc.MatchPolicy == nil {
		equivalent := admissionregistrationv1.Equivalent
		mc.MatchPolicy = &equivalent
	}
	return pol, bind
}

// compiled is a policy compiled as compilePolicy of the validating admission plugin does it.
type compiled struct {
	validator validating.Validator
	errs      []string
}

func compile(pol *admissionregistrationv1.ValidatingAdmissionPolicy, strictCost bool) compiled {
	optionalVars := plugincel.OptionalVariableDeclarations{HasParams: pol.Spec.ParamKind != nil, HasAuthorizer: true, StrictCost: strictCost}
	messageVars := plugincel.OptionalVariableDeclarations{HasParams: pol.Spec.ParamKind != nil, HasAuthorizer: false, StrictCost: strictCost}
	env, err := plugincel.NewCompositionEnv(plugincel.VariablesTypeName, environment.MustBaseEnvSet(environment.DefaultCompatibilityVersion(), strictCost))
	if err != nil {
		return compiled{errs: []string{"composition environment: " + err.Error()}}
	}
	c := plugincel.NewCompositedCompilerFromTemplate(env)
	var errs []string
	for _, v := range pol.Spec.Variables {
		if res := c.CompileAndStoreVariable(&validating.Variable{Name: v.Name, Expression: v.Expression}, optionalVars, environment.StoredExpressions); res.Error != nil {
			errs = append(errs, "variable "+v.Name+": "+res.Error.Error())
		}
	}
	validations := make([]plugincel.ExpressionAccessor, len(pol.Spec.Validations))
	messages := make([]plugincel.ExpressionAccessor, len(pol.Spec.Validations))
	for i, v := range pol.Spec.Validations {
		cond := &validating.ValidationCondition{Expression: v.Expression, Message: v.Message, Reason: v.Reason}
		if res := c.CompileCELExpression(cond, optionalVars, environment.StoredExpressions); res.Error != nil {
			errs = append(errs, "validation "+v.Message+": "+res.Error.Error())
		}
		validations[i] = cond
		if v.MessageExpression != "" {
			messages[i] = &validating.MessageExpressionCondition{MessageExpression: v.MessageExpression}
		}
	}
	return compiled{validator: validating.NewValidator(c.Compile(validations, optionalVars, environment.StoredExpressions), nil,
		c.Compile(nil, optionalVars, environment.StoredExpressions), c.Compile(messages, messageVars, environment.StoredExpressions),
		pol.Spec.FailurePolicy), errs: errs}
}

var (
	gvkPod        = schema.GroupVersionKind{Version: "v1", Kind: "Pod"}
	gvrPod        = schema.GroupVersionResource{Version: "v1", Resource: "pods"}
	objInterfaces = admission.NewObjectInterfacesFromScheme(runtime.NewScheme())
)

// request is one request on a pod: the operation, the subresource, the user,
// the pod and, for an update, the pod as it was.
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

func attributes(t *testing.T, r request) *admission.VersionedAttributes {
	t.Helper()
	obj := toUnstructured(t, r.obj)
	var old runtime.Object
	var opts runtime.Object = &metav1.CreateOptions{}
	if r.old != nil {
		old, opts = toUnstructured(t, r.old), &metav1.UpdateOptions{}
	}
	attr := admission.NewAttributesRecord(obj, old, gvkPod, r.obj.Namespace, r.obj.Name, gvrPod, r.sub, r.op, opts, false, &user.DefaultInfo{Name: r.user})
	v := &admission.VersionedAttributes{Attributes: attr, VersionedKind: gvkPod, VersionedObject: obj}
	if old != nil {
		v.VersionedOldObject = old
	}
	return v
}

// refusals evaluates the request and returns the sentences of the rules that
// refuse it, sorted; a rule that fails to evaluate is an error.
func refusals(t *testing.T, c compiled, r request) ([]string, error) {
	t.Helper()
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: r.obj.Namespace}}
	res := c.validator.Validate(context.Background(), gvrPod, attributes(t, r), nil, ns, celconfig.RuntimeCELCostBudget, nil)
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

// loaded is the pod the access controller builds, with the chart's images;
// loadedDatabase and loadedWeb the same for a session of kind database and of
// kind web.
func loaded(t *testing.T) *corev1.Pod {
	t.Helper()
	return load(t, fixture)
}

func loadedDatabase(t *testing.T) *corev1.Pod {
	t.Helper()
	return load(t, dbFixture)
}

func loadedWeb(t *testing.T) *corev1.Pod {
	t.Helper()
	return load(t, webFixture)
}

func load(t *testing.T, path string) *corev1.Pod {
	t.Helper()
	b, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		t.Fatal(err)
	}
	p := &corev1.Pod{}
	if err := json.Unmarshal(b, p); err != nil {
		t.Fatalf("%s: %v", path, err)
	}
	images := map[string]string{"guacd": guacdImage, "agent": agentImage, "db-proxy": dbProxyImage, "tool": psqlImage, "browser": browserImage}
	for i, c := range p.Spec.Containers {
		if images[c.Name] == "" {
			t.Fatalf("%s: a container %s the test names no image for", path, c.Name)
		}
		p.Spec.Containers[i].Image = images[c.Name]
	}
	return p
}

// stored is the pod as the API server holds it when the policy sees it: the
// two tolerations of its admission plugin DefaultTolerationSeconds added.
// storedDatabase and storedWeb the same for a session of kind database and of
// kind web.
func stored(t *testing.T) *corev1.Pod {
	t.Helper()
	return tolerated(loaded(t))
}

func storedDatabase(t *testing.T) *corev1.Pod {
	t.Helper()
	return tolerated(loadedDatabase(t))
}

func storedWeb(t *testing.T) *corev1.Pod {
	t.Helper()
	return tolerated(loadedWeb(t))
}

// storedDesktop is the pod of kind database whose tool runs the graphical
// client's image (ACC-213), as the API server holds it.
func storedDesktop(t *testing.T) *corev1.Pod {
	t.Helper()
	p := tolerated(load(t, desktopFixture))
	container(p, "tool").Image = desktopImage
	return p
}

func tolerated(p *corev1.Pod) *corev1.Pod {
	seconds := int64(300)
	p.Spec.Tolerations = []corev1.Toleration{
		{Key: "node.kubernetes.io/not-ready", Operator: corev1.TolerationOpExists, Effect: corev1.TaintEffectNoExecute, TolerationSeconds: &seconds},
		{Key: "node.kubernetes.io/unreachable", Operator: corev1.TolerationOpExists, Effect: corev1.TaintEffectNoExecute, TolerationSeconds: &seconds},
	}
	return p
}

// ordinary is a pod of a workload in namespace guacamole, no session pod.
func ordinary() *corev1.Pod {
	return &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "web-1", Namespace: "guacamole", Labels: map[string]string{"app": "web"}},
		Spec: corev1.PodSpec{ServiceAccountName: "default", Containers: []corev1.Container{{Name: "web", Image: "nginx:1.27"}}}}
}

func edit(p *corev1.Pod, f func(p *corev1.Pod)) *corev1.Pod {
	q := p.DeepCopy()
	f(q)
	return q
}

func create(user string, p *corev1.Pod) request {
	return request{op: admission.Create, user: user, obj: p}
}

func update(sub, user string, old *corev1.Pod, f func(p *corev1.Pod)) request {
	return request{op: admission.Update, sub: sub, user: user, old: old, obj: edit(old, f)}
}

func container(p *corev1.Pod, name string) *corev1.Container {
	for i := range p.Spec.Containers {
		if p.Spec.Containers[i].Name == name {
			return &p.Spec.Containers[i]
		}
	}
	panic("no container " + name)
}

func volume(p *corev1.Pod, name string) *corev1.Volume {
	for i := range p.Spec.Volumes {
		if p.Spec.Volumes[i].Name == name {
			return &p.Spec.Volumes[i]
		}
	}
	panic("no volume " + name)
}

// volumeKinds is one source of every kind of volume the API knows, empty,
// named by its field.
func volumeKinds() map[string]corev1.VolumeSource {
	out := map[string]corev1.VolumeSource{}
	typ := reflect.TypeOf(corev1.VolumeSource{})
	for i := 0; i < typ.NumField(); i++ {
		f := typ.Field(i)
		var src corev1.VolumeSource
		reflect.ValueOf(&src).Elem().Field(i).Set(reflect.New(f.Type.Elem()))
		out[strings.Split(f.Tag.Get("json"), ",")[0]] = src
	}
	return out
}

// debug is an ephemeral container as kubectl debug --profile=restricted adds it.
func debug(name string) corev1.EphemeralContainer {
	no, yes := false, true
	return corev1.EphemeralContainer{EphemeralContainerCommon: corev1.EphemeralContainerCommon{Name: name, Image: "alpine:3.20",
		SecurityContext: &corev1.SecurityContext{RunAsNonRoot: &yes, AllowPrivilegeEscalation: &no,
			Capabilities: &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}}, SeccompProfile: &corev1.SeccompProfile{Type: "RuntimeDefault"}}}}
}

func addDebug(p *corev1.Pod, f func(e *corev1.EphemeralContainer)) {
	e := debug("debugger")
	f(&e)
	p.Spec.EphemeralContainers = append(p.Spec.EphemeralContainers, e)
}

type row struct {
	name string
	req  request
	want string // the one sentence that refuses the request; empty: admitted
}

// rows is the table of the policy: who creates a pod of the session's shape,
// each single deviation of the shape, the updates of a session pod, its
// ephemeral containers, and pods that are not session pods.
func rows(t *testing.T) []row {
	fixed := stored(t)
	no, yes := false, true
	out := []row{
		{"the fixed shape, created by the access controller, as the API server holds it", create(controller, fixed), ""},
		{"the fixed shape, created by the access controller, before the API server adds its tolerations", create(controller, loaded(t)), ""},
		// The fixed shape by another identity: a pod of a workload is created by its controller's account.
		{"the fixed shape, created by the namespace's default account", create("system:serviceaccount:guacamole:default", fixed), sayCreator},
		{"the fixed shape, created for a Deployment (the ReplicaSet controller)", create("system:serviceaccount:kube-system:replicaset-controller", fixed), sayCreator},
		{"the fixed shape, created for a Job (the Job controller)", create("system:serviceaccount:kube-system:job-controller", fixed), sayCreator},
		{"the fixed shape, created for a StatefulSet", create("system:serviceaccount:kube-system:statefulset-controller", fixed), sayCreator},
		{"the fixed shape, created for a DaemonSet", create("system:serviceaccount:kube-system:daemon-set-controller", fixed), sayCreator},
		{"the fixed shape, created by a cluster administrator", create(admin, fixed), sayCreator},
		{"the fixed shape, created by the syncer of an Organization's virtual cluster", create("system:serviceaccount:gate-acc:vc-vcluster", fixed), sayCreator},
		{"an ordinary pod with the label access.openova.io/session, by an administrator",
			create(admin, edit(ordinary(), func(p *corev1.Pod) { p.Labels["access.openova.io/session"] = "true" })), sayCreator},
		{"an ordinary pod with the label access.openova.io/session and an empty value, by an administrator",
			create(admin, edit(ordinary(), func(p *corev1.Pod) { p.Labels["access.openova.io/session"] = "" })), sayCreator},
		{"an ordinary pod with the label access.openova.io/session-uid alone, by an administrator",
			create(admin, edit(ordinary(), func(p *corev1.Pod) { p.Labels["access.openova.io/session-uid"] = "u" })), sayCreator},
		{"an ordinary pod with the service account access-session, by an administrator",
			create(admin, edit(ordinary(), func(p *corev1.Pod) { p.Spec.ServiceAccountName = "access-session" })), sayCreator},
		{"an ordinary pod, created for a Deployment", create("system:serviceaccount:kube-system:replicaset-controller", ordinary()), ""},
		{"an ordinary pod on the node's network, created for a DaemonSet",
			create("system:serviceaccount:kube-system:daemon-set-controller", edit(ordinary(), func(p *corev1.Pod) { p.Spec.HostNetwork = true })), ""},
		// Each single deviation of the shape, created by the access controller.
		{"the session label false", create(controller, edit(fixed, func(p *corev1.Pod) { p.Labels["access.openova.io/session"] = "false" })), sayOwnLabels},
		{"no session label, the session UID label alone", create(controller, edit(fixed, func(p *corev1.Pod) { delete(p.Labels, "access.openova.io/session") })), sayOwnLabels},
		{"no session UID label", create(controller, edit(fixed, func(p *corev1.Pod) { delete(p.Labels, "access.openova.io/session-uid") })), sayOwnLabels},
		{"an empty session UID", create(controller, edit(fixed, func(p *corev1.Pod) { p.Labels["access.openova.io/session-uid"] = "" })), sayOwnLabels},
		{"another service account", create(controller, edit(fixed, func(p *corev1.Pod) { p.Spec.ServiceAccountName = "default" })), sayAccount},
		{"the service account's token mounted", create(controller, edit(fixed, func(p *corev1.Pod) { p.Spec.AutomountServiceAccountToken = &yes })), sayAccount},
		{"the token's mount left to the account", create(controller, edit(fixed, func(p *corev1.Pod) { p.Spec.AutomountServiceAccountToken = nil })), sayAccount},
		{"hostNetwork", create(controller, edit(fixed, func(p *corev1.Pod) { p.Spec.HostNetwork = true })), sayHost},
		{"hostPID", create(controller, edit(fixed, func(p *corev1.Pod) { p.Spec.HostPID = true })), sayHost},
		{"hostIPC", create(controller, edit(fixed, func(p *corev1.Pod) { p.Spec.HostIPC = true })), sayHost},
		{"one process namespace for the containers", create(controller, edit(fixed, func(p *corev1.Pod) { p.Spec.ShareProcessNamespace = &yes })), sayHost},
		{"an added container (the agent's image)", create(controller, edit(fixed, func(p *corev1.Pod) {
			c := container(p, "agent").DeepCopy()
			c.Name, c.VolumeMounts = "shell", nil
			p.Spec.Containers = append(p.Spec.Containers, *c)
		})), sayContainers},
		{"an added init container (the agent's image)", create(controller, edit(fixed, func(p *corev1.Pod) {
			c := container(p, "agent").DeepCopy()
			c.Name, c.Ports, c.VolumeMounts = "init", nil, nil
			p.Spec.InitContainers = []corev1.Container{*c}
		})), sayContainers},
		{"guacd renamed shell (the agent's image)", create(controller, edit(fixed, func(p *corev1.Pod) {
			c := container(p, "guacd")
			c.Name, c.Image = "shell", agentImage
		})), sayContainers},
		{"the agent replaced by a container tool of the tool's image that mounts nothing", create(controller, edit(fixed, func(p *corev1.Pod) {
			c := container(p, "agent")
			c.Name, c.Image, c.VolumeMounts = "tool", psqlImage, nil
		})), sayContainers},
		{"guacd by another image", create(controller, edit(fixed, func(p *corev1.Pod) { container(p, "guacd").Image = "ghcr.io/openova-io/openova/guacd:1.6.0" })), sayImages},
		{"the agent by another digest of its repository", create(controller, edit(fixed, func(p *corev1.Pod) {
			container(p, "agent").Image = "ghcr.io/openova-io/openova/access-session-agent@sha256:" + strings.Repeat("3", 64)
		})), sayImages},
		{"guacd by the agent's image", create(controller, edit(fixed, func(p *corev1.Pod) { container(p, "guacd").Image = agentImage })), sayImages},
		{"the agent from another registry", create(controller, edit(fixed, func(p *corev1.Pod) {
			container(p, "agent").Image = "registry.example.org/openova-io/openova/access-session-agent@" + agentSHA
		})), sayImages},
		{"a privileged container", create(controller, edit(fixed, func(p *corev1.Pod) {
			s := container(p, "guacd").SecurityContext
			s.Privileged, s.AllowPrivilegeEscalation = &yes, nil // the API refuses privileged beside allowPrivilegeEscalation false
		})), sayHardened},
		{"a container that may gain privileges", create(controller, edit(fixed, func(p *corev1.Pod) {
			container(p, "agent").SecurityContext.AllowPrivilegeEscalation = &yes
		})), sayHardened},
		{"a container with a writable root file system", create(controller, edit(fixed, func(p *corev1.Pod) {
			container(p, "guacd").SecurityContext.ReadOnlyRootFilesystem = &no
		})), sayHardened},
		{"a capability added", create(controller, edit(fixed, func(p *corev1.Pod) {
			container(p, "agent").SecurityContext.Capabilities.Add = []corev1.Capability{"NET_RAW"}
		})), sayCaps},
		{"not all capabilities dropped", create(controller, edit(fixed, func(p *corev1.Pod) {
			container(p, "guacd").SecurityContext.Capabilities.Drop = []corev1.Capability{"NET_RAW"}
		})), sayCaps},
		{"creds by another driver", create(controller, edit(fixed, func(p *corev1.Pod) { volume(p, "creds").CSI.Driver = "other.csi.example.org" })), sayVolumes},
		{"creds with another session's mount class", create(controller, edit(fixed, func(p *corev1.Pod) {
			volume(p, "creds").CSI.VolumeAttributes["secretProviderClass"] = "access-00000000-0000-0000-0000-000000000000"
		})), sayVolumes},
		{"the guacd container mounts creds", create(controller, edit(fixed, func(p *corev1.Pod) {
			c := container(p, "guacd")
			c.VolumeMounts = append(c.VolumeMounts, corev1.VolumeMount{Name: "creds", MountPath: "/creds", ReadOnly: true})
		})), sayCredsMount},
		{"a node name", create(controller, edit(fixed, func(p *corev1.Pod) { p.Spec.NodeName = "node-1" })), sayNode},
		{"a node selector", create(controller, edit(fixed, func(p *corev1.Pod) { p.Spec.NodeSelector = map[string]string{"kubernetes.io/hostname": "node-1"} })), sayNode},
		{"a node affinity", create(controller, edit(fixed, func(p *corev1.Pod) {
			p.Spec.Affinity = &corev1.Affinity{NodeAffinity: &corev1.NodeAffinity{RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{
				NodeSelectorTerms: []corev1.NodeSelectorTerm{{MatchExpressions: []corev1.NodeSelectorRequirement{{Key: "kubernetes.io/hostname", Operator: "In", Values: []string{"node-1"}}}}}}}}
		})), sayNode},
		{"a toleration of the control plane", create(controller, edit(fixed, func(p *corev1.Pod) {
			p.Spec.Tolerations = append(p.Spec.Tolerations, corev1.Toleration{Key: "node-role.kubernetes.io/control-plane", Operator: corev1.TolerationOpExists, Effect: corev1.TaintEffectNoSchedule})
		})), sayTolerates},
		{"a toleration of the control plane for execution", create(controller, edit(fixed, func(p *corev1.Pod) {
			p.Spec.Tolerations = append(p.Spec.Tolerations, corev1.Toleration{Key: "node-role.kubernetes.io/control-plane", Operator: corev1.TolerationOpExists, Effect: corev1.TaintEffectNoExecute})
		})), sayTolerates},
		{"a toleration of every taint", create(controller, edit(fixed, func(p *corev1.Pod) {
			p.Spec.Tolerations = append(p.Spec.Tolerations, corev1.Toleration{Operator: corev1.TolerationOpExists})
		})), sayTolerates},
		{"the not-ready toleration for scheduling", create(controller, edit(fixed, func(p *corev1.Pod) {
			p.Spec.Tolerations[0].Effect = corev1.TaintEffectNoSchedule
		})), sayTolerates},
		{"the not-ready toleration by value", create(controller, edit(fixed, func(p *corev1.Pod) {
			p.Spec.Tolerations[0].Operator, p.Spec.Tolerations[0].Value = corev1.TolerationOpEqual, "x"
		})), sayTolerates},
	}
	// A session of kind database (ACC-132): the four containers, by the label
	// access.openova.io/kind database alone; db-proxy holds the credentials.
	db := storedDatabase(t)
	out = append(out,
		row{"the database shape, created by the access controller, as the API server holds it", create(controller, db), ""},
		row{"the database shape, created by the access controller, before the API server adds its tolerations", create(controller, loadedDatabase(t)), ""},
		row{"the database shape, created by a cluster administrator", create(admin, db), sayCreator},
		row{"the database shape labelled kind pod, db-proxy mounting nothing", create(controller, edit(db, func(p *corev1.Pod) {
			p.Labels["access.openova.io/kind"] = "pod"
			container(p, "db-proxy").VolumeMounts = nil
		})), sayContainers},
		row{"the database shape without the kind label, db-proxy mounting nothing", create(controller, edit(db, func(p *corev1.Pod) {
			delete(p.Labels, "access.openova.io/kind")
			container(p, "db-proxy").VolumeMounts = nil
		})), sayContainers},
		row{"the fixed shape labelled kind database", create(controller, edit(fixed, func(p *corev1.Pod) { p.Labels["access.openova.io/kind"] = "database" })), sayContainers},
		row{"the database shape without db-proxy", create(controller, edit(db, func(p *corev1.Pod) {
			p.Spec.Containers = slices.DeleteFunc(p.Spec.Containers, func(c corev1.Container) bool { return c.Name == "db-proxy" })
		})), sayContainers},
		row{"the database shape with the tool renamed shell (the agent's image)", create(controller, edit(db, func(p *corev1.Pod) {
			c := container(p, "tool")
			c.Name, c.Image = "shell", agentImage
		})), sayContainers},
		row{"a fifth container in the database shape (the agent's image)", create(controller, edit(db, func(p *corev1.Pod) {
			c := container(p, "tool").DeepCopy()
			c.Name, c.Image = "tool2", agentImage
			p.Spec.Containers = append(p.Spec.Containers, *c)
		})), sayContainers},
		row{"db-proxy by the agent's image", create(controller, edit(db, func(p *corev1.Pod) { container(p, "db-proxy").Image = agentImage })), sayImages},
		row{"the tool by db-proxy's image", create(controller, edit(db, func(p *corev1.Pod) { container(p, "tool").Image = dbProxyImage })), sayImages},
		row{"the tool by another digest of its repository", create(controller, edit(db, func(p *corev1.Pod) {
			container(p, "tool").Image = "ghcr.io/openova-io/openova/access-tool-psql@sha256:" + strings.Repeat("6", 64)
		})), sayImages},
		row{"the agent by the tool's image", create(controller, edit(db, func(p *corev1.Pod) { container(p, "agent").Image = psqlImage })), sayImages},
		// The graphical client of a database (ACC-213): the same four containers,
		// the tool by the desktop client's image, no credentials in the tool.
		row{"the database shape whose tool is the desktop client, created by the access controller", create(controller, storedDesktop(t)), ""},
		row{"db-proxy by the desktop client's image", create(controller, edit(storedDesktop(t), func(p *corev1.Pod) { container(p, "db-proxy").Image = desktopImage })), sayImages},
		row{"the agent by the desktop client's image", create(controller, edit(storedDesktop(t), func(p *corev1.Pod) { container(p, "agent").Image = desktopImage })), sayImages},
		row{"guacd by the desktop client's image", create(controller, edit(storedDesktop(t), func(p *corev1.Pod) { container(p, "guacd").Image = desktopImage })), sayImages},
		row{"the desktop client mounts creds", create(controller, edit(storedDesktop(t), func(p *corev1.Pod) {
			c := container(p, "tool")
			c.VolumeMounts = append(c.VolumeMounts, corev1.VolumeMount{Name: "creds", MountPath: "/creds", ReadOnly: true})
		})), sayCredsMount},
		row{"the tool mounts creds", create(controller, edit(db, func(p *corev1.Pod) {
			c := container(p, "tool")
			c.VolumeMounts = append(c.VolumeMounts, corev1.VolumeMount{Name: "creds", MountPath: "/creds", ReadOnly: true})
		})), sayCredsMount},
		row{"guacd mounts creds in the database shape", create(controller, edit(db, func(p *corev1.Pod) {
			c := container(p, "guacd")
			c.VolumeMounts = append(c.VolumeMounts, corev1.VolumeMount{Name: "creds", MountPath: "/creds", ReadOnly: true})
		})), sayCredsMount},
		row{"db-proxy that may gain privileges", create(controller, edit(db, func(p *corev1.Pod) {
			container(p, "db-proxy").SecurityContext.AllowPrivilegeEscalation = &yes
		})), sayHardened},
		row{"the tool adds a capability", create(controller, edit(db, func(p *corev1.Pod) {
			container(p, "tool").SecurityContext.Capabilities.Add = []corev1.Capability{"NET_RAW"}
		})), sayCaps},
		row{"the tool's image changed on a running database pod", update("", admin, db, func(p *corev1.Pod) { container(p, "tool").Image = agentImage }), sayRunning},
	)
	// A session of kind web (ACC-211): the three containers, by the label
	// access.openova.io/kind web alone; the browser mounts no credential.
	wb := storedWeb(t)
	out = append(out,
		row{"the web shape, created by the access controller, as the API server holds it", create(controller, wb), ""},
		row{"the web shape, created by the access controller, before the API server adds its tolerations", create(controller, loadedWeb(t)), ""},
		row{"the web shape, created by a cluster administrator", create(admin, wb), sayCreator},
		row{"the web shape labelled kind pod", create(controller, edit(wb, func(p *corev1.Pod) { p.Labels["access.openova.io/kind"] = "pod" })), sayContainers},
		row{"the web shape labelled kind database", create(controller, edit(wb, func(p *corev1.Pod) { p.Labels["access.openova.io/kind"] = "database" })), sayContainers},
		row{"the web shape without the kind label", create(controller, edit(wb, func(p *corev1.Pod) { delete(p.Labels, "access.openova.io/kind") })), sayContainers},
		row{"the fixed shape labelled kind web", create(controller, edit(fixed, func(p *corev1.Pod) { p.Labels["access.openova.io/kind"] = "web" })), sayContainers},
		row{"the database shape labelled kind web, db-proxy mounting nothing", create(controller, edit(db, func(p *corev1.Pod) {
			p.Labels["access.openova.io/kind"] = "web"
			container(p, "db-proxy").VolumeMounts = nil
		})), sayContainers},
		row{"the web shape with the browser renamed shell (the agent's image)", create(controller, edit(wb, func(p *corev1.Pod) {
			c := container(p, "browser")
			c.Name, c.Image = "shell", agentImage
		})), sayContainers},
		row{"a fourth container in the web shape (the agent's image)", create(controller, edit(wb, func(p *corev1.Pod) {
			c := container(p, "browser").DeepCopy()
			c.Name, c.Image = "browser2", agentImage
			p.Spec.Containers = append(p.Spec.Containers, *c)
		})), sayContainers},
		row{"the browser by the agent's image", create(controller, edit(wb, func(p *corev1.Pod) { container(p, "browser").Image = agentImage })), sayImages},
		row{"the browser by the tool's image", create(controller, edit(wb, func(p *corev1.Pod) { container(p, "browser").Image = psqlImage })), sayImages},
		row{"the browser by another digest of its repository", create(controller, edit(wb, func(p *corev1.Pod) {
			container(p, "browser").Image = "ghcr.io/openova-io/openova/access-browser@sha256:" + strings.Repeat("8", 64)
		})), sayImages},
		row{"the agent by the browser's image", create(controller, edit(wb, func(p *corev1.Pod) { container(p, "agent").Image = browserImage })), sayImages},
		// The browser mounts tmp at /tmp and nothing else (ACC-211): a page it
		// renders reads no recording and no configuration. The browser that
		// mounts creds is refused twice (TestBrowserMountingCreds).
		row{"the browser mounts rec", create(controller, edit(wb, func(p *corev1.Pod) {
			c := container(p, "browser")
			c.VolumeMounts = append(c.VolumeMounts, corev1.VolumeMount{Name: "rec", MountPath: "/rec", ReadOnly: true})
		})), sayBrowserTmp},
		row{"the browser mounts config", create(controller, edit(wb, func(p *corev1.Pod) {
			c := container(p, "browser")
			c.VolumeMounts = append(c.VolumeMounts, corev1.VolumeMount{Name: "config", MountPath: "/etc/access", ReadOnly: true})
		})), sayBrowserTmp},
		row{"the browser mounts config at /tmp in place of tmp", create(controller, edit(wb, func(p *corev1.Pod) {
			container(p, "browser").VolumeMounts[0].Name = "config"
		})), sayBrowserTmp},
		row{"the browser mounts tmp at /home", create(controller, edit(wb, func(p *corev1.Pod) {
			container(p, "browser").VolumeMounts[0].MountPath = "/home"
		})), sayBrowserTmp},
		row{"the browser that may gain privileges", create(controller, edit(wb, func(p *corev1.Pod) {
			container(p, "browser").SecurityContext.AllowPrivilegeEscalation = &yes
		})), sayHardened},
		row{"the browser writes its root file system", create(controller, edit(wb, func(p *corev1.Pod) {
			container(p, "browser").SecurityContext.ReadOnlyRootFilesystem = &no
		})), sayHardened},
		row{"the browser adds a capability", create(controller, edit(wb, func(p *corev1.Pod) {
			container(p, "browser").SecurityContext.Capabilities.Add = []corev1.Capability{"SYS_ADMIN"}
		})), sayCaps},
		row{"the browser's image changed on a running web pod", update("", admin, wb, func(p *corev1.Pod) { container(p, "browser").Image = agentImage }), sayRunning},
	)
	// A web target with a sign-in (ACC-212): the agent also mounts tmp
	// read-only at /run/browser, where the launcher of the browser container
	// offers its one socket; that container still mounts tmp at /tmp alone.
	si := signedIn(wb)
	out = append(out,
		row{"the web shape with a sign-in, the agent mounting tmp at /run/browser", create(controller, si), ""},
		row{"the launcher's container of a sign-in mounts tmp at /run/browser in place of /tmp", create(controller, edit(si, func(p *corev1.Pod) {
			container(p, "browser").VolumeMounts[0].MountPath = "/run/browser"
		})), sayBrowserTmp},
		row{"the launcher's container of a sign-in also mounts tmp at /run/browser", create(controller, edit(si, func(p *corev1.Pod) {
			c := container(p, "browser")
			c.VolumeMounts = append(c.VolumeMounts, corev1.VolumeMount{Name: "tmp", MountPath: "/run/browser", ReadOnly: true})
		})), sayBrowserTmp},
	)
	for _, src := range []string{"serviceAccountToken", "secret", "configMap", "clusterTrustBundle"} {
		proj := map[string]corev1.VolumeProjection{
			"serviceAccountToken": {ServiceAccountToken: &corev1.ServiceAccountTokenProjection{Path: "token"}},
			"secret":              {Secret: &corev1.SecretProjection{LocalObjectReference: corev1.LocalObjectReference{Name: "s"}}},
			"configMap":           {ConfigMap: &corev1.ConfigMapProjection{LocalObjectReference: corev1.LocalObjectReference{Name: "c"}}},
			"clusterTrustBundle":  {ClusterTrustBundle: &corev1.ClusterTrustBundleProjection{Path: "b"}},
		}[src]
		out = append(out, row{"config also projects a " + src, create(controller, edit(fixed, func(p *corev1.Pod) {
			v := volume(p, "config")
			v.Projected.Sources = append(v.Projected.Sources, proj)
		})), sayVolumes})
	}
	kinds := volumeKinds()
	names := make([]string, 0, len(kinds))
	for k := range kinds {
		names = append(names, k)
	}
	sort.Strings(names)
	for _, k := range names {
		src := kinds[k]
		out = append(out, row{"an added volume of kind " + k, create(controller, edit(fixed, func(p *corev1.Pod) {
			p.Spec.Volumes = append(p.Spec.Volumes, corev1.Volume{Name: "extra", VolumeSource: src})
		})), sayVolumes})
		if k != "emptyDir" {
			out = append(out, row{"rec as a volume of kind " + k, create(controller, edit(fixed, func(p *corev1.Pod) {
				volume(p, "rec").VolumeSource = src
			})), sayVolumes})
		}
	}
	running := fixed
	out = append(out,
		// Updates of a running session pod, through every path, by every identity.
		row{"the session label removed by an administrator", update("", admin, running, func(p *corev1.Pod) { delete(p.Labels, "access.openova.io/session") }), sayLabels},
		row{"the session label removed by the access controller", update("", controller, running, func(p *corev1.Pod) { delete(p.Labels, "access.openova.io/session") }), sayLabels},
		row{"the session label set to false", update("", admin, running, func(p *corev1.Pod) { p.Labels["access.openova.io/session"] = "false" }), sayLabels},
		row{"the session UID label changed", update("", admin, running, func(p *corev1.Pod) { p.Labels["access.openova.io/session-uid"] = "other" }), sayLabels},
		row{"the session UID label removed", update("", admin, running, func(p *corev1.Pod) { delete(p.Labels, "access.openova.io/session-uid") }), sayLabels},
		row{"the session label removed through the status", update("status", "system:node:node-1", running, func(p *corev1.Pod) { delete(p.Labels, "access.openova.io/session") }), sayLabels},
		row{"the session label removed through the ephemeral containers", update("ephemeralcontainers", admin, running, func(p *corev1.Pod) { delete(p.Labels, "access.openova.io/session") }), sayLabels},
		row{"the session label removed through a resize", update("resize", admin, running, func(p *corev1.Pod) { delete(p.Labels, "access.openova.io/session") }), sayLabels},
		row{"the session label added to an ordinary pod", update("", admin, ordinary(), func(p *corev1.Pod) { p.Labels["access.openova.io/session"] = "true" }), sayLabels},
		row{"the session label with an empty value added to an ordinary pod", update("", admin, ordinary(), func(p *corev1.Pod) { p.Labels["access.openova.io/session"] = "" }), sayLabels},
		row{"guacd's image changed on a session pod", update("", admin, running, func(p *corev1.Pod) { container(p, "guacd").Image = "alpine:3.20" }), sayRunning},
		row{"a toleration added to a session pod", update("", admin, running, func(p *corev1.Pod) {
			p.Spec.Tolerations = append(p.Spec.Tolerations, corev1.Toleration{Key: "x", Operator: corev1.TolerationOpExists})
		}), sayRunning},
		row{"the kubelet writes a session pod's status", update("status", "system:node:node-1", running, func(p *corev1.Pod) { p.Status.Phase = corev1.PodRunning }), ""},
		row{"another label added to a session pod", update("", admin, running, func(p *corev1.Pod) { p.Labels["team"] = "x" }), ""},
		row{"an ordinary pod's image changed", update("", admin, ordinary(), func(p *corev1.Pod) { p.Spec.Containers[0].Image = "nginx:1.28" }), ""},
		// Ephemeral containers. The plan wants one without a mount admitted:
		// check ACC-G05 dials from it, in the pod's network and nothing else.
		row{"a debug container without a mount, as kubectl debug --profile=restricted adds it",
			update("ephemeralcontainers", admin, running, func(p *corev1.Pod) { addDebug(p, func(*corev1.EphemeralContainer) {}) }), ""},
		row{"a debug container that mounts creds", update("ephemeralcontainers", admin, running, func(p *corev1.Pod) {
			addDebug(p, func(e *corev1.EphemeralContainer) {
				e.VolumeMounts = []corev1.VolumeMount{{Name: "creds", MountPath: "/creds", ReadOnly: true}}
			})
		}), sayEphMount},
		row{"a debug container that mounts tmp", update("ephemeralcontainers", admin, running, func(p *corev1.Pod) {
			addDebug(p, func(e *corev1.EphemeralContainer) {
				e.VolumeMounts = []corev1.VolumeMount{{Name: "tmp", MountPath: "/x"}}
			})
		}), sayEphMount},
		row{"a debug container that joins the agent's processes", update("ephemeralcontainers", admin, running, func(p *corev1.Pod) {
			addDebug(p, func(e *corev1.EphemeralContainer) { e.TargetContainerName = "agent" })
		}), sayEphTarget},
		row{"a privileged debug container", update("ephemeralcontainers", admin, running, func(p *corev1.Pod) {
			addDebug(p, func(e *corev1.EphemeralContainer) {
				e.SecurityContext.Privileged, e.SecurityContext.AllowPrivilegeEscalation = &yes, nil
			})
		}), sayEphPriv},
		row{"a debug container that adds SYS_PTRACE, as kubectl debug --profile=general adds it", update("ephemeralcontainers", admin, running, func(p *corev1.Pod) {
			addDebug(p, func(e *corev1.EphemeralContainer) {
				e.SecurityContext.Capabilities.Add = []corev1.Capability{"SYS_PTRACE"}
			})
		}), sayEphPriv},
		row{"a debug container with a mount on an ordinary pod", update("ephemeralcontainers", admin, ordinary(), func(p *corev1.Pod) {
			p.Spec.Volumes = []corev1.Volume{{Name: "v", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}}}
			addDebug(p, func(e *corev1.EphemeralContainer) {
				e.VolumeMounts = []corev1.VolumeMount{{Name: "v", MountPath: "/v"}}
			})
		}), ""},
	)
	return out
}

func checkRows(t *testing.T, c compiled, table []row) {
	t.Helper()
	if len(c.errs) > 0 {
		t.Fatalf("the rendered policy does not compile:\n  %s", strings.Join(c.errs, "\n  "))
	}
	for _, r := range table {
		got, err := refusals(t, c, r.req)
		want := []string{}
		if r.want != "" {
			want = []string{r.want}
		}
		switch {
		case err != nil:
			t.Errorf("%s: %v", r.name, err)
		case !reflect.DeepEqual(append([]string{}, got...), want):
			t.Errorf("%s: refused by %q, want %q", r.name, got, want)
		}
	}
}

// TestSessionPodsEvaluates: every row of the table, with and without strict
// cost enforcement (a feature gate of the API server).
func TestSessionPodsEvaluates(t *testing.T) {
	pol, bind := render(t)
	for _, strict := range []bool{false, true} {
		t.Run(fmt.Sprintf("strictCost=%t", strict), func(t *testing.T) { checkRows(t, compile(pol, strict), rows(t)) })
	}
	if got := len(pol.Spec.Validations); got != len(sentences) {
		t.Fatalf("%d validations, want %d", got, len(sentences))
	}
	for i, v := range pol.Spec.Validations {
		if v.Message != sentences[i] {
			t.Errorf("validation %d says %q, want %q", i+1, v.Message, sentences[i])
		}
	}
	if pol.Spec.FailurePolicy == nil || *pol.Spec.FailurePolicy != admissionregistrationv1.Fail {
		t.Errorf("the failure policy is %v, want Fail", pol.Spec.FailurePolicy)
	}
	if pol.Spec.ParamKind != nil || bind.Spec.ParamRef != nil {
		t.Errorf("the policy or its binding reads a parameter (paramKind %v, paramRef %v); its absence would block every pod", pol.Spec.ParamKind, bind.Spec.ParamRef)
	}
	if bind.Spec.PolicyName != policyName || !reflect.DeepEqual(bind.Spec.ValidationActions, []admissionregistrationv1.ValidationAction{admissionregistrationv1.Deny}) ||
		bind.Spec.MatchResources != nil {
		t.Errorf("the binding is %+v, want policy %s, Deny alone, no narrower match", bind.Spec, policyName)
	}
}

// TestBrowserMountingCreds: the browser of a pod of kind web that mounts the
// credential volume is refused by both rules, the one of creds and the one of
// the browser's mounts (ACC-211); so is the launcher's container of a sign-in,
// whose credential the agent alone mounts (ACC-212).
func TestBrowserMountingCreds(t *testing.T) {
	pol, _ := render(t)
	for name, wb := range map[string]*corev1.Pod{"the browser": storedWeb(t), "the launcher's container of a sign-in": signedIn(storedWeb(t))} {
		req := create(controller, edit(wb, func(p *corev1.Pod) {
			c := container(p, "browser")
			c.VolumeMounts = append(c.VolumeMounts, corev1.VolumeMount{Name: "creds", MountPath: "/creds", ReadOnly: true})
		}))
		got, err := refusals(t, compile(pol, true), req)
		if want := []string{sayCredsMount, sayBrowserTmp}; err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("%s mounting creds is refused by %q (%v), want %q", name, got, err, want)
		}
	}
}

// signedIn is the web shape of a target with a sign-in (ACC-212): the agent
// also mounts tmp read-only at /run/browser. TestWebSignInPodShape in the
// access controller holds the pod it builds to this shape; the browser's
// arguments differ too, and the policy reads none.
func signedIn(wb *corev1.Pod) *corev1.Pod {
	return edit(wb, func(p *corev1.Pod) {
		c := container(p, "agent")
		c.VolumeMounts = append(c.VolumeMounts, corev1.VolumeMount{Name: "tmp", MountPath: "/run/browser", ReadOnly: true})
	})
}

// TestSessionPodsMatches: the API server's matcher sends to the policy every
// request that creates or changes a pod, through each subresource that takes
// a pod, in every namespace; not a delete, a binding or an eviction (whose
// object is no pod) and not a workload (its pods are).
func TestSessionPodsMatches(t *testing.T) {
	pol, _ := render(t)
	m := generic.NewPolicyMatcher(matching.NewMatcher(nil, nil))
	acc := validating.NewValidatingAdmissionPolicyAccessor(pol)
	pod := stored(t)
	for _, c := range []struct {
		name  string
		op    admission.Operation
		gvr   schema.GroupVersionResource
		sub   string
		ns    string
		match bool
	}{
		{"create a pod", admission.Create, gvrPod, "", "guacamole", true},
		{"create a pod in an Organization's namespace", admission.Create, gvrPod, "", "acme", true},
		{"update a pod", admission.Update, gvrPod, "", "guacamole", true},
		{"update a pod's status", admission.Update, gvrPod, "status", "guacamole", true},
		{"add an ephemeral container", admission.Update, gvrPod, "ephemeralcontainers", "guacamole", true},
		{"resize a pod", admission.Update, gvrPod, "resize", "guacamole", true},
		{"delete a pod", admission.Delete, gvrPod, "", "guacamole", false},
		{"bind a pod to a node", admission.Create, gvrPod, "binding", "guacamole", false},
		{"evict a pod", admission.Create, gvrPod, "eviction", "guacamole", false},
		{"create a Deployment", admission.Create, appsv1.SchemeGroupVersion.WithResource("deployments"), "", "guacamole", false},
	} {
		attr := admission.NewAttributesRecord(toUnstructured(t, pod), nil, gvkPod, c.ns, pod.Name, c.gvr, c.sub, c.op, nil, false, &user.DefaultInfo{Name: admin})
		got, _, _, err := m.DefinitionMatches(attr, objInterfaces, acc)
		if err != nil || got != c.match {
			t.Errorf("%s: matched %t (%v), want %t", c.name, got, err, c.match)
		}
	}
}

// TestSessionPodsImages: the images are literals of the render, the ones
// ACCESS_IMAGE_GUACD, ACCESS_IMAGE_AGENT, ACCESS_IMAGE_DB_PROXY,
// ACCESS_IMAGE_TOOL_PSQL, ACCESS_IMAGE_BROWSER and ACCESS_IMAGE_TOOL_DB_DESKTOP
// of the controller name, moved by global.imageRegistry; with a digest unset no
// pod of the controller that runs that image passes.
func TestSessionPodsImages(t *testing.T) {
	const reg = "registry.t1.omani.works/openova-io/openova/"
	pol, _ := render(t, "--set", "global.imageRegistry=registry.t1.omani.works")
	moved := edit(stored(t), func(p *corev1.Pod) {
		container(p, "guacd").Image = reg + "guacd@" + guacdSHA
		container(p, "agent").Image = reg + "access-session-agent@" + agentSHA
	})
	movedDB := edit(storedDatabase(t), func(p *corev1.Pod) {
		container(p, "guacd").Image = reg + "guacd@" + guacdSHA
		container(p, "agent").Image = reg + "access-session-agent@" + agentSHA
		container(p, "db-proxy").Image = reg + "access-db-proxy@" + dbProxySHA
		container(p, "tool").Image = reg + "access-tool-psql@" + psqlSHA
	})
	movedWeb := edit(storedWeb(t), func(p *corev1.Pod) {
		container(p, "guacd").Image = reg + "guacd@" + guacdSHA
		container(p, "agent").Image = reg + "access-session-agent@" + agentSHA
		container(p, "browser").Image = reg + "access-browser@" + browserSHA
	})
	checkRows(t, compile(pol, true), []row{
		{"the web images of the Sovereign's registry", create(controller, movedWeb), ""},
		{"the web shape with the browser of ghcr.io after the registry moved", create(controller, edit(movedWeb, func(p *corev1.Pod) {
			container(p, "browser").Image = browserImage
		})), sayImages},
		{"the images of the Sovereign's registry", create(controller, moved), ""},
		{"the images of ghcr.io after the registry moved", create(controller, stored(t)), sayImages},
		{"the database images of the Sovereign's registry", create(controller, movedDB), ""},
		{"the database shape with db-proxy of ghcr.io after the registry moved", create(controller, edit(movedDB, func(p *corev1.Pod) {
			container(p, "db-proxy").Image = dbProxyImage
		})), sayImages},
		{"the database shape with the tool of ghcr.io after the registry moved", create(controller, edit(movedDB, func(p *corev1.Pod) {
			container(p, "tool").Image = psqlImage
		})), sayImages},
		{"the desktop client of the Sovereign's registry", create(controller, edit(movedDB, func(p *corev1.Pod) {
			container(p, "tool").Image = reg + "access-tool-db-desktop@" + desktopSHA
		})), ""},
		{"the desktop client of ghcr.io after the registry moved", create(controller, edit(movedDB, func(p *corev1.Pod) {
			container(p, "tool").Image = desktopImage
		})), sayImages},
	})
	pol, _ = render(t, "--set", "access.session.images.toolDbDesktop.digest=")
	checkRows(t, compile(pol, true), []row{
		{"the desktop client while its digest is unset", create(controller, storedDesktop(t)), sayImages},
		{"the desktop client by the empty-digest reference while its digest is unset", create(controller, edit(storedDesktop(t), func(p *corev1.Pod) {
			container(p, "tool").Image = "ghcr.io/openova-io/openova/access-tool-db-desktop@"
		})), sayImages},
		{"the database shape while the desktop client's digest is unset", create(controller, storedDatabase(t)), ""},
	})
	pol, _ = render(t, "--set", "access.session.images.agent.digest=")
	checkRows(t, compile(pol, true), []row{{"the fixed shape while the agent's digest is unset", create(controller, stored(t)), sayImages}})
	for _, c := range []struct{ name, set string }{
		{"db-proxy's", "access.session.images.dbProxy.digest="},
		{"the tool's", "access.session.images.toolPsql.digest="},
	} {
		pol, _ = render(t, "--set", c.set)
		checkRows(t, compile(pol, true), []row{
			{"the database shape while " + c.name + " digest is unset", create(controller, storedDatabase(t)), sayImages},
			{"the fixed shape while " + c.name + " digest is unset", create(controller, stored(t)), ""},
			{"the web shape while " + c.name + " digest is unset", create(controller, storedWeb(t)), ""},
		})
	}
	pol, _ = render(t, "--set", "access.session.images.browser.digest=")
	checkRows(t, compile(pol, true), []row{
		{"the web shape while the browser's digest is unset", create(controller, storedWeb(t)), sayImages},
		{"the fixed shape while the browser's digest is unset", create(controller, stored(t)), ""},
		{"the database shape while the browser's digest is unset", create(controller, storedDatabase(t)), ""},
	})
}

// TestEveryRuleHasARow drops each validation in turn: a row of the table must
// then be admitted that the policy refuses, so every rule is needed by a row.
func TestEveryRuleHasARow(t *testing.T) {
	pol, _ := render(t)
	table := rows(t)
	for i := range pol.Spec.Validations {
		mutant := pol.DeepCopy()
		mutant.Spec.Validations = append(mutant.Spec.Validations[:i:i], mutant.Spec.Validations[i+1:]...)
		c := compile(mutant, true)
		red := 0
		for _, r := range table {
			got, err := refusals(t, c, r.req)
			if err != nil || (r.want == "") != (len(got) == 0) || (r.want != "" && got[0] != r.want) {
				red++
			}
		}
		if red == 0 {
			t.Errorf("without the rule %q every row is as before: no row needs it", pol.Spec.Validations[i].Message)
		}
	}
}

// TestSessionPodsCombinations: the two rules of more than two inputs, every
// combination, each cell with the sentences that refuse it (none: admitted).
// Who creates (the creator, which session labels the pod carries, its
// account): the controller's pod passes only with both labels and the account
// access-session; another creator's only with neither label nor that account.
// The label lock (the labels before and after an update, by either creator):
// refused exactly when a label comes, goes or changes its value.
func TestSessionPodsCombinations(t *testing.T) {
	pol, _ := render(t)
	c := compile(pol, true)
	if len(c.errs) > 0 {
		t.Fatalf("the rendered policy does not compile: %v", c.errs)
	}
	sets := []string{"none", "session", "uid", "both", "both, session false"}
	with := func(p *corev1.Pod, set string) *corev1.Pod {
		return edit(p, func(q *corev1.Pod) {
			uid := q.Labels["access.openova.io/session-uid"]
			delete(q.Labels, "access.openova.io/session")
			delete(q.Labels, "access.openova.io/session-uid")
			if set == "session" || strings.HasPrefix(set, "both") {
				q.Labels["access.openova.io/session"] = map[bool]string{true: "false", false: "true"}[set == "both, session false"]
			}
			if set == "uid" || strings.HasPrefix(set, "both") {
				q.Labels["access.openova.io/session-uid"] = uid
			}
		})
	}
	cells := 0
	check := func(name string, r request, want []string) {
		cells++
		got, err := refusals(t, c, r)
		if err != nil || !reflect.DeepEqual(append([]string{}, got...), want) {
			t.Errorf("%s: refused by %q (%v), want %q", name, got, err, want)
		}
	}
	for _, who := range []string{controller, admin} {
		for _, set := range sets {
			for _, account := range []string{"access-session", "default"} {
				p := with(stored(t), set)
				p.Spec.ServiceAccountName = account
				want := []string{}
				switch {
				case who == controller:
					if set != "both" {
						want = append(want, sayOwnLabels)
					}
					if account != "access-session" {
						want = append(want, sayAccount)
					}
					sort.Strings(want)
				case set != "none" || account == "access-session":
					want = []string{sayCreator}
				}
				check(fmt.Sprintf("create by %s, labels %s, account %s", who, set, account), create(who, p), want)
			}
		}
		for _, before := range sets {
			for _, after := range sets {
				want := []string{}
				if before != after {
					want = []string{sayLabels}
				}
				old := with(stored(t), before)
				check(fmt.Sprintf("update by %s, labels %s to %s", who, before, after), request{op: admission.Update, user: who, old: old, obj: with(old, after)}, want)
			}
		}
	}
	if cells != 2*(len(sets)*2+len(sets)*len(sets)) {
		t.Fatalf("%d cells", cells)
	}
}
