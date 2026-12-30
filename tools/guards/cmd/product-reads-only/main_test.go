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

// The spawner of the agent workspace as ADR-0051 admits it, beside the
// workspace that talks to a person.
const (
	agenityAt   = "products/agenity/chart/"
	spawnerRule = "  - apiGroups: [\"\"]\n    resources: [pods]\n    verbs: [create, get, list, watch, delete]\n"
	workspace   = "apiVersion: apps/v1\nkind: StatefulSet\nmetadata:\n  name: workspace\nspec:\n  template:\n    spec:\n      serviceAccountName: agenity\n      containers: [{name: main}]\n"
	spawner     = "apiVersion: apps/v1\nkind: Deployment\nmetadata:\n  name: spawner\nspec:\n  template:\n    spec:\n      serviceAccountName: bp-agenity-pods\n      containers: [{name: main}]\n"
	spawnerBind = "apiVersion: rbac.authorization.k8s.io/v1\nkind: RoleBinding\nmetadata:\n  name: spawner\nroleRef: {apiGroup: rbac.authorization.k8s.io, kind: Role, name: spawner}\nsubjects:\n  - kind: ServiceAccount\n    name: bp-agenity-pods\n"
)

// The chart of the agent workspace holds the one Role of the record, whole, and
// only a separate workload holds it; without the Role it passes too.
func TestTheSpawnersRole(t *testing.T) {
	needTools(t)
	hold(t, "products/agenity/chart")
	const with = " products/agenity/chart with the default values: "
	const doc = "---\n"
	theRole := namedRole("Role", "spawner", spawnerRule)
	exact := theRole + doc + spawnerBind + doc + spawner
	swap := func(old, repl string) string {
		if !strings.Contains(exact, old) {
			t.Fatalf("the chart of the test lacks %q", old)
		}
		return strings.Replace(exact, old, repl, 1)
	}
	for _, c := range []struct {
		name string
		text string
		code int
		want []string
	}{
		{"no Role at all", spawner, 0, []string{"OK, 1 renders of 1 product charts, 0 Role"}},
		{"the Role of the record", exact, 0, []string{"OK, 1 renders of 1 product charts, 2 Role"}},
		{"one verb more", swap("delete]", "delete, patch]"), 1, []string{"FAIL exact-role" + with + "Role spawner: ", "1 findings"}},
		{"one verb less", swap("watch, delete]", "watch]"), 1, []string{"FAIL exact-role" + with + "Role spawner: ", "1 findings"}},
		{"one resource more", swap("[pods]", "[pods, secrets]"), 1, []string{"FAIL exact-role" + with, "1 findings"}},
		{"a subresource", swap("[pods]", "[pods, pods/log]"), 1, []string{"FAIL exact-role" + with, "1 findings"}},
		{"one API group more", swap("apiGroups: [\"\"]", "apiGroups: [\"\", apps]"), 1, []string{"FAIL exact-role" + with, "1 findings"}},
		{"a rule that only reads beside it", swap(spawnerRule, spawnerRule+readRule), 1, []string{"FAIL exact-role" + with, "1 findings"}},
		{"a Role that only reads", swap(spawnerRule, readRule), 1, []string{"FAIL exact-role" + with, "1 findings"}},
		{"a second Role", exact + doc + namedRole("Role", "other", spawnerRule), 1, []string{"FAIL exact-role" + with + "the chart: 2 Roles and 1 RoleBindings", "1 findings"}},
		{"a second Role in a List", exact + doc + "apiVersion: v1\nkind: List\nitems:\n  - kind: Role\n    metadata: {name: other}\n    rules: [{apiGroups: [\"\"], resources: [pods], verbs: [create, delete, get, list, watch]}]\n", 1, []string{"FAIL exact-role" + with + "the chart: 2 Roles", "1 findings"}},
		{"a role for the whole cluster", swap(theRole, namedRole("ClusterRole", "spawner", spawnerRule)), 1, []string{"FAIL cluster-kind" + with + "ClusterRole spawner: "}},
		{"a binding for the whole cluster", swap("kind: RoleBinding", "kind: ClusterRoleBinding"), 1, []string{"FAIL cluster-kind" + with + "ClusterRoleBinding spawner: ", "1 findings"}},
		{"a binding to a ClusterRole", swap("kind: Role, name: spawner", "kind: ClusterRole, name: edit"), 1, []string{"FAIL cluster-ref" + with + "RoleBinding spawner: "}},
		{"a binding to a Role the chart does not hold", swap("kind: Role, name: spawner", "kind: Role, name: elsewhere"), 1, []string{"FAIL separate-holder" + with + `RoleBinding spawner: the Role "elsewhere" is not in the chart`, "1 findings"}},
		{"the account of the workspace", swap("    name: bp-agenity-pods\n", "    name: agenity\n"), 1, []string{"FAIL separate-holder" + with + `RoleBinding spawner: the account "agenity" never holds the Role`, "1 findings"}},
		{"the account of the sign-in gate", swap("    name: bp-agenity-pods\n", "    name: {{ .Release.Name }}-gate\n"), 1, []string{`the account "g-p6-gate" never holds the Role`, "1 findings"}},
		{"a second subject", twoSubjects(spawnerBind) + doc + theRole + doc + spawner, 1, []string{"FAIL separate-holder" + with + "RoleBinding spawner: 2 subjects", "2 findings"}},
		{"every account of the namespace", swap("  - kind: ServiceAccount\n    name: bp-agenity-pods\n", "  - kind: Group\n    name: system:serviceaccounts\n"), 1, []string{`the subject Group "system:serviceaccounts" is no service account`, "1 findings"}},
		{"an account of another namespace", swap("    name: bp-agenity-pods\n", "    name: bp-agenity-pods\n    namespace: elsewhere\n"), 1, []string{"is no service account of the release's namespace", "1 findings"}},
		{"an account the admission policy would not know", strings.ReplaceAll(exact, "bp-agenity-pods", "spawner-pods"), 1, []string{"FAIL separate-holder" + with + `RoleBinding spawner: the account "spawner-pods" is not "bp-agenity-pods"`, "1 findings"}},
		{"a second workload under the account", exact + doc + strings.Replace(spawner, "name: spawner\n", "name: screen\n", 1), 1, []string{`the account "bp-agenity-pods" runs ["Deployment spawner" "Deployment screen"], not one separate workload`, "1 findings"}},
		{"a StatefulSet under the account", swap("kind: Deployment", "kind: StatefulSet"), 1, []string{`runs ["StatefulSet spawner"], not one separate workload`, "1 findings"}},
		{"no workload under the account", swap(doc+spawner, ""), 1, []string{`the account "bp-agenity-pods" runs [], not one separate workload`, "1 findings"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			root := t.TempDir()
			put(t, root, agenityAt+"Chart.yaml", "apiVersion: v2\nname: bp-agenity\nversion: 0.1.0\n")
			put(t, root, agenityAt+"templates/statefulset.yaml", workspace)
			put(t, root, agenityAt+"templates/spawner.yaml", c.text)
			expect(t, root, c.code, c.want)
		})
	}
}

// twoSubjects adds a second subject to a binding.
func twoSubjects(bind string) string { return bind + "  - kind: ServiceAccount\n    name: agenity\n" }

// A grant behind a switch that no value set turns on was not judged, so it is a
// finding; a value set of the ci folder that renders it settles that.
func TestAGrantNoValueSetRenders(t *testing.T) {
	needTools(t)
	hold(t, "products/agenity/chart")
	root := t.TempDir()
	put(t, root, agenityAt+"Chart.yaml", "apiVersion: v2\nname: bp-agenity\nversion: 0.1.0\n")
	put(t, root, agenityAt+"values.yaml", "spawner: false\n")
	put(t, root, agenityAt+"templates/statefulset.yaml", workspace)
	put(t, root, agenityAt+"templates/spawner.yaml", "{{- if .Values.spawner }}\n"+namedRole("Role", "spawner", spawnerRule)+"---\n"+spawnerBind+"---\n"+spawner+"{{- end }}\n")
	expect(t, root, 1, []string{"FAIL unseen-grant products/agenity/chart: templates/spawner.yaml line 3 (kind: Role): no value set renders it", "templates/spawner.yaml line 12 (kind: RoleBinding): ", "5 findings"})
	put(t, root, agenityAt+"ci/spawner-values.yaml", "spawner: true\n")
	expect(t, root, 0, []string{"OK, 2 renders of 1 product charts, 2 Role"})
}

// Where a grant can stand that no render shows. Each row is found, and none is
// found once a value set of the ci folder turns the switch on.
func TestWhatNoValueSetRenders(t *testing.T) {
	needTools(t)
	hold(t, "products/cortex/chart")
	const (
		file   = "templates/workload.yaml"
		more   = "  - apiGroups: [\"\"]\n    resources: [secrets]\n    verbs: [get]\n"
		second = "---\napiVersion: rbac.authorization.k8s.io/v1\nkind: Role\nmetadata:\n  name: second\nrules:\n" + more
	)
	on := func(text string) string { return "{{- if .Values.more }}\n" + text + "{{- end }}\n" }
	inRole := func(text string) string {
		return strings.Replace(clean, "---\n", text+"---\n", 1)
	}
	for _, c := range []struct {
		name  string
		files map[string]string
		want  string
	}{
		{"a grant in a named template", map[string]string{
			file: clean + on("{{ include \"more\" . }}\n"), "templates/_more.tpl": "{{- define \"more\" }}\n" + second + "{{- end }}\n"},
			"templates/_more.tpl line 4 (kind: Role)"},
		{"a kind from a value", map[string]string{
			"values.yaml": "more: false\nkind: Role\n", file: clean + on(strings.Replace(second, "kind: Role", "kind: {{ .Values.kind }}", 1))},
			file + " line 28 (a kind the template computes)"},
		{"half a kind from the template", map[string]string{
			file: clean + on(strings.Replace(second, "kind: Role", "kind: Cluster{{ \"Role\" }}", 1))},
			file + " line 28 (a kind the template computes)"},
		{"a grant written by a function", map[string]string{
			file: clean + on("---\n{{ dict \"apiVersion\" \"rbac.authorization.k8s.io/v1\" \"kind\" \"Role\" \"metadata\" (dict \"name\" \"second\") | toYaml }}\n")},
			file + " line 27 (a grant in the template language)"},
		{"a second Role in a template that renders one", map[string]string{file: clean + on(second)},
			file + " line 28 (kind: Role)"},
		{"a second rule in a rendered Role", map[string]string{file: inRole(on(more))},
			file + " line 15 (verbs:)"},
		{"a verb in a rendered rule", map[string]string{file: inRole("  - apiGroups: [\"\"]\n    resources: [pods]\n    verbs:\n      - get\n" + on("      - list\n"))},
			file + " line 16 (a branch inside a grant)"},
		{"the other side of a switch", map[string]string{
			file: inRole("{{- if not .Values.more }}\n  # nothing more\n{{- else if .Values.more }}\n" + more + "{{- end }}\n")},
			file + " line 17 (verbs:)"},
	} {
		t.Run(c.name, func(t *testing.T) {
			root := t.TempDir()
			put(t, root, at+"Chart.yaml", chartYAML)
			put(t, root, at+"values.yaml", "more: false\n")
			for p, text := range c.files {
				put(t, root, at+p, text)
			}
			expect(t, root, 1, []string{"FAIL unseen-grant products/cortex/chart: " + c.want + ": no value set renders it"})
			put(t, root, at+"ci/more-values.yaml", "more: true\n")
			var out, errw bytes.Buffer
			run([]string{"--root", root}, &out, &errw)
			if strings.Contains(out.String(), "unseen-grant") || errw.Len() != 0 {
				t.Errorf("with the switch on in a value set:\n%s%s", out.String(), errw.String())
			}
		})
	}
}

// expect runs the guard on a tree and holds its exit and what it says.
func expect(t *testing.T, root string, code int, want []string) {
	t.Helper()
	var out, errw bytes.Buffer
	if got := run([]string{"--root", root}, &out, &errw); got != code {
		t.Fatalf("exit %d, want %d\n%s%s", got, code, out.String(), errw.String())
	}
	for _, w := range want {
		if !strings.Contains(out.String(), w) {
			t.Errorf("output lacks %q:\n%s", w, out.String())
		}
	}
}

// The charts of the repository pass, all four held: the guard measures the
// published product charts, not only the trees above.
func TestTheRepositoryCharts(t *testing.T) {
	needTools(t)
	var out, errw bytes.Buffer
	if code := run(nil, &out, &errw); code != 0 {
		t.Fatalf("exit %d, want 0\n%s%s", code, out.String(), errw.String())
	}
	if want := "of 4 product charts"; !strings.Contains(out.String(), want) {
		t.Errorf("output lacks %q:\n%s", want, out.String())
	}
}

// The chart of the agent workspace is judged with its spawner switched on: the
// one Role of the record and its binding are in a render, and pass.
func TestTheSpawnerOfTheRepositoryIsRendered(t *testing.T) {
	needTools(t)
	dir := filepath.Join("..", "..", "..", "..", "products", "agenity", "chart")
	docs, err := render(dir, filepath.Join("ci", "agent-pods-values.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	exact, grants := exactRoles["products/agenity/chart"], 0
	found := judgeHolder(docs, exact)
	for _, o := range docs {
		f, n := judge(o, nil, exact)
		found, grants = append(found, f...), grants+n
	}
	if grants != 2 || len(found) != 0 {
		t.Errorf("%d grant objects, want the Role and its RoleBinding; findings %v", grants, found)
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
