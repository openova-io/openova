package main

import (
	"bytes"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

const listHead = "| Reader | Secrets | Verbs | What for |\n|---|---|---|---|\n"

func secretList(lines string) string {
	return "# Security\n" + readersBegin + "\n" + listHead + lines + readersEnd + "\n"
}

// rights is a release with one role and its binding.
func rights(t *testing.T, bindingKind, namespace, subject, rules string) release {
	t.Helper()
	roleKind, ns := "Role", namespace
	if bindingKind == "ClusterRoleBinding" {
		roleKind, ns = "ClusterRole", ""
	}
	subjectNS, name, _ := strings.Cut(subject, "/")
	return release{file: "slot.yaml", objects: objs(t, `[
		{"kind": "`+roleKind+`", "metadata": {"name": "r", "namespace": "`+ns+`"}, "rules": [`+rules+`]},
		{"kind": "`+bindingKind+`", "metadata": {"name": "b", "namespace": "`+ns+`"}, "roleRef": {"kind": "`+roleKind+`", "name": "r"},
		 "subjects": [{"kind": "ServiceAccount", "name": "`+name+`", "namespace": "`+subjectNS+`"}]}]`)}
}

func TestReadersAreComparedWithTheList(t *testing.T) {
	const (
		all     = `{"apiGroups": [""], "resources": ["secrets"], "verbs": ["get", "list", "watch"]}`
		star    = `{"apiGroups": ["*"], "resources": ["*"], "verbs": ["*"]}`
		one     = `{"apiGroups": [""], "resources": ["secrets"], "resourceNames": ["tenant-an-organization-kubeconfig"], "verbs": ["get"]}`
		oneList = `{"apiGroups": [""], "resources": ["secrets"], "resourceNames": ["tenant-an-organization-kubeconfig"], "verbs": ["get", "list"]}`
		write   = `{"apiGroups": [""], "resources": ["secrets"], "verbs": ["create", "patch"]}`
	)
	everywhere := func(rules string) release { return rights(t, "ClusterRoleBinding", "", "reader/reader", rules) }
	inside := func(rules string) release {
		return rights(t, "RoleBinding", anOrganization, "org-services/provisioning", rules)
	}
	person := release{file: "slot.yaml", objects: objs(t, `[{"kind": "ClusterRole", "metadata": {"name": "tier-admin"}, "rules": [`+all+`]}]`)}
	const (
		everyLine = "| `reader/reader` | all | get list watch | x |\n"
		oneLine   = "| `org-services/provisioning` | `tenant-<slug>-kubeconfig` | get | x |\n"
	)
	for _, c := range []struct {
		name    string
		in      release
		list    string
		partial bool   // the sources do not hold the whole tree
		want    string // part of the one finding; "" = none
	}{
		{name: "a listed reader of every namespace", in: everywhere(all), list: everyLine},
		{name: "a reader of every namespace without its line", in: everywhere(all), want: "SECRET READER reader/reader may get list watch every Secret"},
		{name: "a rule on everything reads Secrets", in: everywhere(star), want: "SECRET READER reader/reader"},
		{name: "a right to write reads nothing", in: everywhere(write)},
		{name: "a listed reader of one Secret", in: inside(one), list: oneLine},
		{name: "a reader of one Secret without its line", in: inside(one), want: "SECRET READER org-services/provisioning may get the Secrets tenant-<slug>-kubeconfig"},
		{name: "one more verb than the line", in: inside(oneList), list: oneLine, want: "says get"},
		{name: "one more verb than the line, at other values", in: inside(oneList), list: oneLine, partial: true, want: "says get"},
		{name: "a namespace of the platform is no Organization's", in: rights(t, "RoleBinding", "flux-system", "a/b", all)},
		{name: "a role people get", in: person, want: "SECRET READER role tier-admin may get list watch"},
		{name: "a listed role people get", in: person, list: "| `role tier-admin` | all | get list watch | x |\n"},
		{name: "a line without a right", in: everywhere(write), list: everyLine, want: "SECRET READER LINE reader/reader"},
		{name: "a line without a right, at other values", in: everywhere(write), list: everyLine, partial: true},
		{name: "a line with a verb too many", in: inside(one), list: strings.Replace(oneLine, "| get |", "| get list |", 1), want: "says get list"},
	} {
		t.Run(c.name, func(t *testing.T) {
			root := t.TempDir()
			writeList(t, root, secretList(c.list))
			lines, err := readReaders(root)
			if err != nil {
				t.Fatal(err)
			}
			got, _ := checkReaders([]release{c.in}, lines, !c.partial)
			if c.want == "" && len(got) != 0 || c.want != "" && (len(got) != 1 || !strings.Contains(got[0], c.want)) {
				t.Errorf("findings %q, want %q", got, c.want)
			}
		})
	}

	// The right by name replaced by one on every Secret: the new right has no
	// line, and the line has no right.
	root := t.TempDir()
	writeList(t, root, secretList(oneLine))
	lines, err := readReaders(root)
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := checkReaders([]release{inside(all)}, lines, true); len(got) != 2 {
		t.Errorf("a right widened from one Secret to all: %q, want two findings", got)
	}
}

// Two charts of Applications are rendered under one release name, so their Roles
// can have one name: each binding means the Role of its own chart.
func TestTwoReleasesWithRolesOfOneName(t *testing.T) {
	rule := func(name string) string {
		return `{"apiGroups": [""], "resources": ["secrets"], "resourceNames": ["` + name + `"], "verbs": ["get"]}`
	}
	first := rights(t, "RoleBinding", anOrganization, anOrganization+"/birth", rule("first"))
	second := rights(t, "RoleBinding", anOrganization, anOrganization+"/birth", rule("second"))
	list := []readerLine{{"<slug>/birth", "first", "get"}, {"<slug>/birth", "second", "get"}}
	if got, readers := checkReaders([]release{first, second}, list, true); len(got) != 0 || readers != 1 {
		t.Errorf("%d reader(s), findings %q; want one reader and no finding", readers, got)
	}
}

func writeList(t *testing.T, root, text string) {
	t.Helper()
	path := filepath.Join(root, readersFile)
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestAListThatCannotBeReadIsRefused(t *testing.T) {
	good := "| `a/b` | all | get | x |\n"
	for name, text := range map[string]string{
		"no marks":               listHead + good,
		"no end":                 readersBegin + "\n" + listHead + good,
		"a cell missing":         secretList("| `a/b` | all | get |\n"),
		"no Secret named":        secretList("| `a/b` |  | get | x |\n"),
		"a verb that is none":    secretList("| `a/b` | all | read | x |\n"),
		"verbs in another order": secretList("| `a/b` | all | list get | x |\n"),
		"no purpose":             secretList("| `a/b` | all | get |  |\n"),
		"a reader twice":         secretList(good + good),
	} {
		root := t.TempDir()
		writeList(t, root, text)
		if lines, err := readReaders(root); err == nil {
			t.Errorf("%s: read as %v", name, lines)
		}
	}
	if _, err := readReaders(t.TempDir()); err == nil {
		t.Error("a tree without the document has a list")
	}
}

// The templates of the organization controller, as they stand in this tree,
// give the provisioning service the kubeconfig of the Organization by name, once
// in its namespace and once in flux-system, the organization controller its three
// Secrets by name, and nobody another Secret.
func TestTheRightsOfTheOrganizationControllersTemplatesAreRead(t *testing.T) {
	needTools(t)
	root, err := gitTop(".")
	if err != nil {
		t.Fatal(err)
	}
	e := &env{root: root}
	tree, err := e.organizationRights()
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, r := range secretRights(tree) {
		got = append(got, strings.Join([]string{r.subject, r.scope, r.names, r.verbs}, " | "))
	}
	sort.Strings(got)
	const controller = "catalyst-system/catalyst-organization-controller | "
	want := controller + "<field> | <field> | get\n" + controller + "<slug> | ghcr-pull | get\n" +
		controller + "flux-system | tenant-<slug>-kubeconfig | get\n" +
		"org-services/provisioning | <slug> | tenant-<slug>-kubeconfig | get\norg-services/provisioning | flux-system | tenant-<slug>-kubeconfig | get"
	if strings.Join(got, "\n") != want {
		t.Errorf("rights:\n%s\nwant:\n%s", strings.Join(got, "\n"), want)
	}
}

// The whole guard: a role and its binding that Flux applies from
// clusters/_template beside the releases need their line, at every value set.
func TestARoleBesideTheReleasesNeedsItsLine(t *testing.T) {
	needTools(t)
	root, reg := tree(t, baseKit(), noGaps)
	const rbac = `apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRole
metadata: {name: beside}
rules:
  - {apiGroups: [""], resources: [secrets], verbs: [get]}
---
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRoleBinding
metadata: {name: beside}
roleRef: {apiGroup: rbac.authorization.k8s.io, kind: ClusterRole, name: beside}
subjects: [{kind: ServiceAccount, name: beside, namespace: a}]
`
	if err := os.WriteFile(filepath.Join(root, templateDir, "beside-rbac.yaml"), []byte(rbac), 0o600); err != nil {
		t.Fatal(err)
	}
	const finding = "SECRET READER a/beside may get every Secret"
	for _, args := range [][]string{nil, {"-vars", "tests/fixtures/variables/today.env"}} {
		var out bytes.Buffer
		if code := run(append([]string{"-root", root, "-gaps", reg}, args...), &out, &out); code != 1 || !strings.Contains(out.String(), finding) {
			t.Errorf("%v: exit %d, want 1 and %q:\n%s", args, code, finding, out.String())
		}
	}
}

// The whole guard: a chart that the kit does not install is an Application's,
// and a Role in it that reads Secrets is refused until its line is written.
func TestAChartOfAnApplicationNeedsItsLine(t *testing.T) {
	needTools(t)
	root, reg := tree(t, baseKit(), noGaps)
	dir := filepath.Join(root, "platform", "late", "chart")
	if err := os.MkdirAll(filepath.Join(dir, "templates"), 0o750); err != nil {
		t.Fatal(err)
	}
	for name, text := range map[string]string{
		"Chart.yaml": "apiVersion: v2\nname: bp-late\nversion: 0.1.0\n",
		"templates/rbac.yaml": `apiVersion: rbac.authorization.k8s.io/v1
kind: Role
metadata: {name: "{{ .Release.Name }}-reader"}
rules:
  - {apiGroups: [""], resources: [configmaps, secrets], verbs: [get, list]}
---
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata: {name: "{{ .Release.Name }}-reader"}
roleRef: {apiGroup: rbac.authorization.k8s.io, kind: Role, name: "{{ .Release.Name }}-reader"}
subjects: [{kind: ServiceAccount, name: "{{ .Release.Name }}", namespace: "{{ .Release.Namespace }}"}]
`,
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	judge := func(args ...string) (int, string) {
		var out, errw bytes.Buffer
		code := run(append([]string{"-root", root, "-gaps", reg}, args...), &out, &errw)
		return code, out.String() + errw.String()
	}
	const finding = "SECRET READER <slug>/<application> may get list every Secret"
	if code, out := judge(); code != 1 || !strings.Contains(out, finding) {
		t.Errorf("without the line: exit %d, want 1 and %q:\n%s", code, finding, out)
	}
	// Another value set judges the kit alone.
	if code, out := judge("-vars", "tests/fixtures/variables/today.env"); code != 0 {
		t.Errorf("a named value set: exit %d, want 0:\n%s", code, out)
	}
	writeList(t, root, secretList("| `<slug>/<application>` | all | get list | x |\n"))
	if code, out := judge(); code != 0 {
		t.Errorf("with the line: exit %d, want 0:\n%s", code, out)
	}
	writeList(t, root, "# Security\n")
	if code, out := judge(); code != 2 || !strings.Contains(out, "has no list") {
		t.Errorf("without a list: exit %d, want 2:\n%s", code, out)
	}
}
