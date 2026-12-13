package main

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// The folder of the chart the rule holds, in the trees the tests build.
const at = "products/cortex/chart/"

const chartYAML = "apiVersion: v2\nname: bp-cortex\nversion: 0.1.0\n"

// The Role and RoleBinding of the index process of bp-cortex: the clean shape.
const clean = `apiVersion: rbac.authorization.k8s.io/v1
kind: Role
metadata:
  name: {{ .Release.Name }}-index
  namespace: {{ .Release.Namespace }}
rules:
  # The index process reads its definitions and nothing else.
  - apiGroups: [""]
    resources: [configmaps]
    resourceNames: [{{ printf "%s-definitions" .Release.Name | quote }}]
    verbs: [get, list, watch]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata:
  name: {{ .Release.Name }}-index
  namespace: {{ .Release.Namespace }}
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: Role
  name: {{ .Release.Name }}-index
subjects:
  - kind: ServiceAccount
    name: {{ .Release.Name }}-index
`

// role is a Role whose one rule is the given text, indented as an item.
func role(rule string) string {
	return "apiVersion: rbac.authorization.k8s.io/v1\nkind: Role\nmetadata:\n  name: r\nrules:\n" + rule
}

// binding is a RoleBinding whose roleRef is the given text.
func binding(roleRef string) string {
	return "apiVersion: rbac.authorization.k8s.io/v1\nkind: RoleBinding\nmetadata:\n  name: b\n" + roleRef + "subjects:\n  - kind: ServiceAccount\n    name: s\n"
}

// needTools skips when helm or yq is missing, unless the step that runs the
// tests requires them.
func needTools(t *testing.T) {
	t.Helper()
	for _, tl := range []string{"helm", "yq"} {
		if _, err := exec.LookPath(tl); err != nil {
			if os.Getenv("PRODUCT_READS_ONLY_TOOLS") == "required" {
				t.Fatalf("%s is not on PATH", tl)
			}
			t.Skipf("%s is not on PATH", tl)
		}
	}
}

// hold makes the guard hold the given charts for the test alone.
func hold(t *testing.T, list ...string) {
	t.Helper()
	was := charts
	charts = list
	t.Cleanup(func() { charts = was })
}

// Each case is a tree: its files, the exit and what the output holds (want)
// and does not hold (not). Each rule is the one rule a case fails on.
func TestRunOnATree(t *testing.T) {
	needTools(t)
	hold(t, "products/cortex/chart")
	for _, c := range []struct {
		name  string
		files map[string]string
		code  int
		want  []string
		not   []string
	}{
		{"a chart with a ClusterRole", map[string]string{
			at + "templates/workload.yaml": clean,
			at + "templates/rbac.yaml":     "apiVersion: rbac.authorization.k8s.io/v1\nkind: ClusterRole\nmetadata:\n  name: c\nrules:\n  - apiGroups: [\"\"]\n    resources: [pods]\n    verbs: [get]\n",
		}, 1, []string{"FAIL cluster-kind products/cortex/chart with the default values: ClusterRole c: ", "1 findings in 1 renders"}, nil},
		{"a chart with a write verb", map[string]string{
			at + "templates/workload.yaml": strings.Replace(clean, "verbs: [get, list, watch]", "verbs: [get, list, watch, update]", 1),
		}, 1, []string{`FAIL write-verb products/cortex/chart with the default values: Role g-p6-index rule 1: verb "update"`, "1 findings in 1 renders"}, nil},
		{"a clean chart", map[string]string{
			at + "templates/workload.yaml": clean,
			at + "templates/NOTES.txt":     "No ClusterRole is bound.\n",
			at + "ci/render-values.yaml":   "x: 1\n",
		}, 0, []string{"product-reads-only: OK, 2 renders of 1 product charts, 4 Role, ClusterRole, RoleBinding and ClusterRoleBinding objects judged"}, []string{"FAIL"}},
		{"a write verb behind a condition the test values enable", map[string]string{
			at + "values.yaml":             "write: false\n",
			at + "ci/render-values.yaml":   "write: true\n",
			at + "templates/workload.yaml": role("  - apiGroups: [\"\"]\n    resources: [configmaps]\n    verbs:\n      - get\n      {{- if .Values.write }}\n      - create\n      {{- end }}\n"),
		}, 1, []string{`FAIL write-verb products/cortex/chart with ci/render-values.yaml: Role r rule 1: verb "create"`}, []string{"with the default values: Role"}},
		{"verbs taken from the values", map[string]string{
			at + "values.yaml":             "verbs: [get, delete]\n",
			at + "templates/workload.yaml": role("  - apiGroups: [\"\"]\n    resources: [configmaps]\n    verbs:\n      {{- toYaml .Values.verbs | nindent 6 }}\n"),
		}, 1, []string{`FAIL write-verb products/cortex/chart with the default values: Role r rule 1: verb "delete"`}, nil},
		{"a templated flow verb", map[string]string{
			at + "values.yaml":             "verb: patch\n",
			at + "templates/workload.yaml": role("  - apiGroups: [\"\"]\n    resources: [configmaps]\n    verbs: [get, {{ .Values.verb }}]  # read and patch\n"),
		}, 1, []string{`FAIL write-verb products/cortex/chart with the default values: Role r rule 1: verb "patch"`}, nil},
		{"the fetch Jobs: create and delete on batch jobs alone", map[string]string{
			at + "templates/workload.yaml": role("  - apiGroups: [batch]\n    resources: [jobs]\n    verbs: [create, get, list, watch, delete]\n"),
		}, 0, []string{"OK"}, []string{"FAIL"}},
		{"the fetch Jobs admit no other write", map[string]string{
			at + "templates/workload.yaml": role("  - apiGroups: [batch]\n    resources: [jobs]\n    verbs: [create, patch, deletecollection]\n"),
		}, 1, []string{`FAIL write-verb products/cortex/chart with the default values: Role r rule 1: verb "patch"`, `verb "deletecollection"`, "2 findings"}, []string{`verb "create"`}},
		{"create on jobs beside another resource or group is a write", map[string]string{
			at + "templates/workload.yaml": role("  - apiGroups: [batch]\n    resources: [jobs, cronjobs]\n    verbs: [create]\n  - apiGroups: [batch, \"\"]\n    resources: [jobs]\n    verbs: [delete]\n  - apiGroups: [\"\"]\n    resources: [jobs]\n    verbs: [create]\n"),
		}, 1, []string{`Role r rule 1: verb "create"`, `Role r rule 2: verb "delete"`, `Role r rule 3: verb "create"`, "3 findings"}, nil},
		{"a wildcard resource", map[string]string{
			at + "templates/workload.yaml": role("  - apiGroups: [\"\"]\n    resources: [\"*\"]\n    verbs: [get, list, watch]\n"),
		}, 1, []string{`FAIL wildcard products/cortex/chart with the default values: Role r rule 1: resources "*"`, "1 findings"}, nil},
		{"a wildcard API group", map[string]string{
			at + "templates/workload.yaml": role("  - apiGroups: [\"*\"]\n    resources: [configmaps]\n    verbs: [get]\n"),
		}, 1, []string{`FAIL wildcard products/cortex/chart with the default values: Role r rule 1: apiGroups "*"`, "1 findings"}, nil},
		{"a wildcard verb", map[string]string{
			at + "templates/workload.yaml": role("  - apiGroups: [\"\"]\n    resources: [configmaps]\n    verbs: [\"*\"]\n"),
		}, 1, []string{`FAIL wildcard products/cortex/chart with the default values: Role r rule 1: verbs "*"`, "1 findings"}, []string{"write-verb"}},
		{"the escalation verbs", map[string]string{
			at + "templates/workload.yaml": role("  - apiGroups: [rbac.authorization.k8s.io]\n    resources: [roles, serviceaccounts]\n    verbs: [get, escalate, bind, impersonate]\n"),
		}, 1, []string{`FAIL escalation-verb products/cortex/chart with the default values: Role r rule 1: verb "escalate"`, `escalation-verb products/cortex/chart with the default values: Role r rule 1: verb "bind"`, `escalation-verb products/cortex/chart with the default values: Role r rule 1: verb "impersonate"`, "3 findings"}, []string{"write-verb"}},
		{"a flow roleRef to a ClusterRole", map[string]string{
			at + "templates/workload.yaml": binding("roleRef: {apiGroup: rbac.authorization.k8s.io, kind: ClusterRole, name: admin}\n"),
		}, 1, []string{`FAIL cluster-ref products/cortex/chart with the default values: RoleBinding b: roleRef kind "ClusterRole"`, "1 findings"}, nil},
		{"a block roleRef to a ClusterRole", map[string]string{
			at + "templates/workload.yaml": binding("roleRef:\n  apiGroup: rbac.authorization.k8s.io\n  kind: ClusterRole\n  name: view\n"),
		}, 1, []string{`FAIL cluster-ref products/cortex/chart with the default values: RoleBinding b: roleRef kind "ClusterRole"`}, nil},
		{"a quoted ClusterRoleBinding", map[string]string{
			at + "templates/workload.yaml": "apiVersion: rbac.authorization.k8s.io/v1\nkind: \"ClusterRoleBinding\"\nmetadata:\n  name: crb\nroleRef: {apiGroup: rbac.authorization.k8s.io, kind: Role, name: r}\n",
		}, 1, []string{"FAIL cluster-kind products/cortex/chart with the default values: ClusterRoleBinding crb: ", "1 findings"}, nil},
		{"a ClusterRole in a List", map[string]string{
			at + "templates/workload.yaml": "apiVersion: v1\nkind: List\nitems:\n  - apiVersion: rbac.authorization.k8s.io/v1\n    kind: ClusterRole\n    metadata:\n      name: listed\n    rules: []\n",
		}, 1, []string{"FAIL cluster-kind products/cortex/chart with the default values: ClusterRole listed: "}, nil},
		{"a role in another namespace", map[string]string{
			at + "templates/workload.yaml": strings.Replace(clean, "namespace: {{ .Release.Namespace }}", "namespace: kube-system", 1),
		}, 1, []string{`FAIL other-namespace products/cortex/chart with the default values: Role g-p6-index: namespace "kube-system", not the release's "default"`, "1 findings"}, nil},
		{"a rule that cannot be read", map[string]string{
			at + "templates/workload.yaml": role("  - apiGroups: [\"\"]\n    resources: configmaps\n    verbs: []\n"),
		}, 1, []string{"FAIL unread-rule products/cortex/chart with the default values: Role r rule 1: resources is not a list of words", "FAIL unread-rule products/cortex/chart with the default values: Role r rule 1: no verb", "2 findings"}, nil},
		{"a render that fails", map[string]string{
			at + "templates/workload.yaml": clean,
			at + "ci/render-values.yaml":   "x: 1\n",
			at + "templates/stop.yaml":     "{{- if .Values.x }}{{ fail \"the test values are refused\" }}{{- end }}\n",
		}, 1, []string{"FAIL render products/cortex/chart with ci/render-values.yaml: ", "the test values are refused", "1 findings in 1 renders"}, []string{"OK"}},
		{"files outside the held chart are not judged", map[string]string{
			at + "templates/workload.yaml":               clean,
			"products/fingate/chart/Chart.yaml":          chartYAML,
			"products/fingate/chart/templates/rbac.yaml": "apiVersion: rbac.authorization.k8s.io/v1\nkind: ClusterRole\nmetadata:\n  name: c\n",
			"platform/x/chart/templates/rbac.yaml":       "kind: ClusterRoleBinding\n",
		}, 0, []string{"OK, 1 renders of 1 product charts, 2 Role"}, nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			root := t.TempDir()
			put(t, root, at+"Chart.yaml", chartYAML)
			for p, text := range c.files {
				put(t, root, p, text)
			}
			var out, errw bytes.Buffer
			if code := run([]string{"--root", root}, &out, &errw); code != c.code {
				t.Fatalf("exit %d, want %d\n%s%s", code, c.code, out.String(), errw.String())
			}
			for _, w := range c.want {
				if !strings.Contains(out.String(), w) {
					t.Errorf("output lacks %q:\n%s", w, out.String())
				}
			}
			for _, n := range c.not {
				if strings.Contains(out.String(), n) {
					t.Errorf("output holds %q:\n%s", n, out.String())
				}
			}
		})
	}
}

// A tree in which nothing can be measured is not a pass: a held chart with
// no Chart.yaml, a chart whose renders hold no object, and a missing tool.
func TestNothingMeasuredIsNotAPass(t *testing.T) {
	needTools(t)
	hold(t, "products/cortex/chart")
	for _, c := range []struct {
		name  string
		files map[string]string
		path  string
		want  string
	}{
		{"a held chart with no Chart.yaml", map[string]string{at + "templates/workload.yaml": clean}, os.Getenv("PATH"), "has no Chart.yaml: nothing was measured"},
		{"a chart that renders no object", map[string]string{at + "Chart.yaml": chartYAML, at + "templates/NOTES.txt": "nothing\n"}, os.Getenv("PATH"), "hold no object: nothing was measured"},
		{"no helm", map[string]string{at + "Chart.yaml": chartYAML, at + "templates/workload.yaml": clean}, "", "helm is not on PATH: nothing was measured"},
	} {
		t.Run(c.name, func(t *testing.T) {
			root := t.TempDir()
			for p, text := range c.files {
				put(t, root, p, text)
			}
			t.Setenv("PATH", c.path)
			var out, errw bytes.Buffer
			if code := run([]string{"--root", root}, &out, &errw); code != 2 {
				t.Fatalf("exit %d, want 2\n%s%s", code, out.String(), errw.String())
			}
			if !strings.Contains(errw.String(), c.want) {
				t.Errorf("stderr lacks %q:\n%s", c.want, errw.String())
			}
		})
	}
}

// The one admitted write: the rule of the partner registrar's Role that keeps
// the PartnerClient records, and its read of the definitions.
const (
	fingateAt     = "products/fingate/chart/"
	registrarRule = "  - apiGroups: [orgs.openova.io]\n    resources: [partnerclients]\n    verbs: [create, get, list, watch, update, delete]\n"
	readRule      = "  - apiGroups: [\"\"]\n    resources: [configmaps]\n    resourceNames: [fingate-definitions]\n    verbs: [get, watch]\n"
)

func namedRole(kind, name, rules string) string {
	return "apiVersion: rbac.authorization.k8s.io/v1\nkind: " + kind + "\nmetadata:\n  name: " + name + "\nrules:\n" + rules
}

// The registrar's rule passes only whole, in the Role fingate-registrar of
// products/fingate/chart; one word more, another role, another chart or a
// ClusterRole is a finding.
func TestTheAdmittedWrite(t *testing.T) {
	needTools(t)
	hold(t, "products/cortex/chart", "products/fingate/chart")
	exact := namedRole("Role", "fingate-registrar", registrarRule+readRule)
	for _, c := range []struct {
		name  string
		files map[string]string
		code  int
		want  []string
	}{
		{"the registrar's rule in its Role", map[string]string{fingateAt + "templates/rbac.yaml": exact},
			0, []string{"OK, 2 renders of 2 product charts, 3 Role"}},
		{"one verb more", map[string]string{fingateAt + "templates/rbac.yaml": strings.Replace(exact, "delete]", "delete, patch]", 1)},
			1, []string{`FAIL write-verb products/fingate/chart with the default values: Role fingate-registrar rule 1: verb "patch"`, "4 findings"}},
		{"one resource more", map[string]string{fingateAt + "templates/rbac.yaml": strings.Replace(exact, "[partnerclients]", "[partnerclients, secrets]", 1)},
			1, []string{`FAIL write-verb products/fingate/chart with the default values: Role fingate-registrar rule 1: verb "create"`, "3 findings"}},
		{"the rule in another Role", map[string]string{fingateAt + "templates/rbac.yaml": namedRole("Role", "fingate-api", registrarRule)},
			1, []string{`FAIL write-verb products/fingate/chart with the default values: Role fingate-api rule 1: verb "create"`, "3 findings"}},
		{"the Role in another chart", map[string]string{fingateAt + "templates/rbac.yaml": exact, at + "templates/rbac.yaml": namedRole("Role", "fingate-registrar", registrarRule)},
			1, []string{`FAIL write-verb products/cortex/chart with the default values: Role fingate-registrar rule 1: verb "delete"`, "3 findings"}},
		{"the rule in a ClusterRole", map[string]string{fingateAt + "templates/rbac.yaml": namedRole("ClusterRole", "fingate-registrar", registrarRule)},
			1, []string{"FAIL cluster-kind products/fingate/chart with the default values: ClusterRole fingate-registrar: ", `write-verb products/fingate/chart with the default values: ClusterRole fingate-registrar rule 1: verb "update"`, "4 findings"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			root := t.TempDir()
			put(t, root, at+"Chart.yaml", chartYAML)
			put(t, root, at+"templates/workload.yaml", clean)
			put(t, root, fingateAt+"Chart.yaml", "apiVersion: v2\nname: bp-fingate\nversion: 0.1.0\n")
			for p, text := range c.files {
				put(t, root, p, text)
			}
			var out, errw bytes.Buffer
			if code := run([]string{"--root", root}, &out, &errw); code != c.code {
				t.Fatalf("exit %d, want %d\n%s%s", code, c.code, out.String(), errw.String())
			}
			for _, w := range c.want {
				if !strings.Contains(out.String(), w) {
					t.Errorf("output lacks %q:\n%s", w, out.String())
				}
			}
		})
	}
}

// The charts of the repository pass, all three held: the guard measures the
// published product charts, not only the trees above.
func TestTheRepositoryCharts(t *testing.T) {
	needTools(t)
	var out, errw bytes.Buffer
	if code := run(nil, &out, &errw); code != 0 {
		t.Fatalf("exit %d, want 0\n%s%s", code, out.String(), errw.String())
	}
	if want := "of 3 product charts"; !strings.Contains(out.String(), want) {
		t.Errorf("output lacks %q:\n%s", want, out.String())
	}
}

func put(t *testing.T, root, p, text string) {
	t.Helper()
	full := filepath.Join(root, p)
	if err := os.MkdirAll(filepath.Dir(full), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}
