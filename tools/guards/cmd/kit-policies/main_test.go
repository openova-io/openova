package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/openova-io/openova/tools/guards/internal/kubeversion"
)

// The cases that render and judge need helm, yq, kubectl, bash, Go and the
// Kyverno CLI v1.20.0 on PATH. Without them they skip, unless
// KIT_POLICIES_TOOLS=required (the tree-guards step sets it): then a missing
// tool fails them.
func needTools(t *testing.T) {
	t.Helper()
	missing := ""
	for _, tool := range []string{"helm", "yq", "kubectl", "bash", "go", "kyverno"} {
		if _, err := exec.LookPath(tool); err != nil {
			missing = tool
		}
	}
	if missing == "" {
		out, _ := exec.Command("kyverno", "version").Output()
		if m := cliVersion.FindSubmatch(out); m == nil || string(m[1]) != "1.20.0" {
			missing = "kyverno v1.20.0"
		}
	}
	if missing == "" {
		return
	}
	if os.Getenv("KIT_POLICIES_TOOLS") == "required" {
		t.Fatalf("%s is not on PATH, and KIT_POLICIES_TOOLS=required", missing)
	}
	t.Skipf("%s is not on PATH", missing)
}

// The fixture tree: an engine with an admission and a reports controller, a
// policy chart whose probe policy denies only after the window, and an
// application chart with an upstream sub-chart, a test hook and a QA fixture.
var fixture = map[string]string{
	kubeversion.Manifest:                 "k3sVersion: v1.35.10+k3s1\n",
	"tests/fixtures/variables/today.env": "SOVEREIGN_CONSUME=origin\nQA_FIXTURES_ENABLED=true\nOBJECT={\"quay.io\":\"proxy-quay\"}\nLIST=[\"b\", \"a\"]\nNUMBER=1.10\nVERSION=v1.10\nOFF=false\nON=true\n",
	"platform/kyverno/chart/Chart.yaml":  "apiVersion: v2\nname: bp-kyverno\nversion: 0.1.0\nappVersion: \"v1.20.0\"\n",
	"platform/kyverno/chart/templates/engine.yaml": `{{- range $c := list "admission-controller" "reports-controller" }}
---
apiVersion: apps/v1
kind: Deployment
metadata:
  name: kyverno-{{ $c }}
  labels: {app.kubernetes.io/part-of: kyverno, app.kubernetes.io/component: {{ $c }}}
spec:
  selector: {matchLabels: {c: {{ $c }}}}
  template:
    metadata: {labels: {c: {{ $c }}}}
    spec:
      serviceAccountName: kyverno-{{ $c }}
      containers:
        - name: kyverno
          image: registry.example/proxy-ghcr/kyverno/kyverno:v1.20.0
          args: ["--enablePolicyException=true", "--exceptionNamespace=policy-exceptions"]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRole
metadata: {name: "kyverno:{{ $c }}"}
aggregationRule:
  clusterRoleSelectors:
    - matchLabels: {rbac.kyverno.io/aggregate-to-{{ $c }}: "true"}
rules: []
{{- range $role := list (printf "kyverno:%s" $c) "view" }}
---
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRoleBinding
metadata: {name: "{{ $role }}-{{ $c }}"}
roleRef: {apiGroup: rbac.authorization.k8s.io, kind: ClusterRole, name: "{{ $role }}"}
subjects: [{kind: ServiceAccount, name: "kyverno-{{ $c }}", namespace: {{ $.Release.Namespace }}}]
{{- end }}
{{- end }}
{{- if .Values.grantPV }}
---
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRole
metadata:
  name: reports-pv-read
  labels: {rbac.kyverno.io/aggregate-to-reports-controller: "true"}
rules:
  - {apiGroups: [""], resources: [persistentvolumes], verbs: [get, list, watch]}
{{- end }}
`,
	"platform/policies/chart/Chart.yaml": "apiVersion: v2\nname: bp-policies\nversion: 0.1.0\n",
	"platform/policies/chart/templates/policies.yaml": `apiVersion: policies.kyverno.io/v1
kind: ValidatingPolicy
metadata: {name: probes}
spec:
  validationActions: [{{ if eq .Values.consume "local" }}Deny{{ else }}Audit{{ end }}]
  matchConstraints:
    resourceRules:
      - {apiGroups: [apps], apiVersions: [v1], operations: [CREATE, UPDATE], resources: [deployments]}
      - {apiGroups: [""], apiVersions: [v1], operations: [CREATE, UPDATE], resources: [pods]}
  matchConditions:
    - name: exclude-namespaces
      expression: "!(object.metadata.?namespace.orValue('') in ['kyverno'])"
  validations:
    - expression: "object.kind != 'Pod' || object.spec.containers.all(c, size(c.?livenessProbe.orValue({})) > 0 && size(c.?readinessProbe.orValue({})) > 0)"
      message: "a container of the Pod lacks a probe"
    - expression: "object.kind == 'Pod' || object.spec.template.spec.containers.all(c, size(c.?livenessProbe.orValue({})) > 0 && size(c.?readinessProbe.orValue({})) > 0)"
      message: "a container of the workload lacks a probe"
---
apiVersion: policies.kyverno.io/v1
kind: ValidatingPolicy
metadata: {name: refuses-all}
spec:
  validationActions: [{{ .Values.refusesAll }}]
  matchConstraints:
    resourceRules:
      - {apiGroups: [apps], apiVersions: [v1], operations: [CREATE, UPDATE], resources: [deployments]}
  matchConditions:
    - name: exclude-namespaces
      expression: "!(object.metadata.?namespace.orValue('') in ['kyverno'])"
  validations:
    - expression: "false"
      message: "refuses every Deployment"
---
apiVersion: policies.kyverno.io/v1
kind: ValidatingPolicy
metadata: {name: flux-labelled}
spec:
  validationActions: [Deny]
  matchConstraints:
    resourceRules:
      - {apiGroups: [apps], apiVersions: [v1], operations: [CREATE, UPDATE], resources: [deployments]}
  matchConditions:
    - name: exclude-namespaces
      expression: "!(object.metadata.?namespace.orValue('') in ['kyverno'])"
  validations:
    - expression: "'helm.toolkit.fluxcd.io/name' in object.metadata.?labels.orValue({})"
      message: "helm-controller's origin label is missing"
---
apiVersion: policies.kyverno.io/v1
kind: ValidatingPolicy
metadata: {name: local-path}
spec:
  validationActions: [Deny]
  matchConstraints:
    resourceRules:
      - {apiGroups: [""], apiVersions: [v1], operations: [CREATE, UPDATE], resources: [persistentvolumes]}
  validations:
    - expression: "true"
---
apiVersion: policies.kyverno.io/v1
kind: MutatingPolicy
metadata: {name: stamps}
spec:
  matchConstraints:
    resourceRules:
      - {apiGroups: [apps], apiVersions: [v1], operations: [CREATE, UPDATE], resources: [deployments, statefulsets]}
  matchConditions:
    - name: absent
      expression: "!('stamp' in object.spec.template.metadata.?labels.orValue({}))"
  mutations:
    - patchType: ApplyConfiguration
      applyConfiguration:
        expression: 'Object{spec: Object.spec{template: Object.spec.template{metadata: Object.spec.template.metadata{labels: {"stamp": "true"}}}}}'
{{- with .Values.exception }}
---
apiVersion: policies.kyverno.io/v1
kind: PolicyException
metadata: {name: web-probes, namespace: {{ . }}}
spec:
  policyRefs: [{name: probes, kind: ValidatingPolicy}]
  matchConditions:
    - name: scope
      expression: "object.metadata.?namespace.orValue('') == 'apps' && object.kind == 'Deployment' && object.metadata.name == 'web'"
{{- end }}
`,
	"platform/app/chart/Chart.yaml": "apiVersion: v2\nname: bp-app\nversion: 0.1.0\ndependencies:\n  - name: upstream\n    version: 0.1.0\n",
	"platform/app/chart/templates/web.yaml": `{{- define "probes" }}
          livenessProbe: {tcpSocket: {port: 80}}
          readinessProbe: {tcpSocket: {port: 80}}
{{- end }}
apiVersion: apps/v1
kind: Deployment
metadata: {name: web}
spec:
  selector: {matchLabels: {app: web}}
  template:
    metadata: {labels: {app: web}}
    spec:
      containers:
        - name: web
          image: registry.example/proxy-dockerhub/library/nginx:1.27
          {{- if .Values.webProbes }}{{ include "probes" . }}{{ end }}
---
apiVersion: v1
kind: Pod
metadata:
  name: app-test
  annotations: {helm.sh/hook: test}
spec:
  restartPolicy: Never
  containers:
    - {name: test, image: "registry.example/proxy-dockerhub/library/busybox:1.36"}
{{- with .Values.store }}
---
apiVersion: apps/v1
kind: StatefulSet
metadata: {name: store}
spec:
  serviceName: store
  updateStrategy: {{ toJson .strategy }}
  selector: {matchLabels: {app: store}}
  template:
    metadata: {labels: {{ toJson .labels }}}
    spec:
      containers:
        - {name: store, image: "registry.example/proxy-dockerhub/library/busybox:1.36"}
{{- end }}
{{- if .Values.twice }}
---
apiVersion: v1
kind: ConfigMap
metadata:
  name: twice
  labels:
    component: app
    component: twice
{{- end }}
{{- with .Values.typed }}
---
apiVersion: v1
kind: ConfigMap
metadata: {name: typed, annotations: {made: {{ now | date "20060102T150405Z" }}, random: {{ randAlphaNum 12 | quote }}}}
data:
  taken: {{ if kindIs "string" .taken }}{{ .taken | quote }}{{ else }}{{ .taken | toJson | quote }}{{ end }}
  printed: {{ .printed | quote }}
  off: {{ default "" .off | quote }}
  on: {{ default true .on | quote }}
{{- end }}
{{- if eq (toString .Values.qa) "true" }}
---
apiVersion: apps/v1
kind: Deployment
metadata: {name: qa-fixture}
spec:
  selector: {matchLabels: {app: qa}}
  template:
    metadata: {labels: {app: qa}}
    spec:
      containers:
        - {name: qa, image: "registry.example/proxy-dockerhub/library/busybox:1.36"}
{{- end }}
`,
	"platform/app/chart/charts/upstream/Chart.yaml": "apiVersion: v2\nname: upstream\nversion: 0.1.0\n",
	"platform/app/chart/charts/upstream/templates/worker.yaml": `apiVersion: apps/v1
kind: Deployment
metadata: {name: upstream-worker}
spec:
  selector: {matchLabels: {app: worker}}
  template:
    metadata: {labels: {app: worker}}
    spec:
      containers:
        - name: worker
          image: registry.example/proxy-dockerhub/library/nginx:1.27
          livenessProbe: {tcpSocket: {port: 80}}
          readinessProbe: {tcpSocket: {port: 80}}
        - name: sidecar
          image: registry.example/proxy-dockerhub/library/busybox:1.36
          {{- if .Values.sidecarProbes }}
          livenessProbe: {tcpSocket: {port: 81}}
          readinessProbe: {tcpSocket: {port: 81}}
          {{- end }}
`,
	readersFile:                                           secretList(""),
	firstDir + "/kustomization.yaml":                      "resources: [step.yaml]\n",
	firstDir + "/step.yaml":                               "apiVersion: kustomize.toolkit.fluxcd.io/v1\nkind: Kustomization\nmetadata: {name: step, namespace: flux-system}\nspec: {path: ./" + firstDir + "/step, prune: true}\n",
	firstDir + "/step/kustomization.yaml":                 "resources: [pod.yaml]\n",
	"clusters/_template/bootstrap-kit/kustomization.yaml": "resources:\n  - 01-engine.yaml\n  - 02-policies.yaml\n  - 03-app.yaml\n",
}

// kit is the HelmReleases of the fixture kit, and the Pod of the step before it;
// a case changes them.
type kit struct {
	engine, policies, app, step obj
}

func baseKit() kit {
	hr := func(name, chart, target string, values obj) obj {
		return obj{"apiVersion": "helm.toolkit.fluxcd.io/v2", "kind": "HelmRelease",
			"metadata": obj{"name": name, "namespace": "flux-system"},
			"spec": obj{"releaseName": strings.TrimPrefix(name, "bp-"), "targetNamespace": target,
				"chart": obj{"spec": obj{"chart": chart, "version": "0.1.0"}}, "values": values}}
	}
	return kit{
		engine:   hr("bp-kyverno", "bp-kyverno", "kyverno", obj{"grantPV": true}),
		policies: hr("bp-policies", "bp-policies", "kyverno", obj{"consume": "${SOVEREIGN_CONSUME:=origin}", "refusesAll": "Audit"}),
		app: hr("bp-app", "bp-app", "apps", obj{"webProbes": true, "qa": "${QA_FIXTURES_ENABLED:-false}",
			"upstream": obj{"sidecarProbes": true}}),
		step: obj{"apiVersion": "v1", "kind": "Pod", "metadata": obj{"name": "step", "namespace": "flux-system"},
			"spec": obj{"containers": []any{obj{"name": "step", "image": "registry.example/proxy-dockerhub/library/busybox:1.36",
				"livenessProbe": obj{"tcpSocket": obj{"port": 80}}, "readinessProbe": obj{"tcpSocket": obj{"port": 80}}}}}},
	}
}

// tree writes the fixture with the kit and the register, and returns its root.
func tree(t *testing.T, k kit, gaps string) (string, string) {
	t.Helper()
	root := t.TempDir()
	files := map[string]string{}
	for p, c := range fixture {
		files[p] = c
	}
	for name, hr := range map[string]obj{"01-engine.yaml": k.engine, "02-policies.yaml": k.policies, "03-app.yaml": k.app,
		"../bootstrap-secrets/step/pod.yaml": k.step} {
		b, err := json.Marshal(hr)
		if err != nil {
			t.Fatal(err)
		}
		files[filepath.Join(kitDir, name)] = string(b) + "\n"
	}
	for p, c := range files {
		path := filepath.Join(root, p)
		if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(c), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	reg := filepath.Join(root, "known-gaps.json")
	if err := os.WriteFile(reg, []byte(gaps), 0o600); err != nil {
		t.Fatal(err)
	}
	return root, reg
}

const noGaps = `{"gaps": []}`

func runOn(t *testing.T, k kit, gaps string) (int, string) {
	t.Helper()
	root, reg := tree(t, k, gaps)
	var out, errb bytes.Buffer
	code := run([]string{"-root", root, "-gaps", reg}, &out, &errb)
	return code, out.String() + errb.String()
}

func set(o obj, v any, path ...string) {
	for _, p := range path[:len(path)-1] {
		next, ok := o[p].(obj)
		if !ok {
			next = obj{}
			o[p] = next
		}
		o = next
	}
	o[path[len(path)-1]] = v
}

// lines returns the lines of the output that start with the prefix.
func lines(out, prefix string) []string {
	var got []string
	for _, l := range strings.Split(out, "\n") {
		if strings.HasPrefix(l, prefix) {
			got = append(got, l)
		}
	}
	return got
}

// A chart that vendors its upstream chart and takes a library by its path
// (bp-keycloak, SEC-221) lacks the library although charts/ is not empty; a
// library that charts/ holds, a dependency of a repository and a nested list of
// an entry name nothing.
func TestMissingLibraries(t *testing.T) {
	chartYAML := "apiVersion: v2\nname: bp-x\ndependencies:\n" +
		"  - name: upstream\n    version: \"1.0.0\"\n    repository: \"https://charts.example/repo\"\n" +
		"  # the library, by its path\n" +
		"  - name: some-lib\n    version: \"0.1.0\"\n    repository: \"file://../../some-lib/chart\"  # SEC-221\n" +
		"  - repository: 'file://../../other-lib/chart'\n    name: other-lib\n    import-values:\n      - child: a\n        parent: b\n" +
		"annotations:\n  name: not-a-dependency\n  repository: file://../../nowhere\n"
	dir := filepath.Join(t.TempDir(), "x", "chart")
	put := func(p, text string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, p)), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, p), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	put("Chart.yaml", chartYAML)
	put("charts/upstream-1.0.0.tgz", "-")
	want := filepath.Join(dir, "..", "..", "some-lib", "chart") + " " + filepath.Join(dir, "..", "..", "other-lib", "chart")
	if got := strings.Join(missingLibraries(dir, []byte(chartYAML)), " "); got != want {
		t.Fatalf("missing libraries %q, want %q", got, want)
	}
	put("charts/some-lib-0.1.0.tgz", "-")
	put("charts/other-lib/Chart.yaml", "name: other-lib\n")
	if got := missingLibraries(dir, []byte(chartYAML)); len(got) != 0 {
		t.Fatalf("missing libraries %q although charts/ holds both", got)
	}
}

func TestKit(t *testing.T) {
	t.Parallel()
	needTools(t)
	type check struct {
		name  string
		edit  func(k *kit)
		gaps  string
		code  int
		lines []string // every line that starts with "kit-policies: " and a word in capitals, in order
	}
	refusedWeb := "kit-policies: REFUSED Deployment apps/web by probes: a container of the workload lacks a probe; rendered by 03-app.yaml (release flux-system/bp-app, chart bp-app)"
	store := func(strategy, labels obj) func(k *kit) {
		return func(k *kit) { set(k.app, obj{"strategy": strategy, "labels": labels}, "spec", "values", "store") }
	}
	stamped := func(strategy string) string {
		return "kit-policies: STAMPED LATER StatefulSet apps/store (" + strategy + "; 03-app.yaml): stamps changes it at admission, and its Pods are never replaced for that; set in the chart what the policy adds to the Pod template"
	}
	cases := []check{
		{name: "the kit as it is passes: the QA fixture is off after the overlay, the test hook is not created, the origin labels are set", code: 0},
		{name: "a refused workload", edit: func(k *kit) { set(k.app, false, "spec", "values", "webProbes") }, code: 1, lines: []string{refusedWeb}},
		{name: "a sidecar of an upstream sub-chart without probes", edit: func(k *kit) { set(k.app, false, "spec", "values", "upstream", "sidecarProbes") }, code: 1,
			lines: []string{"kit-policies: REFUSED Deployment apps/upstream-worker by probes: a container of the workload lacks a probe; rendered by 03-app.yaml (release flux-system/bp-app, chart bp-app)"}},
		{name: "a workload of the step before the kit", edit: func(k *kit) {
			set(k.step, []any{obj{"name": "step", "image": "registry.example/proxy-dockerhub/library/busybox:1.36"}}, "spec", "containers")
		}, code: 1,
			lines: []string{"kit-policies: REFUSED Pod flux-system/step by probes: a container of the Pod lacks a probe; rendered by ../bootstrap-secrets (release flux-system/bootstrap-secrets, chart clusters/_template/bootstrap-secrets)"}},
		{name: "a workload an exception covers", edit: func(k *kit) {
			set(k.app, false, "spec", "values", "webProbes")
			set(k.policies, "policy-exceptions", "spec", "values", "exception")
		}, code: 0},
		{name: "an exception in a namespace the engine does not honour covers nothing", edit: func(k *kit) {
			set(k.app, false, "spec", "values", "webProbes")
			set(k.policies, "apps", "spec", "values", "exception")
		}, code: 1, lines: []string{refusedWeb}},
		{name: "a test hook of a release with tests is judged", edit: func(k *kit) { set(k.app, true, "spec", "test", "enable") }, code: 1,
			lines: []string{"kit-policies: REFUSED Pod apps/app-test by probes: a container of the Pod lacks a probe; rendered by 03-app.yaml (release flux-system/bp-app, chart bp-app)"}},
		{name: "a test hook the release's test filters exclude is not created", edit: func(k *kit) {
			set(k.app, true, "spec", "test", "enable")
			set(k.app, []any{obj{"name": "app-test", "exclude": true}}, "spec", "test", "filters")
		}, code: 0},
		{name: "a test hook a filter without exclude does not name is not created", edit: func(k *kit) {
			set(k.app, true, "spec", "test", "enable")
			set(k.app, []any{obj{"name": "other-test"}}, "spec", "test", "filters")
		}, code: 0},
		{name: "a test hook a filter without exclude names is judged", edit: func(k *kit) {
			set(k.app, true, "spec", "test", "enable")
			set(k.app, []any{obj{"name": "app-test"}, obj{"name": "other-test", "exclude": true}}, "spec", "test", "filters")
		}, code: 1,
			lines: []string{"kit-policies: REFUSED Pod apps/app-test by probes: a container of the Pod lacks a probe; rendered by 03-app.yaml (release flux-system/bp-app, chart bp-app)"}},
		{name: "a postRenderer that changes the verdict", edit: func(k *kit) {
			set(k.app, false, "spec", "values", "webProbes")
			set(k.app, []any{obj{"kustomize": obj{"patches": []any{obj{
				"target": obj{"kind": "Deployment", "name": "web"},
				"patch":  "apiVersion: apps/v1\nkind: Deployment\nmetadata: {name: web}\nspec:\n  template:\n    spec:\n      containers:\n        - name: web\n          livenessProbe: {tcpSocket: {port: 80}}\n          readinessProbe: {tcpSocket: {port: 80}}\n",
			}}}}}, "spec", "postRenderers")
		}, code: 0},
		{name: "a postRenderer target that selects by an annotation an earlier patch adds", edit: func(k *kit) {
			set(k.app, false, "spec", "values", "webProbes")
			set(k.app, []any{obj{"kustomize": obj{"patches": []any{
				obj{"patch": "apiVersion: apps/v1\nkind: Deployment\nmetadata:\n  name: web\n  annotations: {probes: added}\n"},
				obj{"target": obj{"kind": "Deployment", "annotationSelector": "probes=added"},
					"patch": "apiVersion: apps/v1\nkind: Deployment\nmetadata: {name: web}\nspec:\n  template:\n    spec:\n      containers:\n        - name: web\n          livenessProbe: {tcpSocket: {port: 80}}\n          readinessProbe: {tcpSocket: {port: 80}}\n"},
			}}}}, "spec", "postRenderers")
		}, code: 0},
		{name: "a patch the value set switches off is not applied, and is named", edit: func(k *kit) {
			set(k.app, []any{obj{"kustomize": obj{"patches": []any{
				obj{"patch": "apiVersion: apps/v1\nkind: Deployment\nmetadata:\n  name: web\n  annotations: {probes: kept}\n"},
				obj{"target": obj{"kind": "Deployment", "name": "web", "annotationSelector": "probes=removed"},
					"patch": "apiVersion: apps/v1\nkind: Deployment\nmetadata: {name: web}\nspec:\n  template:\n    spec:\n      containers:\n        - name: web\n          livenessProbe: null\n"},
			}}}}, "spec", "postRenderers")
		}, code: 0,
			lines: []string{`kit-policies: SWITCHED OFF release bp-app, postRenderer 0, patch 1: this value set gives the annotation of its target {"annotationSelector":"probes=removed","kind":"Deployment","name":"web"} another value`}},
		{name: "a policy that is not enforcing refuses nothing, the same policy denying does", edit: func(k *kit) { set(k.policies, "Deny", "spec", "values", "refusesAll") }, code: 1,
			lines: []string{
				"kit-policies: REFUSED Deployment apps/upstream-worker by refuses-all: refuses every Deployment; rendered by 03-app.yaml (release flux-system/bp-app, chart bp-app)",
				"kit-policies: REFUSED Deployment apps/web by refuses-all: refuses every Deployment; rendered by 03-app.yaml (release flux-system/bp-app, chart bp-app)",
			}},
		{name: "a kind a policy matches that its controller cannot get, list and watch", edit: func(k *kit) { set(k.engine, false, "spec", "values", "grantPV") }, code: 1,
			lines: []string{
				"kit-policies: PERMISSION ValidatingPolicy local-path: it matches /persistentvolumes; the reports-controller lacks get on /persistentvolumes (no ClusterRole of the render bound or aggregated to it grants it; the policy is never ready)",
				"kit-policies: PERMISSION ValidatingPolicy local-path: it matches /persistentvolumes; the reports-controller lacks list on /persistentvolumes (no ClusterRole of the render bound or aggregated to it grants it; the policy is never ready)",
				"kit-policies: PERMISSION ValidatingPolicy local-path: it matches /persistentvolumes; the reports-controller lacks watch on /persistentvolumes (no ClusterRole of the render bound or aggregated to it grants it; the policy is never ready)",
			}},
		{name: "an object whose labels hold a key twice", edit: func(k *kit) { set(k.app, true, "spec", "values", "twice") }, code: 1,
			lines: []string{"kit-policies: DUPLICATE KEY ConfigMap/twice: metadata.labels: component; Flux refuses the whole release; rendered by 03-app.yaml (chart bp-app)"}},
		{name: "a JSON object, a list and a boolean a chart takes in both types pass", edit: func(k *kit) {
			set(k.app, obj{"taken": "${OBJECT}", "printed": "${VERSION}", "off": "${OFF}", "on": "${ON}"}, "spec", "values", "typed")
		}, code: 0},
		{name: "a JSON object a chart prints", edit: func(k *kit) {
			set(k.app, obj{"taken": "${OBJECT}", "printed": "${OBJECT}", "off": "${OFF}", "on": "${ON}"}, "spec", "values", "typed")
		}, code: 1, lines: []string{"kit-policies: VALUE TYPE 03-app.yaml (release flux-system/bp-app): spec.values.typed.printed is a string in the kit and arrives as an object; the string renders another text: `printed: \"map[quay.io:proxy-quay]\"` stands in one of the two only"}},
		{name: "a number that loses its last digit", edit: func(k *kit) {
			set(k.app, obj{"taken": "${OBJECT}", "printed": "${NUMBER}", "off": "${OFF}", "on": "${ON}"}, "spec", "values", "typed")
		}, code: 1, lines: []string{"kit-policies: VALUE TYPE 03-app.yaml (release flux-system/bp-app): spec.values.typed.printed is a string in the kit and arrives as a number; the string renders another text: `printed: \"1.1\"` stands in one of the two only"}},
		{name: "a false a chart turns into true", edit: func(k *kit) {
			set(k.app, obj{"taken": "${LIST}", "printed": "${VERSION}", "off": "${OFF}", "on": "${OFF}"}, "spec", "values", "typed")
		}, code: 1, lines: []string{"kit-policies: VALUE TYPE 03-app.yaml (release flux-system/bp-app): spec.values.typed.on is a string in the kit and arrives as a boolean; the string renders another text: `on: \"true\"` stands in one of the two only"}},
		{name: "an object the kit itself writes and the chart prints", edit: func(k *kit) {
			set(k.app, obj{"taken": "text", "printed": obj{"a": "b"}, "off": "", "on": true}, "spec", "values", "typed")
		}, code: 1, lines: []string{"kit-policies: VALUE TYPE 03-app.yaml (release flux-system/bp-app): spec.values.typed.printed arrives as an object, and the chart prints it in Go's notation: `map[a:b]`"}},
		{name: "a suspended release is read for its types", edit: func(k *kit) {
			set(k.app, true, "spec", "suspend")
			set(k.app, obj{"taken": "text", "printed": "${OBJECT}", "off": "", "on": true}, "spec", "values", "typed")
		}, code: 1, lines: []string{"kit-policies: VALUE TYPE 03-app.yaml (release flux-system/bp-app): spec.values.typed.printed is a string in the kit and arrives as an object; the string renders another text: `printed: \"map[quay.io:proxy-quay]\"` stands in one of the two only"}},
		{name: "a set that updates OnDelete and that a policy stamps", edit: store(obj{"type": "OnDelete"}, obj{"app": "store"}), code: 1,
			lines: []string{stamped("OnDelete")}},
		{name: "a set held by a partition and that a policy stamps", edit: store(obj{"type": "RollingUpdate", "rollingUpdate": obj{"partition": 1}}, obj{"app": "store"}), code: 1,
			lines: []string{stamped("a partition of 1")}},
		{name: "a set that updates OnDelete and carries the label itself", edit: store(obj{"type": "OnDelete"}, obj{"app": "store", "stamp": "true"}), code: 0},
		{name: "a set that rolls by itself may be stamped", edit: store(obj{"type": "RollingUpdate", "rollingUpdate": obj{"partition": 0}}, obj{"app": "store"}), code: 0},
		{name: "a refusal the register names passes", edit: func(k *kit) { set(k.app, false, "spec", "values", "webProbes") },
			gaps: `{"gaps": [{"kind": "Deployment", "namespace": "apps", "name": "web", "policy": "probes", "reason": "r", "since": "2026-11-26", "retiredBy": "FND-193"}]}`, code: 0,
			lines: []string{"kit-policies: KNOWN Deployment apps/web, refused by probes, in the register (since 2026-11-26, retired by FND-193): 03-app.yaml (release flux-system/bp-app, chart bp-app)"}},
		{name: "a gap row whose object is not rendered",
			gaps: `{"gaps": [{"kind": "Deployment", "namespace": "apps", "name": "gone", "policy": "probes", "reason": "r", "since": "2026-11-26", "retiredBy": "FND-193"}]}`, code: 1,
			lines: []string{"kit-policies: GAP ROW Deployment apps/gone (probes): the render holds no such object; delete the row from tools/guards/cmd/kit-policies/known-gaps.json"}},
		{name: "a gap row whose object passes",
			gaps: `{"gaps": [{"kind": "Deployment", "namespace": "apps", "name": "web", "policy": "probes", "reason": "r", "since": "2026-11-26", "retiredBy": "FND-193"}]}`, code: 1,
			lines: []string{"kit-policies: GAP ROW Deployment apps/web (probes): the policy admits it; delete the row from tools/guards/cmd/kit-policies/known-gaps.json"}},
	}
	marked := regexp.MustCompile(`^kit-policies: (REFUSED|KNOWN|GAP ROW|PERMISSION|DUPLICATE KEY|SWITCHED OFF|VALUE TYPE|STAMPED LATER) `)
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel() // each case renders and judges a kit of its own
			k := baseKit()
			if c.edit != nil {
				c.edit(&k)
			}
			gaps := c.gaps
			if gaps == "" {
				gaps = noGaps
			}
			code, out := runOn(t, k, gaps)
			var got []string
			for _, l := range strings.Split(out, "\n") {
				if marked.MatchString(l) {
					got = append(got, l)
				}
			}
			if code != c.code || strings.Join(got, "\n") != strings.Join(c.lines, "\n") {
				t.Fatalf("exit %d, want %d\ngot lines:\n%s\nwant:\n%s\noutput:\n%s", code, c.code, strings.Join(got, "\n"), strings.Join(c.lines, "\n"), out)
			}
			// Three releases, the folder before the kit, the engine's six objects and
			// more: the render is not empty.
			if c.code == 0 && len(lines(out, "kit-policies: 4 release render(s)")) != 1 {
				t.Fatalf("the summary does not count the four releases of the fixture:\n%s", out)
			}
		})
	}
}

// A refusal names the rule of a legacy policy (source kyverno), as the CLI
// reports it, and no rule of a ValidatingPolicy: the CLI v1.20.0 fills the
// rule of such a result with the fixed word "validation". Needs no tool.
func TestRefusalLabel(t *testing.T) {
	ps, err := readPolicies(objs(t, `[
	 {"apiVersion": "kyverno.io/v1", "kind": "ClusterPolicy", "metadata": {"name": "legacy"},
	  "spec": {"rules": [{"name": "enforces", "validate": {"failureAction": "Enforce", "message": "m"}}]}},
	 {"apiVersion": "policies.kyverno.io/v1", "kind": "ValidatingPolicy", "metadata": {"name": "deny"}, "spec": {"validationActions": ["Deny"]}}]`))
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ source, policy, rule, want string }{
		{"kyverno", "legacy", "enforces", "legacy rule enforces"},
		{"kyverno", "legacy", "autogen-cronjob-enforces", "legacy rule autogen-cronjob-enforces"},
		{"KyvernoValidatingPolicy", "deny", "validation", "deny"},
		{"KyvernoValidatingPolicy", "unknown", "validation", "unknown"},
	} {
		r := result{Source: c.source, Policy: c.policy, Rule: c.rule, Result: "fail", Message: "m"}
		r.Resources = append(r.Resources, struct {
			Kind      string `json:"kind"`
			Namespace string `json:"namespace"`
			Name      string `json:"name"`
		}{"Deployment", "n", "d"})
		f, ok := ps.refusal(r)
		if !ok || f.label() != c.want {
			t.Errorf("%s %s rule %q: refusal %v labelled %q, want a refusal labelled %q", c.source, c.policy, c.rule, ok, f.label(), c.want)
		}
	}
}

func TestKitStops(t *testing.T) {
	needTools(t)
	t.Run("a CLI of another version than the engine's", func(t *testing.T) {
		k := baseKit()
		root, reg := tree(t, k, noGaps)
		chart := filepath.Join(root, "platform/kyverno/chart/Chart.yaml")
		if err := os.WriteFile(chart, []byte("apiVersion: v2\nname: bp-kyverno\nversion: 0.1.0\nappVersion: \"v1.18.0\"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		var out bytes.Buffer
		if code := run([]string{"-root", root, "-gaps", reg}, &out, &out); code != 2 || !strings.Contains(out.String(), "is not the engine's version v1.18.0") {
			t.Fatalf("exit %d, want 2 naming the version:\n%s", code, out.String())
		}
	})
	t.Run("a render with no enforcing policy", func(t *testing.T) {
		k := baseKit()
		set(k.policies, true, "spec", "suspend")
		var out bytes.Buffer
		root, reg := tree(t, k, noGaps)
		if code := run([]string{"-root", root, "-gaps", reg}, &out, &out); code != 2 || !strings.Contains(out.String(), "holds no enforcing policy") {
			t.Fatalf("exit %d, want 2:\n%s", code, out.String())
		}
	})
}

// An upstream rename: the patch's target no longer names an object, which
// kustomize applies as a no-op (AIP-204). The rule renders a release of the kit
// and applies its postRenderers, with helm, yq and kubectl and no Kyverno CLI,
// so this test runs in the acceptance job of a work package and never skips: a
// missing tool fails it.
func TestPostRendererTargetSelectsNoObject(t *testing.T) {
	for _, tool := range []string{"helm", "yq", "kubectl"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Fatalf("%s is not on PATH; this test never skips", tool)
		}
	}
	root, _ := tree(t, baseKit(), noGaps)
	charts, err := chartDirs(root)
	if err != nil {
		t.Fatal(err)
	}
	e := &env{root: root, self: root, work: t.TempDir()}
	web := obj{"target": obj{"kind": "Deployment", "name": "web"},
		"patch": "apiVersion: apps/v1\nkind: Deployment\nmetadata:\n  name: web\n  labels: {patched: \"yes\"}\n"}
	renamed := obj{"target": obj{"kind": "Deployment", "name": "web-renamed"},
		"patch": "apiVersion: apps/v1\nkind: Deployment\nmetadata:\n  name: web-renamed\n  labels: {patched: \"yes\"}\n"}
	withPatches := func(patches ...any) obj {
		k := baseKit()
		set(k.app, []any{obj{"kustomize": obj{"patches": patches}}}, "spec", "postRenderers")
		return k.app
	}
	r, err := e.render("03-app.yaml", withPatches(web), charts)
	if err != nil {
		t.Fatalf("a target that selects the Deployment web stops the render: %v", err)
	}
	patched := 0
	for _, o := range r.objects {
		if str(o["kind"]) == "Deployment" && str(dig(o, "metadata", "name")) == "web" && str(dig(o, "metadata", "labels", "patched")) == "yes" {
			patched++
		}
	}
	if patched != 1 {
		t.Fatalf("the patch whose target selects the Deployment web was not applied: %d patched object(s)", patched)
	}
	_, err = e.render("03-app.yaml", withPatches(web, renamed), charts)
	want := `03-app.yaml: the postRenderers of flux-system/bp-app: postRenderer 0, patch 1: its target {"kind":"Deployment","name":"web-renamed"} selects no rendered object`
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("error %v, want one naming the slot and the target: %s", err, want)
	}

	// A target the value set switches off passes only while the switch is the
	// one reason that it selects nothing.
	annotate := func(name, key string) obj {
		return obj{"patch": fmt.Sprintf("apiVersion: apps/v1\nkind: Deployment\nmetadata:\n  name: %s\n  annotations: {%s: other}\n", name, key)}
	}
	switched := func(name string) obj {
		return obj{"target": obj{"kind": "Deployment", "name": name, "annotationSelector": "switch=on"}, "patch": web["patch"]}
	}
	r, err = e.render("03-app.yaml", withPatches(annotate("web", "switch"), switched("web")), charts)
	if err != nil {
		t.Fatalf("a patch the value set switches off stops the render: %v", err)
	}
	for _, o := range r.objects {
		if str(dig(o, "metadata", "labels", "patched")) == "yes" {
			t.Fatalf("a patch that is switched off was applied to %v", dig(o, "metadata", "name"))
		}
	}
	for name, patches := range map[string][]any{
		"the object the target names is gone": {annotate("web", "switch"), switched("web-renamed")},
		"no patch writes the switch":          {annotate("web", "another"), switched("web")},
		"the switch comes after the target":   {switched("web"), annotate("web", "switch")},
	} {
		if _, err := e.render("03-app.yaml", withPatches(patches...), charts); err == nil || !strings.Contains(err.Error(), "selects no rendered object") {
			t.Errorf("%s: error %v, want one that the target selects no rendered object", name, err)
		}
	}
}

// The check round judges the kit at the values of one region, of the two
// regions of a pair, and with the capabilities a creation may switch on: a
// slot that renders its workload only with its key is judged nowhere else.
func TestTheCheckRoundJudgesEveryValueSet(t *testing.T) {
	b, err := os.ReadFile("../../manifests/kit-policies.json")
	if err != nil {
		t.Fatal(err)
	}
	for _, overlay := range []string{"two-region-primary.env", "two-region-secondary.env", "model-plane.env"} {
		run := regexp.MustCompile(`(?m)^ +"kit-policies [^\n]*-vars tests/fixtures/variables/today\.env -vars tests/fixtures/variables/` + regexp.QuoteMeta(overlay) + `"$`)
		if !run.Match(b) {
			t.Errorf("the manifest runs kit-policies nowhere with today.env and %s", overlay)
		}
	}
}
