package main

// The chart tests render chart/ with helm and hold the rendered objects to
// what this program and its Jobs rely on: the environment loadConfig reads,
// the ports main serves, the service accounts the Job pods name, the API calls
// the reconciler makes, and the landing rule, whose CEL is evaluated here over
// a table of Workspaces. CHART_TOOLS_REQUIRED makes a missing helm a failure;
// CI sets it.

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/google/cel-go/cel"
	admissionv1 "k8s.io/api/admissionregistration/v1"
	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/yaml"

	"github.com/openova-io/openova/products/vm-migration/internal/controller/migration"
	"github.com/openova-io/openova/products/vm-migration/internal/jobs"
)

const (
	chartNamespace = "vm-migration-system"
	// ciImage is every image chart/ci/test-values.yaml sets.
	ciImage = "registry.example.test/x@sha256:0000000000000000000000000000000000000000000000000000000000000000"
	// landingModule has the characters helm's toJson escapes for HTML.
	landingModule = "git::https://git.example.test/landing.git?ref=v1&depth=1"
)

// The chart, its default values and the CI values, relative to this package.
const (
	chartDir    = "../../chart"
	chartValues = "../../chart/values.yaml"
	ciValues    = "../../chart/ci/test-values.yaml"
	// The platform's part: the definitions and everything outside the
	// product's namespace.
	kindsDir    = "../../../../platform/vm-migration-kinds/chart"
	kindsValues = "../../../../platform/vm-migration-kinds/chart/values.yaml"
)

// rendered maps "Kind/name" to the document helm wrote for it.
type rendered map[string][]byte

// helmTemplate renders the product's chart as helmTemplateOf does.
func helmTemplate(t *testing.T, valuesFile, extra string) (rendered, error) {
	t.Helper()
	return helmTemplateOf(t, chartDir, valuesFile, extra)
}

// helmTemplateOf renders the chart in dir with valuesFile and, on top of it,
// the values in extra, which helm reads from standard input.
func helmTemplateOf(t *testing.T, dir, valuesFile, extra string) (rendered, error) {
	t.Helper()
	if _, err := exec.LookPath("helm"); err != nil {
		if os.Getenv("CHART_TOOLS_REQUIRED") != "" {
			t.Fatalf("helm is not on PATH: %v", err)
		}
		t.Skip("helm is not on PATH; CHART_TOOLS_REQUIRED makes this a failure")
	}
	if extra == "" {
		extra = "{}"
	}
	home := t.TempDir()
	cmd := exec.Command("helm", "template", "vm-migration", dir, "--namespace", chartNamespace, "-f", valuesFile, "-f", "-")
	cmd.Stdin = strings.NewReader(extra)
	cmd.Env = append(os.Environ(), "HELM_CACHE_HOME="+filepath.Join(home, "cache"), "HELM_CONFIG_HOME="+filepath.Join(home, "config"),
		"HELM_DATA_HOME="+filepath.Join(home, "data"), "KUBECONFIG="+filepath.Join(home, "none"))
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, &renderError{err: err, stderr: stderr.String()}
	}
	docs := rendered{}
	for _, doc := range regexp.MustCompile(`(?m)^---\s*$`).Split(string(out), -1) {
		var head struct {
			Kind     string `json:"kind"`
			Metadata struct {
				Name string `json:"name"`
			} `json:"metadata"`
		}
		if err := yaml.Unmarshal([]byte(doc), &head); err != nil {
			t.Fatalf("a rendered document is not YAML: %v\n%s", err, doc)
		}
		if head.Kind == "" {
			continue
		}
		key := head.Kind + "/" + head.Metadata.Name
		if _, dup := docs[key]; dup {
			t.Fatalf("the render has two %s", key)
		}
		docs[key] = []byte(doc)
	}
	return docs, nil
}

type renderError struct {
	err    error
	stderr string
}

func (e *renderError) Error() string { return e.err.Error() + ": " + e.stderr }

// renderChart renders with the CI values and the values in extra on top of
// them.
func renderChart(t *testing.T, extra string) (rendered, error) {
	t.Helper()
	return helmTemplate(t, ciValues, extra)
}

func mustRender(t *testing.T, extra string) rendered {
	t.Helper()
	docs, err := renderChart(t, extra)
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	return docs
}

// mustRenderKinds renders the platform's part with its own values and those in
// extra on top of them.
func mustRenderKinds(t *testing.T, extra string) rendered {
	t.Helper()
	docs, err := helmTemplateOf(t, kindsDir, kindsValues, extra)
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	return docs
}

// outside names what of a render an Organization's account could not write:
// each object without a namespace and each one of a namespace other than the
// product's. Every namespaced object of both charts names its namespace.
func (r rendered) outside(t *testing.T) []string {
	t.Helper()
	out := []string{}
	for key, doc := range r {
		var meta struct {
			Metadata struct {
				Namespace string `json:"namespace"`
			} `json:"metadata"`
		}
		if err := yaml.Unmarshal(doc, &meta); err != nil {
			t.Fatal(err)
		}
		if ns := meta.Metadata.Namespace; ns != chartNamespace {
			out = append(out, key+"@"+ns)
		}
	}
	sort.Strings(out)
	return out
}

func (r rendered) decode(t *testing.T, key string, into any) {
	t.Helper()
	doc, ok := r[key]
	if !ok {
		t.Fatalf("the render has no %s; it has %v", key, r.keys())
	}
	if err := yaml.UnmarshalStrict(doc, into); err != nil {
		t.Fatalf("%s: %v", key, err)
	}
}

func (r rendered) keys() []string {
	keys := make([]string, 0, len(r))
	for k := range r {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func TestChartRendersNothingWithoutImages(t *testing.T) {
	docs, err := helmTemplate(t, chartValues, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(docs) != 0 {
		t.Fatalf("the default render has %v, want nothing", docs.keys())
	}
}

// TestChartRendersNothingWithoutTheControllerImage renders the CI values, which
// set every other image and value, with images.controller emptied: each
// template, the function test among them, is gated on images.controller alone,
// so none of them writes a document.
func TestChartRendersNothingWithoutTheControllerImage(t *testing.T) {
	docs := mustRender(t, "images:\n  controller: \"\"\n")
	if len(docs) != 0 {
		t.Fatalf("the render without images.controller has %v, want nothing", docs.keys())
	}
}

// TestChartRendersTheControllerWithoutARelayImage: no template runs a relay,
// so a release that names only the controller and worker images (the CI
// values name no relay) renders the controller, and an empty relay changes
// nothing.
func TestChartRendersTheControllerWithoutARelayImage(t *testing.T) {
	for _, extra := range []string{"", "images:\n  relay: \"\"\n"} {
		controllerDeployment(t, mustRender(t, extra))
	}
}

// packLanding is the block landing of the local pack's document
// provider-values-vm-migration, as YAML under the key landing.
func packLanding(t *testing.T) (map[string]any, string) {
	t.Helper()
	raw, err := os.ReadFile("../../../../clusters/_template/providers/local/values/provider-values-vm-migration.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var cm struct {
		Data map[string]string `json:"data"`
	}
	if err := yaml.Unmarshal(raw, &cm); err != nil {
		t.Fatal(err)
	}
	var values struct {
		Landing map[string]any `json:"landing"`
	}
	if err := yaml.Unmarshal([]byte(cm.Data["values.yaml"]), &values); err != nil || values.Landing == nil {
		t.Fatalf("the pack document's values have no block landing: %v", err)
	}
	return values.Landing, cm.Data["values.yaml"]
}

// TestPackLandingNeverStartsAHalfConfiguredController: landing switched on
// by the local pack's document either names the image a landed machine
// boots, so the Migration reconciler runs, or is refused, by the chart at
// render and by the controller at start, with a message naming
// landing.image. It is never a controller that validates plans for the
// cloud-server route and moves no Migration.
func TestPackLandingNeverStartsAHalfConfiguredController(t *testing.T) {
	landingValues, doc := packLanding(t)
	landingJSON, err := json.Marshal(landingValues)
	if err != nil {
		t.Fatal(err)
	}
	env := fullEnv()
	env["LANDING_JSON"] = string(landingJSON)
	cfg, err := loadConfig(getenv(env))
	switch {
	case err != nil:
		if !strings.Contains(err.Error(), "landing.image is empty while landing.enabled is true") {
			t.Errorf("the controller refuses the pack's landing for another reason: %v", err)
		}
	case cfg.Landing.Enabled && cfg.Landing.Image == "":
		t.Errorf("the controller starts on the pack's landing with landing on and no image: plans are offered the cloud-server route and no Migration reconciler runs")
	}
	_, renderErr := renderChart(t, doc)
	if (err == nil) != (renderErr == nil) {
		t.Errorf("the controller's verdict on the pack's landing (%v) is not the chart's (%v)", err, renderErr)
	}
	if renderErr != nil && !strings.Contains(renderErr.Error(), "landing.image is required when landing.enabled is true") {
		t.Errorf("the chart refuses the pack's landing for another reason: %v", renderErr)
	}
}

// TestPackLandingWithoutImagesRendersNothing: the local pack's install today
// is the chart's own values (no images) under the pack's document. It renders
// nothing and is not refused: the landing refusals apply only to a release
// that renders the controller.
func TestPackLandingWithoutImagesRendersNothing(t *testing.T) {
	_, doc := packLanding(t)
	docs, err := helmTemplate(t, chartValues, doc)
	if err != nil {
		t.Fatalf("the chart's values under the pack's document are refused: %v", err)
	}
	if len(docs) != 0 {
		t.Fatalf("the chart's values under the pack's document render %v, want nothing", docs.keys())
	}
}

func TestChartObjects(t *testing.T) {
	docs := mustRender(t, "")
	want := []string{
		"CiliumNetworkPolicy/controller",
		"CiliumNetworkPolicy/vm-migration-function-test-egress",
		"Deployment/vm-migration-controller",
		"Job/vm-migration-function-test",
		"Role/vm-migration-controller",
		"Role/vm-migration-function-test-role",
		"RoleBinding/vm-migration-controller",
		"RoleBinding/vm-migration-function-test-rolebinding",
		"Service/vm-migration-controller",
		"ServiceAccount/vm-migration-controller",
		"ServiceAccount/vm-migration-function-test-account",
		"ServiceAccount/vm-migration-hook",
		"ServiceAccount/vm-migration-worker",
	}
	if got := docs.keys(); !reflect.DeepEqual(got, want) {
		t.Fatalf("objects =\n%v\nwant\n%v", got, want)
	}
}

// TestChartBringsNothingOutsideItsNamespace: the product's release brings no
// object of the cluster itself and none of another namespace, with landing off
// and with the pack's landing on; the platform's part brings exactly those,
// and the same reading names them there.
func TestChartBringsNothingOutsideItsNamespace(t *testing.T) {
	for name, values := range map[string]string{"landing off": "", "landing on": packVarFileValues} {
		if got := mustRender(t, values).outside(t); len(got) != 0 {
			t.Errorf("%s: the product's chart brings %v", name, got)
		}
	}
	entries, err := os.ReadDir(chartDir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if e.Name() == "crds" {
			t.Error("the product's chart brings definitions")
		}
	}
	off := []string{
		"ClusterRole/vm-migration-controller-cluster@",
		"ClusterRoleBinding/vm-migration-controller-cluster@",
		"ValidatingAdmissionPolicy/vm-migration-landing-switched-off@",
		"ValidatingAdmissionPolicy/vm-migration-landing-workspaces@",
		"ValidatingAdmissionPolicyBinding/vm-migration-landing-switched-off@",
		"ValidatingAdmissionPolicyBinding/vm-migration-landing-workspaces@",
	}
	on := []string{
		"ClusterRole/vm-migration-controller-cluster@",
		"ClusterRoleBinding/vm-migration-controller-cluster@",
		"Role/vm-migration-variable-files@" + migration.InfraNamespace,
		"RoleBinding/vm-migration-variable-files@" + migration.InfraNamespace,
		"ValidatingAdmissionPolicy/vm-migration-landing-workspaces@",
		"ValidatingAdmissionPolicyBinding/vm-migration-landing-workspaces@",
	}
	for _, set := range []struct {
		name, values string
		want         []string
	}{{"landing off", "", off}, {"landing on", packVarFileValues, on}} {
		docs := mustRenderKinds(t, set.values)
		if got := docs.outside(t); !slices.Equal(got, set.want) || len(docs) != len(set.want) {
			t.Errorf("%s: the platform's part brings %v, want %v", set.name, docs.keys(), set.want)
		}
	}
}

// TestKindsChartRefusesLandingWithoutAModule: the landing rule would know no
// module, and an empty address would pass for it.
func TestKindsChartRefusesLandingWithoutAModule(t *testing.T) {
	_, err := helmTemplateOf(t, kindsDir, kindsValues, "landing:\n  enabled: true\n  moduleSource: \" \"\n")
	if err == nil || !strings.Contains(err.Error(), "landing.moduleSource is required when landing.enabled is true") {
		t.Fatalf("render error = %v", err)
	}
}

// TestChartFunctionTestRunsTheControllerAsTheFunctionTest reads the Job of
// `helm test`: it runs the controller's own image with the arguments of
// functiontest.go, which the binary accepts and turns into the chart's pass
// and fail lines, under a service account that may do exactly what the test
// does.
func TestChartFunctionTestRunsTheControllerAsTheFunctionTest(t *testing.T) {
	docs := mustRender(t, "")
	var job batchv1.Job
	docs.decode(t, "Job/vm-migration-function-test", &job)
	pod := job.Spec.Template
	if len(pod.Spec.Containers) != 1 || len(pod.Spec.InitContainers) != 0 {
		t.Fatalf("containers %d, init containers %d; want 1 and 0", len(pod.Spec.Containers), len(pod.Spec.InitContainers))
	}
	c := pod.Spec.Containers[0]
	if want := controllerDeployment(t, docs).Spec.Template.Spec.Containers[0].Image; c.Image != want || len(c.Command) != 0 {
		t.Fatalf("image %q, command %q; want the controller image %q and its own entrypoint", c.Image, c.Command, want)
	}
	if len(c.Args) == 0 || c.Args[0] != "function-test" {
		t.Fatalf("args = %q, want the function-test command first", c.Args)
	}
	if len(c.Env) != 1 || c.Env[0].Name != "POD_NAMESPACE" || c.Env[0].ValueFrom == nil ||
		c.Env[0].ValueFrom.FieldRef == nil || c.Env[0].ValueFrom.FieldRef.FieldPath != "metadata.namespace" {
		t.Fatalf("env = %+v, want POD_NAMESPACE from metadata.namespace", c.Env)
	}
	ready := func(_ int, gen int64) *metav1.Condition { return ftReady(metav1.ConditionTrue, "Ready", gen) }
	code, out, _, left := ftRun(t, c.Args[1:], ftEnv, interceptor.Funcs{}, ready, false)
	if code != 0 || !strings.HasPrefix(out, "FUNCTION-TEST pass bp-vm-migration the controller made") || left != 0 {
		t.Fatalf("the binary with the chart's arguments: code %d, output %q, left %d", code, out, left)
	}
	code, out, _, _ = ftRun(t, c.Args[1:], ftEnv, interceptor.Funcs{}, nil, false)
	if code != 1 || !strings.HasPrefix(out, "FUNCTION-TEST fail bp-vm-migration SourceProvider function-test-") {
		t.Fatalf("the binary with the chart's arguments and no controller: code %d, output %q", code, out)
	}

	var role rbacv1.Role
	docs.decode(t, "Role/vm-migration-function-test-role", &role)
	wantRules := []rbacv1.PolicyRule{{APIGroups: []string{"migration.openova.io"}, Resources: []string{"sourceproviders"},
		Verbs: []string{"create", "get", "delete"}}}
	if !reflect.DeepEqual(role.Rules, wantRules) {
		t.Fatalf("rules = %+v, want %+v", role.Rules, wantRules)
	}
	var binding rbacv1.RoleBinding
	docs.decode(t, "RoleBinding/vm-migration-function-test-rolebinding", &binding)
	if len(binding.Subjects) != 1 || binding.Subjects[0].Kind != "ServiceAccount" || binding.Subjects[0].Name != pod.Spec.ServiceAccountName ||
		binding.Subjects[0].Namespace != chartNamespace || binding.RoleRef.Kind != "Role" || binding.RoleRef.Name != role.Name {
		t.Fatalf("binding %+v does not give Role %s to the Pod's service account %q", binding, role.Name, pod.Spec.ServiceAccountName)
	}
}

func controllerDeployment(t *testing.T, docs rendered) appsv1.Deployment {
	t.Helper()
	var d appsv1.Deployment
	docs.decode(t, "Deployment/vm-migration-controller", &d)
	if len(d.Spec.Template.Spec.Containers) != 1 {
		t.Fatalf("containers = %d, want 1", len(d.Spec.Template.Spec.Containers))
	}
	return d
}

func TestChartDeploymentIsWhatTheControllerReads(t *testing.T) {
	d := controllerDeployment(t, mustRender(t, ""))
	pod := d.Spec.Template.Spec
	c := pod.Containers[0]
	if pod.ServiceAccountName != "vm-migration-controller" {
		t.Errorf("service account = %q", pod.ServiceAccountName)
	}
	if len(pod.Volumes) != 0 || len(c.VolumeMounts) != 0 || len(c.EnvFrom) != 0 {
		t.Errorf("the controller mounts %v / %v / %v; it holds no credential and mounts nothing", pod.Volumes, c.VolumeMounts, c.EnvFrom)
	}
	if c.Image != ciImage {
		t.Errorf("image = %q, want %q", c.Image, ciImage)
	}
	env := map[string]string{}
	for _, e := range c.Env {
		switch {
		case e.ValueFrom == nil:
			env[e.Name] = e.Value
		case e.Name == "POD_NAMESPACE" && e.ValueFrom.FieldRef != nil && e.ValueFrom.FieldRef.FieldPath == "metadata.namespace":
			env[e.Name] = chartNamespace
		default:
			t.Errorf("%s comes from %+v; only POD_NAMESPACE comes from the pod's own namespace", e.Name, e.ValueFrom)
		}
	}
	if env["LANDING_JSON"] != chartLanding {
		t.Errorf("LANDING_JSON =\n%s\nwant\n%s", env["LANDING_JSON"], chartLanding)
	}
	if env["DATABASE_NAME_PATTERN"] != chartDatabase {
		t.Errorf("DATABASE_NAME_PATTERN = %q, want the chart's %q", env["DATABASE_NAME_PATTERN"], chartDatabase)
	}
	cfg, err := loadConfig(getenv(env))
	if err != nil {
		t.Fatalf("the rendered environment is refused: %v", err)
	}
	want := config{Namespace: chartNamespace, WriterRegion: "region-a", RegistryHost: "registry.example.test", WorkerImage: ciImage,
		WorkerPool: "migration", OpenBaoAddress: "", Database: chartDatabase,
		DeadlineSeconds: 86400, StaleAfterMinutes: 120}
	got := cfg
	got.Landing = landing{}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("config =\n%+v\nwant\n%+v", got, want)
	}

	ports := map[string]int32{}
	for _, p := range c.Ports {
		ports[p.Name] = p.ContainerPort
	}
	wantPorts := map[string]int32{"internal": port(t, internalAddress), "metrics": port(t, metricsAddress), "probes": port(t, probeAddress)}
	if !reflect.DeepEqual(ports, wantPorts) {
		t.Errorf("ports = %v, want %v", ports, wantPorts)
	}
	for name, probe := range map[string]*corev1.Probe{"/healthz": c.LivenessProbe, "/readyz": c.ReadinessProbe} {
		if probe == nil || probe.HTTPGet == nil || probe.HTTPGet.Path != name || probe.HTTPGet.Port.String() != "probes" {
			t.Errorf("the probe of %s is %+v", name, probe)
		}
	}
	for k, v := range d.Spec.Selector.MatchLabels {
		if d.Spec.Template.Labels[k] != v {
			t.Errorf("the selector's %s=%s is not on the pod", k, v)
		}
	}
	if d.Spec.Replicas == nil || *d.Spec.Replicas != 1 {
		t.Errorf("replicas = %v; one controller runs, a second would race it", d.Spec.Replicas)
	}
	sc := c.SecurityContext
	if pod.SecurityContext == nil || pod.SecurityContext.RunAsNonRoot == nil || !*pod.SecurityContext.RunAsNonRoot ||
		sc == nil || sc.AllowPrivilegeEscalation == nil || *sc.AllowPrivilegeEscalation || (sc.Privileged != nil && *sc.Privileged) ||
		sc.ReadOnlyRootFilesystem == nil || !*sc.ReadOnlyRootFilesystem ||
		sc.Capabilities == nil || !reflect.DeepEqual(sc.Capabilities.Drop, []corev1.Capability{"ALL"}) || len(sc.Capabilities.Add) != 0 {
		t.Errorf("security context = %+v / %+v", pod.SecurityContext, sc)
	}
	if psc := pod.SecurityContext; psc == nil || psc.RunAsUser == nil || *psc.RunAsUser != 65532 ||
		psc.RunAsGroup == nil || *psc.RunAsGroup != 65532 ||
		psc.SeccompProfile == nil || psc.SeccompProfile.Type != corev1.SeccompProfileTypeRuntimeDefault {
		t.Errorf("pod security context = %+v; want user and group 65532 and the RuntimeDefault seccomp profile", psc)
	}
}

// chartDatabase is values.yaml's validation.databaseNamePattern.
const chartDatabase = `(?i)(sql|ora|db|pg|mongo)`

// TestChartCarriesTheDatabaseNamePattern renders a pattern that is not the
// default, so the value can only reach the controller through the
// Deployment's environment, and a pattern that does not compile, which the
// controller refuses at start with the value in its message.
func TestChartCarriesTheDatabaseNamePattern(t *testing.T) {
	for _, tc := range []struct {
		pattern, want, refused string
	}{
		{pattern: "^db-", want: "^db-"},
		{pattern: "(db", refused: `DATABASE_NAME_PATTERN "(db" is not a regular expression`},
	} {
		t.Run(tc.pattern, func(t *testing.T) {
			d := controllerDeployment(t, mustRender(t, "validation:\n  databaseNamePattern: "+strconv.Quote(tc.pattern)+"\n"))
			env := map[string]string{"POD_NAMESPACE": chartNamespace}
			for _, e := range d.Spec.Template.Spec.Containers[0].Env {
				if e.ValueFrom == nil {
					env[e.Name] = e.Value
				}
			}
			cfg, err := loadConfig(getenv(env))
			if tc.refused != "" {
				if err == nil || !strings.Contains(err.Error(), tc.refused) {
					t.Fatalf("loadConfig = %v, want %q", err, tc.refused)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if cfg.Database != tc.want {
				t.Fatalf("Database = %q, want %q", cfg.Database, tc.want)
			}
		})
	}
}

// TestChartCarriesTheWorkerLimits renders a worker deadline and a snapshot age
// that are not the defaults, one past the size YAML numbers print in
// exponent form, so the values can only reach the Migration reconciler
// through the Deployment's environment.
func TestChartCarriesTheWorkerLimits(t *testing.T) {
	for _, tc := range []struct {
		deadline, stale int64
	}{{172800, 45}, {1000000, 1440}} {
		t.Run(strconv.FormatInt(tc.deadline, 10), func(t *testing.T) {
			values := "worker:\n  deadlineSeconds: " + strconv.FormatInt(tc.deadline, 10) +
				"\nsnapshots:\n  staleAfterMinutes: " + strconv.FormatInt(tc.stale, 10) + "\n"
			d := controllerDeployment(t, mustRender(t, values))
			env := map[string]string{"POD_NAMESPACE": chartNamespace}
			for _, e := range d.Spec.Template.Spec.Containers[0].Env {
				if e.ValueFrom == nil {
					env[e.Name] = e.Value
				}
			}
			cfg, err := loadConfig(getenv(env))
			if err != nil {
				t.Fatalf("the rendered environment %v is refused: %v", env, err)
			}
			mc := migrationConfig(cfg)
			if mc.DeadlineSeconds != tc.deadline || int64(mc.StaleAfterMinutes) != tc.stale {
				t.Fatalf("the Migration reconciler gets a deadline of %d s and a snapshot age of %d min, want %d and %d (environment %v)",
					mc.DeadlineSeconds, mc.StaleAfterMinutes, tc.deadline, tc.stale, env)
			}
		})
	}
}

func port(t *testing.T, address string) int32 {
	t.Helper()
	n, err := strconv.ParseInt(strings.TrimPrefix(address, ":"), 10, 32)
	if err != nil {
		t.Fatal(err)
	}
	return int32(n)
}

func TestChartServiceAccounts(t *testing.T) {
	docs := mustRender(t, "")
	for name, automount := range map[string]*bool{"vm-migration-controller": nil, jobs.ServiceAccountWorker: ptr(false), jobs.ServiceAccountHook: ptr(false)} {
		var sa corev1.ServiceAccount
		docs.decode(t, "ServiceAccount/"+name, &sa)
		if !reflect.DeepEqual(sa.AutomountServiceAccountToken, automount) {
			t.Errorf("%s automount = %v, want %v", name, show(sa.AutomountServiceAccountToken), show(automount))
		}
	}
}

func ptr[T any](v T) *T { return &v }

func show(b *bool) string {
	if b == nil {
		return "unset"
	}
	return strconv.FormatBool(*b)
}

func allows(rules []rbacv1.PolicyRule, group, resource, verb string) bool {
	for _, r := range rules {
		if slices.Contains(r.APIGroups, group) && slices.Contains(r.Resources, resource) && slices.Contains(r.Verbs, verb) {
			return true
		}
	}
	return false
}

var writeVerbs = []string{"create", "update", "patch", "delete", "deletecollection"}

// grants flattens rules to group/resource and the sorted verbs, comma joined.
func grants(rules []rbacv1.PolicyRule) map[string]string {
	sets := map[string][]string{}
	for _, r := range rules {
		for _, g := range r.APIGroups {
			for _, res := range r.Resources {
				k := g + "/" + res
				for _, v := range r.Verbs {
					if !slices.Contains(sets[k], v) {
						sets[k] = append(sets[k], v)
					}
				}
			}
		}
	}
	out := make(map[string]string, len(sets))
	for k, vs := range sets {
		slices.Sort(vs)
		out[k] = strings.Join(vs, ",")
	}
	return out
}

func TestChartRBAC(t *testing.T) {
	docs := mustRender(t, "")
	var role rbacv1.Role
	var cluster rbacv1.ClusterRole
	docs.decode(t, "Role/vm-migration-controller", &role)
	kinds := mustRenderKinds(t, "")
	kinds.decode(t, "ClusterRole/vm-migration-controller-cluster", &cluster)
	for _, r := range append(slices.Clone(role.Rules), cluster.Rules...) {
		for _, list := range [][]string{r.APIGroups, r.Resources, r.Verbs} {
			if slices.Contains(list, "*") {
				t.Errorf("rule %+v names a wildcard", r)
			}
		}
		for _, res := range r.Resources {
			if res == "secrets" || strings.HasPrefix(res, "secrets/") {
				t.Errorf("rule %+v reaches Secrets", r)
			}
		}
	}
	// What the manager and the source provider reconciler call.
	for _, need := range [][3]string{
		{"migration.openova.io", "sourceproviders", "get"}, {"migration.openova.io", "sourceproviders", "list"},
		{"migration.openova.io", "sourceproviders", "watch"}, {"migration.openova.io", "sourceproviders/status", "update"},
		{"migration.openova.io", "sourceproviders/finalizers", "update"},
		{"batch", "jobs", "get"}, {"batch", "jobs", "list"}, {"batch", "jobs", "watch"}, {"batch", "jobs", "create"},
		{"", "pods", "list"}, {"", "pods", "watch"},
		{"secrets-store.csi.x-k8s.io", "secretproviderclasses", "get"}, {"secrets-store.csi.x-k8s.io", "secretproviderclasses", "create"},
		{"secrets-store.csi.x-k8s.io", "secretproviderclasses", "update"},
		{"cilium.io", "ciliumnetworkpolicies", "get"}, {"cilium.io", "ciliumnetworkpolicies", "create"}, {"cilium.io", "ciliumnetworkpolicies", "update"},
		{"coordination.k8s.io", "leases", "get"}, {"coordination.k8s.io", "leases", "create"}, {"coordination.k8s.io", "leases", "update"},
		{"", "events", "create"},
	} {
		if !allows(role.Rules, need[0], need[1], need[2]) {
			t.Errorf("the Role does not allow %s on %s of group %q", need[2], need[1], need[0])
		}
	}
	for _, kind := range []string{"sourceproviders", "networkmaps", "storagemaps", "migrationplans", "migrations", "migrationwaves"} {
		for _, verb := range writeVerbs {
			if allows(role.Rules, "migration.openova.io", kind, verb) {
				t.Errorf("the Role allows %s on %s; the controller writes only their status", verb, kind)
			}
		}
		if !allows(role.Rules, "migration.openova.io", kind+"/status", "patch") {
			t.Errorf("the Role does not allow patch on %s/status", kind)
		}
	}
	// Every namespaced grant, written out by hand: a verb added to or dropped
	// from any rule of the Role is a change to this table.
	all := "create,delete,get,list,patch,update,watch"
	wantRole := map[string]string{
		"batch/jobs": all, "/pods": "get,list,watch", "/pods/log": "get",
		"/persistentvolumeclaims": all, "/configmaps": all,
		"secrets-store.csi.x-k8s.io/secretproviderclasses": all, "cilium.io/ciliumnetworkpolicies": all,
		"coordination.k8s.io/leases": all, "/events": "create,patch", "events.k8s.io/events": "create,patch",
		"opentofu.m.upbound.io/workspaces": "create,delete,get,list,patch,watch",
	}
	for _, kind := range []string{"sourceproviders", "networkmaps", "storagemaps", "migrationplans", "migrations", "migrationwaves"} {
		wantRole["migration.openova.io/"+kind] = "get,list,watch"
		wantRole["migration.openova.io/"+kind+"/status"] = "get,patch,update"
		wantRole["migration.openova.io/"+kind+"/finalizers"] = "update"
	}
	if got := grants(role.Rules); !reflect.DeepEqual(got, wantRole) {
		t.Errorf("the Role grants %v, want %v", got, wantRole)
	}
	var clusterWrites []string
	for _, r := range cluster.Rules {
		for _, res := range r.Resources {
			for _, v := range r.Verbs {
				if slices.Contains(writeVerbs, v) {
					clusterWrites = append(clusterWrites, res+":"+v)
				}
			}
		}
	}
	sort.Strings(clusterWrites)
	if want := []string{"persistentvolumes:delete", "persistentvolumes:patch", "tokenreviews:create"}; !reflect.DeepEqual(clusterWrites, want) {
		t.Errorf("cluster-wide writes = %v, want %v", clusterWrites, want)
	}
	// The definition of MigrationWave is read by name only, the name the
	// manager's cache selects (optional_wave.go).
	var definitions []rbacv1.PolicyRule
	for _, r := range cluster.Rules {
		if slices.Contains(r.Resources, "customresourcedefinitions") {
			definitions = append(definitions, r)
		}
	}
	wantDefinitions := []rbacv1.PolicyRule{{APIGroups: []string{"apiextensions.k8s.io"}, Resources: []string{"customresourcedefinitions"},
		ResourceNames: []string{waveDefinition}, Verbs: []string{"get", "list", "watch"}}}
	if !reflect.DeepEqual(definitions, wantDefinitions) {
		t.Errorf("the ClusterRole reads definitions with %+v, want %+v", definitions, wantDefinitions)
	}
	subject := []rbacv1.Subject{{Kind: "ServiceAccount", Name: "vm-migration-controller", Namespace: chartNamespace}}
	var rb rbacv1.RoleBinding
	var crb rbacv1.ClusterRoleBinding
	docs.decode(t, "RoleBinding/vm-migration-controller", &rb)
	kinds.decode(t, "ClusterRoleBinding/vm-migration-controller-cluster", &crb)
	if !reflect.DeepEqual(rb.Subjects, subject) || rb.RoleRef != (rbacv1.RoleRef{APIGroup: "rbac.authorization.k8s.io", Kind: "Role", Name: role.Name}) {
		t.Errorf("RoleBinding = %+v / %+v", rb.Subjects, rb.RoleRef)
	}
	if !reflect.DeepEqual(crb.Subjects, subject) || crb.RoleRef != (rbacv1.RoleRef{APIGroup: "rbac.authorization.k8s.io", Kind: "ClusterRole", Name: cluster.Name}) {
		t.Errorf("ClusterRoleBinding = %+v / %+v", crb.Subjects, crb.RoleRef)
	}
}

func TestChartService(t *testing.T) {
	docs := mustRender(t, "")
	var s corev1.Service
	docs.decode(t, "Service/vm-migration-controller", &s)
	want := []corev1.ServicePort{{Name: "internal", Port: port(t, internalAddress), TargetPort: s.Spec.Ports[0].TargetPort, Protocol: corev1.ProtocolTCP}}
	if s.Spec.Type != corev1.ServiceTypeClusterIP || !reflect.DeepEqual(s.Spec.Ports, want) || s.Spec.Ports[0].TargetPort.String() != "internal" {
		t.Errorf("service = %s %+v", s.Spec.Type, s.Spec.Ports)
	}
	labels := controllerDeployment(t, docs).Spec.Template.Labels
	if s.Spec.Selector["app.kubernetes.io/component"] != "controller" {
		t.Errorf("the selector %v does not name the controller", s.Spec.Selector)
	}
	for k, v := range s.Spec.Selector {
		if labels[k] != v {
			t.Errorf("the selector's %s=%s is not on the controller's pod", k, v)
		}
	}
}

// summarise writes a policy rule as "peers -> ports", so a whole rule list
// compares as a list of strings.
func summarise(rule map[string]any) string {
	var peers []string
	for key, value := range rule {
		if key == "toPorts" {
			continue
		}
		var parts []string
		for _, item := range value.([]any) {
			switch v := item.(type) {
			case string:
				parts = append(parts, v)
			case map[string]any:
				if labels, ok := v["matchLabels"].(map[string]any); ok && len(v) == 1 {
					var kv []string
					for k, l := range labels {
						kv = append(kv, k+"="+l.(string))
					}
					sort.Strings(kv)
					parts = append(parts, strings.Join(kv, ","))
				} else {
					b, _ := json.Marshal(v)
					parts = append(parts, string(b))
				}
			}
		}
		peers = append(peers, key+":"+strings.Join(parts, ","))
	}
	sort.Strings(peers)
	var ports []string
	for _, tp := range asList(rule["toPorts"]) {
		m := tp.(map[string]any)
		for _, p := range asList(m["ports"]) {
			pm := p.(map[string]any)
			ports = append(ports, pm["port"].(string)+"/"+pm["protocol"].(string))
		}
		if rules, ok := m["rules"]; ok {
			b, _ := json.Marshal(rules)
			ports = append(ports, string(b))
		}
	}
	return strings.Join(peers, " ") + " -> " + strings.Join(ports, ",")
}

func asList(v any) []any {
	l, _ := v.([]any)
	return l
}

func TestChartControllerPolicy(t *testing.T) {
	for _, tc := range []struct{ url, natsPort string }{
		{"nats://nats.example.test:4333", "4333"},
		{"nats://nats-jetstream.nats-system.svc", "4222"},
	} {
		t.Run(tc.url, func(t *testing.T) {
			docs := mustRender(t, "events:\n  natsURL: "+tc.url+"\n")
			var cnp struct {
				APIVersion string         `json:"apiVersion"`
				Kind       string         `json:"kind"`
				Metadata   map[string]any `json:"metadata"`
				Spec       struct {
					EndpointSelector struct {
						MatchLabels map[string]string `json:"matchLabels"`
					} `json:"endpointSelector"`
					Ingress []map[string]any `json:"ingress"`
					Egress  []map[string]any `json:"egress"`
				} `json:"spec"`
			}
			docs.decode(t, "CiliumNetworkPolicy/controller", &cnp)
			var ingress, egress []string
			for _, r := range cnp.Spec.Ingress {
				ingress = append(ingress, summarise(r))
			}
			for _, r := range cnp.Spec.Egress {
				egress = append(egress, summarise(r))
			}
			wantIngress := []string{
				"fromEndpoints:k8s:app.kubernetes.io/name=catalyst-api,k8s:io.kubernetes.pod.namespace=catalyst-system," +
					"k8s:app.kubernetes.io/component=inventory,k8s:app.kubernetes.io/name=bp-machine-operations,k8s:io.kubernetes.pod.namespace=machine-ops -> 8080/TCP",
				"fromEntities:host -> 8082/TCP",
			}
			wantEgress := []string{
				"toEntities:kube-apiserver -> 443/TCP,6443/TCP",
				`toEndpoints:k8s:io.kubernetes.pod.namespace=kube-system,k8s:k8s-app=kube-dns -> 53/UDP,53/TCP,{"dns":[{"matchPattern":"*"}]}`,
				"toEndpoints:k8s:io.kubernetes.pod.namespace=nats-system -> " + tc.natsPort + "/TCP",
				`toFQDNs:{"matchName":"registry.example.test"} -> 443/TCP`,
				"toEntities:ingress,host,remote-node -> 443/TCP",
				"toEntities:world -> 8443/TCP",
			}
			if !reflect.DeepEqual(ingress, wantIngress) {
				t.Errorf("ingress =\n%s\nwant\n%s", strings.Join(ingress, "\n"), strings.Join(wantIngress, "\n"))
			}
			if !reflect.DeepEqual(egress, wantEgress) {
				t.Errorf("egress =\n%s\nwant\n%s", strings.Join(egress, "\n"), strings.Join(wantEgress, "\n"))
			}
			labels := controllerDeployment(t, docs).Spec.Template.Labels
			if cnp.Spec.EndpointSelector.MatchLabels["app.kubernetes.io/component"] != "controller" {
				t.Errorf("the policy selects %v, not the controller", cnp.Spec.EndpointSelector.MatchLabels)
			}
			for k, v := range cnp.Spec.EndpointSelector.MatchLabels {
				if labels[k] != v {
					t.Errorf("the policy's %s=%s is not on the controller's pod", k, v)
				}
			}
		})
	}
}

// TestChartControllerInternalCallers holds the callers of the internal
// endpoint to exactly two pods: catalyst-api, and the inventory controller
// whose source hypervisor lists a SourceProvider's machines. The endpoint's
// TokenReview accepts any token of audience vm-migration, so this policy is
// what keeps every other pod off it. Every rendered policy that selects the
// controller is read, and a port reaches 8080 by number, by the container
// port's name, by a range (endPort) or by naming no port.
func TestChartControllerInternalCallers(t *testing.T) {
	docs := mustRender(t, "events:\n  natsURL: nats://nats.example.test:4333\n")
	pod := controllerDeployment(t, docs).Spec.Template
	internal := map[string]bool{"": true, "0": true, "8080": true}
	for _, p := range pod.Spec.Containers[0].Ports {
		if p.ContainerPort == 8080 && p.Name != "" {
			internal[p.Name] = true
		}
	}
	reachesInternal := func(port string, endPort int) bool {
		if internal[port] {
			return true
		}
		n, err := strconv.Atoi(port)
		return err == nil && endPort != 0 && n <= 8080 && 8080 <= endPort
	}
	var callers []map[string]string
	policies := 0
	for _, key := range docs.keys() {
		kind, _, _ := strings.Cut(key, "/")
		if !strings.HasSuffix(kind, "NetworkPolicy") {
			continue
		}
		if kind != "CiliumNetworkPolicy" && kind != "CiliumClusterwideNetworkPolicy" {
			t.Errorf("the render has %s, which this test cannot read", key)
			continue
		}
		var cnp map[string]any
		docs.decode(t, key, &cnp)
		if _, ok := cnp["specs"]; ok {
			t.Errorf("%s has specs, which this test cannot read", key)
		}
		spec, _ := cnp["spec"].(map[string]any)
		var sel struct {
			MatchLabels      map[string]string `json:"matchLabels"`
			MatchExpressions []any             `json:"matchExpressions"`
		}
		b, err := json.Marshal(spec["endpointSelector"])
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(b, &sel); err != nil {
			t.Fatalf("%s endpointSelector: %v", key, err)
		}
		if len(sel.MatchExpressions) > 0 {
			t.Errorf("%s selects by expressions, which this test cannot read", key)
		}
		selects := true
		for k, v := range sel.MatchLabels {
			selects = selects && pod.Labels[strings.TrimPrefix(k, "k8s:")] == v
		}
		if !selects {
			continue
		}
		policies++
		for i, rule := range asList(spec["ingress"]) {
			raw, _ := rule.(map[string]any)
			for key := range raw {
				if key != "fromEndpoints" && key != "fromEntities" && key != "toPorts" {
					t.Errorf("ingress rule %d admits by %s, which this test cannot read", i, key)
				}
			}
			var r struct {
				FromEndpoints []map[string]map[string]string `json:"fromEndpoints"`
				FromEntities  []string                       `json:"fromEntities"`
				ToPorts       []struct {
					Ports []struct {
						Port    string `json:"port"`
						EndPort int    `json:"endPort"`
					} `json:"ports"`
				} `json:"toPorts"`
			}
			b, err := json.Marshal(raw)
			if err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal(b, &r); err != nil {
				t.Fatalf("%s ingress rule %d: %v", key, i, err)
			}
			reaches := len(r.ToPorts) == 0
			for _, tp := range r.ToPorts {
				reaches = reaches || len(tp.Ports) == 0
				for _, p := range tp.Ports {
					reaches = reaches || reachesInternal(p.Port, p.EndPort)
				}
			}
			if !reaches {
				continue
			}
			if len(r.FromEntities) > 0 {
				t.Errorf("%s: the entities %v reach the internal endpoint", key, r.FromEntities)
			}
			for _, sel := range r.FromEndpoints {
				if len(sel) != 1 || sel["matchLabels"] == nil {
					t.Errorf("%s: a caller of the internal endpoint is selected by %v, not by labels alone", key, sel)
				}
				callers = append(callers, sel["matchLabels"])
			}
		}
	}
	if policies == 0 {
		t.Fatalf("no rendered policy selects the controller; the render has %v", docs.keys())
	}
	for name, tc := range map[string]struct {
		port    string
		endPort int
		want    bool
	}{
		"by number": {"8080", 0, true}, "by name": {"internal", 0, true}, "no port": {"", 0, true},
		"a range over it": {"8000", 8100, true}, "a range below it": {"8000", 8079, false},
		"the probe port": {"8082", 0, false}, "a range above it": {"8081", 9000, false},
	} {
		if got := reachesInternal(tc.port, tc.endPort); got != tc.want {
			t.Errorf("%s: port %q endPort %d reaches 8080 = %v, want %v", name, tc.port, tc.endPort, got, tc.want)
		}
	}
	want := []map[string]string{
		{"k8s:io.kubernetes.pod.namespace": "catalyst-system", "k8s:app.kubernetes.io/name": "catalyst-api"},
		{"k8s:io.kubernetes.pod.namespace": "machine-ops", "k8s:app.kubernetes.io/name": "bp-machine-operations", "k8s:app.kubernetes.io/component": "inventory"},
	}
	if !reflect.DeepEqual(callers, want) {
		t.Errorf("the callers of 8080 are %v, want exactly %v", callers, want)
	}
}

func TestChartRefuses(t *testing.T) {
	for name, tc := range map[string]struct{ values, want string }{
		"landing without a module": {"landing:\n  enabled: true\n  moduleSource: \" \"\n  image: img\n", "landing.moduleSource is required when landing.enabled is true"},
		"landing without an image": {"landing:\n  enabled: true\n  moduleSource: git::m\n  image: \" \"\n", "landing.image is required when landing.enabled is true"},
		"landing image not in the catalogue": {"landing:\n  enabled: true\n  moduleSource: git::m\n  image: other\n  machineImages:\n    img:\n      refs:\n        native: r\n",
			`landing.image "other" is not a key of landing.machineImages`},
		"image not in the catalogue, landing off": {"landing:\n  image: other\n", `landing.image "other" is not a key of landing.machineImages`},
		"event stream without host":               {"events:\n  natsURL: nats:///stream\n", `events.natsURL "nats:///stream" names no host`},
		"no registry host":                        {"registryHost: \"\"\n", "registryHost is required"},
		"no writer region":                        {"writerRegion: \"\"\n", "writerRegion is required"},
		"no sovereign name":                       {"sovereignFQDN: \"\"\n", "sovereignFQDN is required"},
		"no event stream":                         {"events:\n  natsURL: \"\"\n", "events.natsURL is required"},
		"no worker image":                         {"images:\n  worker: \"\"\n", "images.worker is required"},
		"worker image by tag":                     {"images:\n  worker: registry.example.test/vmcopy:1.0\n", "images.worker must name its image by digest"},
		"controller image by tag":                 {"images:\n  controller: registry.example.test/controller:1.0\n", "images.controller must name its image by digest"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := renderChart(t, tc.values)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("render error = %v, want it to contain %q", err, tc.want)
			}
		})
	}
}

// workspace is a Workspace whose spec.forProvider holds the given fields;
// spec nil leaves spec out.
func workspace(spec map[string]any, annotations map[string]any) map[string]any {
	ws := map[string]any{
		"apiVersion": "opentofu.m.upbound.io/v1beta1",
		"kind":       "Workspace",
		"metadata":   map[string]any{"name": "landing-1", "namespace": chartNamespace, "annotations": annotations},
	}
	if spec != nil {
		ws["spec"] = spec
	}
	return ws
}

func forProvider(fields map[string]any) map[string]any {
	return map[string]any{"forProvider": fields}
}

// admits evaluates the policy's variables in order, then its validations.
func admits(t *testing.T, policy admissionv1.ValidatingAdmissionPolicy, operation string, object, oldObject map[string]any) bool {
	t.Helper()
	return refusal(t, policy, operation, object, oldObject) == ""
}

// refusal evaluates the policy's variables in order, then its validations,
// and returns the message of the first that refuses the request: "" admits it.
func refusal(t *testing.T, policy admissionv1.ValidatingAdmissionPolicy, operation string, object, oldObject map[string]any) string {
	t.Helper()
	env, err := cel.NewEnv(cel.Variable("object", cel.DynType), cel.Variable("oldObject", cel.DynType),
		cel.Variable("request", cel.DynType), cel.Variable("variables", cel.MapType(cel.StringType, cel.DynType)))
	if err != nil {
		t.Fatal(err)
	}
	variables := map[string]any{}
	var old any // null on CREATE, as the API server passes it
	if oldObject != nil {
		old = oldObject
	}
	activation := map[string]any{"object": object, "oldObject": old, "request": map[string]any{"operation": operation}, "variables": variables}
	eval := func(expression string) any {
		ast, iss := env.Compile(expression)
		if iss.Err() != nil {
			t.Fatalf("%s: %v", expression, iss.Err())
		}
		prg, err := env.Program(ast)
		if err != nil {
			t.Fatal(err)
		}
		out, _, err := prg.Eval(activation)
		if err != nil {
			t.Fatalf("%s: %v", expression, err)
		}
		return out.Value()
	}
	for _, v := range policy.Spec.Variables {
		variables[v.Name] = eval(v.Expression)
	}
	if len(policy.Spec.Validations) == 0 {
		t.Fatal("the policy has no validation")
	}
	for _, v := range policy.Spec.Validations {
		allowed, ok := eval(v.Expression).(bool)
		if !ok {
			t.Fatalf("the validation %s is not a bool", v.Expression)
		}
		if v.Message == "" || v.Reason == nil || *v.Reason != "Forbidden" {
			t.Fatalf("the validation %s says %q with reason %v; want a message and Forbidden", v.Expression, v.Message, v.Reason)
		}
		if !allowed {
			return v.Message
		}
	}
	return ""
}

// TestChartLandingSwitchedOffRule: with landing switched off a new Migration
// is refused at the door, and with landing.moduleSource empty as well, so is a
// rollback, cancel or acceptance newly asked; each refusal says why. With
// landing on the rule is not rendered.
func TestChartLandingSwitchedOffRule(t *testing.T) {
	const offMessage = "landing is switched off (landing.enabled is false): a new Migration lands no machine; switch landing on first"
	const unknownMessage = "landing is switched off and landing.moduleSource is empty: the landing rule refuses every change of a landed Workspace, " +
		"so a rollback, cancel or acceptance cannot run; set landing.moduleSource to the module that landed the machines"
	migration := func(spec map[string]any) map[string]any {
		return map[string]any{"apiVersion": "migration.openova.io/v1alpha1", "kind": "Migration",
			"metadata": map[string]any{"name": "mig", "namespace": chartNamespace}, "spec": spec}
	}
	base := func() map[string]any { return map[string]any{"plan": "plan", "vms": []any{"vm-1"}} }
	with := func(key string, value any) map[string]any {
		s := base()
		s[key] = value
		return s
	}
	rollback := map[string]any{"requested": true, "reason": "the application does not start"}
	type request struct {
		name, operation string
		object, old     map[string]any
		want            string
	}
	shared := []request{
		{"create of a Migration", "CREATE", migration(base()), nil, offMessage},
		{"update that leaves the asks as they were", "UPDATE", migration(with("rollback", rollback)), migration(with("rollback", rollback)), ""},
		{"update that withdraws a rollback", "UPDATE", migration(base()), migration(with("rollback", rollback)), ""},
	}
	asks := []struct {
		name        string
		object, old map[string]any
	}{
		{"update that asks a rollback", migration(with("rollback", rollback)), migration(base())},
		{"update that asks a rollback withdrawn before", migration(with("rollback", rollback)), migration(with("rollback", map[string]any{"requested": false}))},
		{"update that accepts the landing", migration(with("accept", true)), migration(base())},
		{"update that cancels a machine", migration(with("cancel", []any{"vm-1"})), migration(base())},
	}
	for _, set := range []struct {
		name, values string
		refuseAsks   bool
	}{
		{"switched off with the module", "landing:\n  enabled: false\n  moduleSource: \"" + landingModule + "\"\n", false},
		{"switched off without the module", "", true},
	} {
		docs := mustRenderKinds(t, set.values)
		var policy admissionv1.ValidatingAdmissionPolicy
		var binding admissionv1.ValidatingAdmissionPolicyBinding
		docs.decode(t, "ValidatingAdmissionPolicy/vm-migration-landing-switched-off", &policy)
		docs.decode(t, "ValidatingAdmissionPolicyBinding/vm-migration-landing-switched-off", &binding)
		wantRules := []admissionv1.NamedRuleWithOperations{{RuleWithOperations: admissionv1.RuleWithOperations{
			Operations: []admissionv1.OperationType{admissionv1.Create, admissionv1.Update},
			Rule:       admissionv1.Rule{APIGroups: []string{"migration.openova.io"}, APIVersions: []string{"*"}, Resources: []string{"migrations"}},
		}}}
		if policy.Spec.FailurePolicy == nil || *policy.Spec.FailurePolicy != admissionv1.Fail || policy.Spec.MatchConstraints == nil ||
			!reflect.DeepEqual(policy.Spec.MatchConstraints.ResourceRules, wantRules) {
			t.Errorf("%s: the policy matches %+v", set.name, policy.Spec.MatchConstraints)
		}
		if binding.Spec.PolicyName != policy.Name || !reflect.DeepEqual(binding.Spec.ValidationActions, []admissionv1.ValidationAction{admissionv1.Deny}) ||
			binding.Spec.MatchResources == nil || binding.Spec.MatchResources.NamespaceSelector == nil ||
			!reflect.DeepEqual(binding.Spec.MatchResources.NamespaceSelector.MatchLabels, map[string]string{"kubernetes.io/metadata.name": chartNamespace}) {
			t.Errorf("%s: binding = %+v", set.name, binding.Spec)
		}
		requests := append([]request(nil), shared...)
		for _, a := range asks {
			want := ""
			if set.refuseAsks {
				want = unknownMessage
			}
			requests = append(requests, request{a.name, "UPDATE", a.object, a.old, want})
		}
		for _, r := range requests {
			t.Run(set.name+"/"+r.name, func(t *testing.T) {
				if got := refusal(t, policy, r.operation, r.object, r.old); got != r.want {
					t.Fatalf("refusal = %q, want %q", got, r.want)
				}
			})
		}
	}
	on := mustRenderKinds(t, "landing:\n  enabled: true\n  moduleSource: \""+landingModule+"\"\n  image: img\n"+
		"  machineImages:\n    img:\n      refs:\n        native: r\n")
	for _, key := range on.keys() {
		if strings.HasSuffix(key, "/vm-migration-landing-switched-off") {
			t.Errorf("with landing on the chart renders %s", key)
		}
	}
}

func TestChartLandingRule(t *testing.T) {
	remote := func(module string) map[string]any {
		return forProvider(map[string]any{"source": "Remote", "module": module})
	}
	other := "git::https://git.example.test/other.git"
	// earlier is the landing module address of the release before a roll.
	earlier := landingModule + "?ref=v1.0.0"
	at := func(source, module, stage string) map[string]any {
		return forProvider(map[string]any{"source": source, "module": module, "vars": []any{map[string]any{"key": "landing_stage", "value": stage}}})
	}
	// lookalike is another repository whose address begins with the landing
	// module's repository address.
	lookalike := "git::https://git.example.test/landing.git-other?ref=v1"
	// landed is a Workspace that moved its machine to the server, with its
	// power state and management policies: a rollback changes the one, then
	// the other, before it deletes the Workspace.
	keep := []any{"Observe", "Create", "Update", "LateInitialize"}
	landed := func(module, power string, policies []any) map[string]any {
		spec := forProvider(map[string]any{"source": "Remote", "module": module, "vars": []any{
			map[string]any{"key": "landing_stage", "value": "server"}, map[string]any{"key": "power_state", "value": power}}})
		spec["managementPolicies"] = policies
		return spec
	}
	note := map[string]any{"crossplane.io/external-name": "landing-1"}
	type request struct {
		name       string
		operation  string
		object     map[string]any
		old        map[string]any
		wantAdmits bool
	}
	enabled := []request{
		{"create of the landing module", "CREATE", workspace(remote(landingModule), nil), nil, true},
		{"create of another module", "CREATE", workspace(remote(other), nil), nil, false},
		{"create of a module whose address begins with the landing module's", "CREATE", workspace(remote(landingModule+"-other"), nil), nil, false},
		{"create of the module text inline", "CREATE", workspace(forProvider(map[string]any{"source": "Inline", "module": landingModule}), nil), nil, false},
		{"create without a module", "CREATE", workspace(forProvider(map[string]any{"source": "Remote"}), nil), nil, false},
		{"create without a source", "CREATE", workspace(forProvider(map[string]any{"module": landingModule}), nil), nil, false},
		{"create without forProvider", "CREATE", workspace(map[string]any{}, nil), nil, false},
		{"create without spec", "CREATE", workspace(nil, nil), nil, false},
		{"update that leaves spec as it was", "UPDATE", workspace(remote(other), note), workspace(remote(other), nil), true},
		{"update to another module", "UPDATE", workspace(remote(other), nil), workspace(remote(landingModule), nil), false},
		{"update to the landing module", "UPDATE", workspace(remote(landingModule), nil), workspace(remote(other), nil), true},
		{"update that removes spec", "UPDATE", workspace(nil, nil), workspace(remote(landingModule), nil), false},
		{"update that keeps the module of an earlier release", "UPDATE", workspace(at("Remote", earlier, "server"), nil), workspace(at("Remote", earlier, "port"), nil), true},
		{"update from the module of an earlier release to another", "UPDATE", workspace(at("Remote", other, "server"), nil), workspace(at("Remote", earlier, "port"), nil), false},
		{"update that keeps a module inline", "UPDATE", workspace(at("Inline", earlier, "server"), nil), workspace(at("Inline", earlier, "port"), nil), false},
		{"update that makes a kept module inline", "UPDATE", workspace(at("Inline", earlier, "server"), nil), workspace(at("Remote", earlier, "port"), nil), false},
		{"update that makes an inline module Remote", "UPDATE", workspace(at("Remote", earlier, "server"), nil), workspace(at("Inline", earlier, "port"), nil), false},
		{"update that keeps a foreign module", "UPDATE", workspace(at("Remote", other, "server"), nil), workspace(at("Remote", other, "port"), nil), false},
		{"update that keeps a module whose address begins with the landing module's repository", "UPDATE",
			workspace(at("Remote", lookalike, "server"), nil), workspace(at("Remote", lookalike, "port"), nil), false},
		{"rollback that stops a machine of an earlier release", "UPDATE", workspace(landed(earlier, "Stopped", keep), nil), workspace(landed(earlier, "Running", keep), nil), true},
	}
	disabled := []request{
		{"create naming the empty module", "CREATE", workspace(remote(""), nil), nil, false},
		{"create of the landing module", "CREATE", workspace(remote(landingModule), nil), nil, false},
		{"update that leaves spec as it was", "UPDATE", workspace(remote(landingModule), note), workspace(remote(landingModule), nil), true},
		{"update of spec", "UPDATE", workspace(remote(other), nil), workspace(remote(landingModule), nil), false},
		{"update that removes spec", "UPDATE", workspace(nil, nil), workspace(remote(landingModule), nil), false},
		{"update that keeps the module", "UPDATE", workspace(at("Remote", landingModule, "server"), nil), workspace(at("Remote", landingModule, "port"), nil), false},
	}
	// switchedOff is landing switched off after machines were landed: nothing
	// new is landed, and a rollback still stops a landed machine and lets the
	// provider destroy it, whichever release landed it.
	switchedOff := []request{
		disabled[1],
		{"rollback that stops a landed machine", "UPDATE", workspace(landed(landingModule, "Stopped", keep), nil), workspace(landed(landingModule, "Running", keep), nil), true},
		{"rollback that lets the provider destroy a landed machine", "UPDATE",
			workspace(landed(landingModule, "Stopped", []any{"*"}), nil), workspace(landed(landingModule, "Stopped", keep), nil), true},
		{"rollback that stops a machine of an earlier release", "UPDATE", workspace(landed(earlier, "Stopped", keep), nil), workspace(landed(earlier, "Running", keep), nil), true},
		{"update that keeps a foreign module", "UPDATE", workspace(landed(other, "Stopped", []any{"*"}), nil), workspace(landed(other, "Stopped", keep), nil), false},
		{"update that keeps a module inline", "UPDATE", workspace(at("Inline", earlier, "server"), nil), workspace(at("Inline", earlier, "port"), nil), false},
	}
	for _, set := range []struct {
		name     string
		values   string
		requests []request
	}{
		{"enabled", "landing:\n  enabled: true\n  moduleSource: \"" + landingModule + "\"\n  image: img\n" +
			"  machineImages:\n    img:\n      refs:\n        native: r\n", enabled},
		{"disabled", "", disabled},
		{"disabled with a module", "landing:\n  enabled: false\n  moduleSource: \"" + landingModule + "\"\n", switchedOff},
	} {
		docs := mustRenderKinds(t, set.values)
		var policy admissionv1.ValidatingAdmissionPolicy
		var binding admissionv1.ValidatingAdmissionPolicyBinding
		docs.decode(t, "ValidatingAdmissionPolicy/vm-migration-landing-workspaces", &policy)
		docs.decode(t, "ValidatingAdmissionPolicyBinding/vm-migration-landing-workspaces", &binding)
		wantRules := []admissionv1.NamedRuleWithOperations{{RuleWithOperations: admissionv1.RuleWithOperations{
			Operations: []admissionv1.OperationType{admissionv1.Create, admissionv1.Update},
			Rule:       admissionv1.Rule{APIGroups: []string{"opentofu.m.upbound.io"}, APIVersions: []string{"*"}, Resources: []string{"workspaces"}},
		}}}
		if policy.Spec.FailurePolicy == nil || *policy.Spec.FailurePolicy != admissionv1.Fail || policy.Spec.MatchConstraints == nil ||
			!reflect.DeepEqual(policy.Spec.MatchConstraints.ResourceRules, wantRules) {
			t.Errorf("%s: the policy matches %+v", set.name, policy.Spec.MatchConstraints)
		}
		if v := policy.Spec.Validations; len(v) != 1 || v[0].Message != "module address not allowed in "+chartNamespace || v[0].Reason == nil || *v[0].Reason != "Forbidden" {
			t.Errorf("%s: validations = %+v", set.name, v)
		}
		if binding.Spec.PolicyName != policy.Name || !reflect.DeepEqual(binding.Spec.ValidationActions, []admissionv1.ValidationAction{admissionv1.Deny}) ||
			binding.Spec.MatchResources == nil || binding.Spec.MatchResources.NamespaceSelector == nil ||
			!reflect.DeepEqual(binding.Spec.MatchResources.NamespaceSelector.MatchLabels, map[string]string{"kubernetes.io/metadata.name": chartNamespace}) {
			t.Errorf("%s: binding = %+v", set.name, binding.Spec)
		}
		for _, r := range set.requests {
			t.Run(set.name+"/"+r.name, func(t *testing.T) {
				if got := admits(t, policy, r.operation, r.object, r.old); got != r.wantAdmits {
					t.Errorf("admits = %v, want %v", got, r.wantAdmits)
				}
			})
		}
	}
}

// packVarFileValues is the landing block of the local pack's document
// provider-values-vm-migration, its varFiles character for character, with
// an inline file added and an image the render accepts.
const (
	landingHead = `landing:
  enabled: true
  moduleSource: "` + landingModule + `"
  maxDisksPerWorker: 4
  image: img
  machineImages:
    img:
      refs:
        native: r
  varFiles:
`
	inlineVarFile = `    - source: Inline
      format: HCL
      inline: "x = 1"
`
	packVarFileValues = landingHead + `    - source: ConfigMapKey
      format: JSON
      configMapKeyRef:
        name: infrastructure-facts
        key: facts.auto.tfvars.json
    - source: ConfigMapKey
      format: JSON
      configMapKeyRef:
        name: sovereign-base-inputs
        key: inputs.auto.tfvars.json
    - source: ConfigMapKey
      format: JSON
      configMapKeyRef:
        name: machine-access
        key: access.auto.tfvars.json
` + inlineVarFile
)

// TestChartReadsThePackVariableFilesByName: the one grant outside the
// release namespace is a Role in the namespace the controller copies the
// variable files from, which gets exactly the ConfigMaps the controller reads
// from the rendered environment, by name, and nothing else. Without a
// ConfigMap to read, or with landing off, it is not rendered: a rule without
// names would reach every ConfigMap there.
func TestChartReadsThePackVariableFilesByName(t *testing.T) {
	docs := mustRender(t, packVarFileValues)
	env := map[string]string{"POD_NAMESPACE": chartNamespace}
	for _, e := range controllerDeployment(t, docs).Spec.Template.Spec.Containers[0].Env {
		if e.ValueFrom == nil {
			env[e.Name] = e.Value
		}
	}
	cfg, err := loadConfig(getenv(env))
	if err != nil {
		t.Fatalf("the rendered environment is refused: %v", err)
	}
	reads, err := migration.VarFileConfigMaps(cfg.Landing.VarFiles)
	if err != nil || !slices.Equal(reads, []string{"infrastructure-facts", "sovereign-base-inputs", "machine-access"}) {
		t.Fatalf("the controller reads %v (%v); want the pack's three ConfigMaps", reads, err)
	}

	name := "vm-migration-variable-files"
	kinds := mustRenderKinds(t, packVarFileValues)
	var role rbacv1.Role
	var rb rbacv1.RoleBinding
	kinds.decode(t, "Role/"+name, &role)
	kinds.decode(t, "RoleBinding/"+name, &rb)
	want := []rbacv1.PolicyRule{{APIGroups: []string{""}, Resources: []string{"configmaps"}, ResourceNames: reads, Verbs: []string{"get"}}}
	if !reflect.DeepEqual(role.Rules, want) {
		t.Errorf("the Role in %s grants %+v; want only %+v", migration.InfraNamespace, role.Rules, want)
	}
	subject := []rbacv1.Subject{{Kind: "ServiceAccount", Name: "vm-migration-controller", Namespace: chartNamespace}}
	if !reflect.DeepEqual(rb.Subjects, subject) || rb.RoleRef != (rbacv1.RoleRef{APIGroup: "rbac.authorization.k8s.io", Kind: "Role", Name: name}) {
		t.Errorf("RoleBinding = %+v / %+v", rb.Subjects, rb.RoleRef)
	}

	for values, why := range map[string]string{
		landingHead + "    []\n":    "no variable file",
		landingHead + inlineVarFile: "an inline file only",
		strings.Replace(packVarFileValues, "enabled: true", "enabled: false", 1): "landing off",
	} {
		if _, ok := mustRenderKinds(t, values)["Role/"+name]; ok {
			t.Errorf("with %s the chart renders the Role %s", why, name)
		}
	}
}
