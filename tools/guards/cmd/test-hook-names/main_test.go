package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// object is one document of a template: a kind, its name and its hook phase
// (none when empty).
func object(kind, objectName, phase string) string {
	s := "apiVersion: v1\nkind: " + kind + "\nmetadata:\n  name: " + objectName + "\n  labels:\n    app: x\n"
	if phase != "" {
		s += "  annotations:\n    helm.sh/hook: " + phase + "\n    helm.sh/hook-weight: \"-10\"\n"
	}
	return s + "spec:\n  name: inner\n"
}

const release = "{{ .Release.Name }}-function-test"

// tree writes the files into a new Git tree and runs the guard over it.
func tree(t *testing.T, files map[string]string) (int, string) {
	t.Helper()
	root := t.TempDir()
	if _, err := git(root, "init", "-q"); err != nil {
		t.Fatal(err)
	}
	for p, text := range files {
		full := filepath.Join(root, p)
		if err := os.MkdirAll(filepath.Dir(full), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	var out strings.Builder
	code := run([]string{"-root", root}, &out, &out)
	return code, out.String()
}

func TestGuard(t *testing.T) {
	const file = "platform/a/chart/templates/tests/function-test.yaml"
	job := object("Job", release, "test")
	for title, c := range map[string]struct {
		files map[string]string
		code  int
		want  string
	}{
		"good: every hook object has its own name": {map[string]string{
			file: object("ServiceAccount", release+"-account", "test") + "---\n" + object("CiliumNetworkPolicy", release+"-egress", "test") + "---\n" + job,
		}, 0, "OK, 3 test hook objects of 1 charts"},
		"good: two charts may use one name": {map[string]string{
			file: job, "platform/b/chart/templates/tests/function-test.yaml": job,
		}, 0, "OK, 2 test hook objects of 2 charts"},
		"good: an object of the release or of another phase is no test hook": {map[string]string{
			file: job + "---\n" + object("Service", release, "") + "---\n" + object("Job", release, "pre-install,post-upgrade"),
		}, 0, "OK, 1 test hook objects"},
		"good: the shared name stands in a comment": {map[string]string{
			file: job + "---\n{{- /*\n" + object("NetworkPolicy", release, "test") + "*/ -}}\n",
		}, 0, "OK, 1 test hook objects"},
		"good: values and documents are not templates": {map[string]string{
			file: job, "platform/a/chart/values.yaml": job, "docs/x.yaml": job,
		}, 0, "OK, 1 test hook objects"},
		"bad: the policy has the Job's name": {map[string]string{
			file: object("CiliumNetworkPolicy", release, "test") + "---\n" + job,
		}, 1, "FAIL shared " + file + ":16: Job \"" + release + "\" has the name of the CiliumNetworkPolicy at " + file + ":4"},
		"bad: in two files of the chart": {map[string]string{
			file: job, "platform/a/chart/templates/policy.yaml": object("NetworkPolicy", release, `"test"`),
		}, 1, "FAIL shared " + file},
		"bad: two objects of one kind": {map[string]string{
			file: job + "---\n" + job,
		}, 1, "FAIL shared"},
		"bad: other quotes, spaces and phases": {map[string]string{
			file: job + "---\n" + object("Role", `"{{.Release.Name}}-function-test"`, `"post-install, test"`),
		}, 1, "FAIL shared"},
		"bad: the old name of the phase": {map[string]string{
			file: job + "---\n" + object("Role", release, "test-success"),
		}, 1, "FAIL shared"},
		"bad: a variable holds the name": {map[string]string{
			file: "{{- $test := printf \"%s-function-test\" .Release.Name | trunc 63 | trimSuffix \"-\" }}\n" + object("Role", "{{ $test }}", "test") + "---\n" + job,
		}, 1, "FAIL shared"},
		"bad: a variable of a variable": {map[string]string{
			file: "{{- $r := .Release.Name -}}\n{{- $test := printf \"%s-%s\" $r \"function-test\" }}\n" + object("Role", "{{ $test }}", "test") + "---\n" + job,
		}, 1, "FAIL shared"},
		"bad: a hook object without a name": {map[string]string{
			file: job + "---\n" + strings.Replace(job, "  name: "+release+"\n", "", 1),
		}, 1, "FAIL unnamed"},
		"no test hook at all measures nothing": {map[string]string{
			"platform/a/chart/templates/x.yaml": object("Service", "x", ""),
		}, 2, "nothing was measured"},
	} {
		code, out := tree(t, c.files)
		if code != c.code || !strings.Contains(out, c.want) {
			t.Errorf("%s: want exit %d with %q, got %d:\n%s", title, c.code, c.want, code, out)
		}
	}
}

// A variable set from itself must not hang the guard.
func TestResolveEnds(t *testing.T) {
	if got := resolve("{{ $a }}", map[string]string{"$a": `printf "x%s" $a`}); !strings.HasPrefix(got, "x") {
		t.Errorf("got %q", got)
	}
}
