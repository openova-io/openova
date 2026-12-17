package main

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// observed is a base Workspace as the packs ship it.
const observed = `# a comment
apiVersion: opentofu.m.upbound.io/v1beta1
kind: Workspace
metadata:
  name: sovereign-base
  namespace: catalyst-infra
  labels:
    compose.openova.io/workspace-class: base
  annotations:
    crossplane.io/external-name: sovereign-base
spec:
  managementPolicies: ["Observe"]
  forProvider:
    source: Remote
`

// other is a Workspace of another class, managed on purpose.
const other = `apiVersion: opentofu.m.upbound.io/v1beta1
kind: Workspace
metadata:
  name: tenant-a
  labels:
    compose.openova.io/workspace-class: tenant
spec:
  managementPolicies: ["*"]
`

// write puts the files into a new Git work tree, tracks them and returns its folder.
func write(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for rel, text := range files {
		p := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, args := range [][]string{{"init", "-q"}, {"add", "--", "."}} {
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...) // #nosec G204 -- the test's own temporary folder
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	return dir
}

func runOn(t *testing.T, files map[string]string) (int, string) {
	t.Helper()
	dir := write(t, files)
	var stdout, stderr bytes.Buffer
	code := run([]string{"--root", dir}, &stdout, &stderr)
	return code, stdout.String() + stderr.String()
}

func TestObservedBasePasses(t *testing.T) {
	code, out := runOn(t, map[string]string{
		"infra/providers/a/workspaces/base.yaml": observed,
		"infra/providers/b/workspaces/base.yml":  strings.Replace(observed, `["Observe"]`, "\n    - Observe # only reads", 1),
		"clusters/x/tenant.yaml":                 "kind: ConfigMap\n---\n" + other,
		// A fixture of the admission suite holds a managed base on purpose.
		"platform/kyverno-policies/chart/tests/w/resources.yaml": strings.Replace(observed, `["Observe"]`, `["*"]`, 1),
		"core/x/testdata/base.yaml":                              strings.Replace(observed, `["Observe"]`, `["*"]`, 1),
		"README.md":                                              "managementPolicies: [\"*\"]\n",
	})
	want := "check-base-workspace-observe: ok; 2 base Workspaces, each [Observe] with no window"
	if code != 0 || strings.TrimSpace(out) != want {
		t.Fatalf("exit %d, output:\n%s\nwant exit 0 and:\n%s", code, out, want)
	}
}

func TestEveryRuleCanFail(t *testing.T) {
	cases := []struct {
		name, text, want string
	}{
		{"managed", strings.Replace(observed, `["Observe"]`, `["Observe", "Create", "Update", "LateInitialize"]`, 1), "managementPolicies [Observe Create Update LateInitialize]"},
		{"everything", strings.Replace(observed, `["Observe"]`, `["*"]`, 1), "managementPolicies [*]"},
		{"empty", strings.Replace(observed, `["Observe"]`, `[]`, 1), "managementPolicies []"},
		{"block list", strings.Replace(observed, `["Observe"]`, "\n  - Observe\n  - Update", 1), "managementPolicies [Observe Update]"},
		{"no policies", strings.Replace(observed, "  managementPolicies: [\"Observe\"]\n", "", 1), "has no managementPolicies"},
		{"commented out", strings.Replace(observed, "  managementPolicies:", "  # managementPolicies:", 1), "has no managementPolicies"},
		{"templated", strings.Replace(observed, `["Observe"]`, "{{ .Values.policies }}", 1), "not a literal list"},
		{"open flow list", strings.Replace(observed, `["Observe"]`, `["Observe",`, 1), "not a literal list"},
		{"window", strings.Replace(observed, "    crossplane.io/external-name", "    catalyst.openova.io/maintenance-window-until: \"2026-12-17T08:00:00Z\"\n    crossplane.io/external-name", 1), "carries the annotation catalyst.openova.io/maintenance-window-until"},
		{"by name only", strings.Replace(strings.Replace(observed, "workspace-class: base", "workspace-class: tenant", 1), `["Observe"]`, `["*"]`, 1), "managementPolicies [*]"},
		{"by label only", strings.Replace(strings.Replace(observed, "  name: sovereign-base", "  name: renamed", 1), `["Observe"]`, `["*"]`, 1), "managementPolicies [*]"},
		{"quoted", strings.Replace(strings.Replace(observed, "kind: Workspace", "kind: \"Workspace\"", 1), `["Observe"]`, `['*']`, 1), "managementPolicies [*]"},
		{"second document", other + "---\n" + strings.Replace(observed, `["Observe"]`, `["*"]`, 1), "(document 2)"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			code, out := runOn(t, map[string]string{
				"infra/providers/a/workspaces/base.yaml": observed,
				"clusters/x/base.yaml":                   c.text,
			})
			if code != 1 || !strings.Contains(out, "FAIL, clusters/x/base.yaml") || !strings.Contains(out, c.want) {
				t.Fatalf("exit %d, output:\n%s\nwant exit 1 and a finding on clusters/x/base.yaml with %q", code, out, c.want)
			}
		})
	}
}

func TestNotABase(t *testing.T) {
	for name, text := range map[string]string{
		"another kind":  strings.Replace(observed, "kind: Workspace", "kind: Release", 1),
		"another group": strings.Replace(observed, "opentofu.m.upbound.io/v1beta1", "example.io/v1", 1),
		"nested kind":   strings.Replace(observed, "kind: Workspace", "spec2:\n  kind: Workspace", 1),
	} {
		t.Run(name, func(t *testing.T) {
			text = strings.Replace(text, `["Observe"]`, `["*"]`, 1)
			code, out := runOn(t, map[string]string{
				"infra/providers/a/workspaces/base.yaml": observed,
				"clusters/x/base.yaml":                   text,
			})
			if code != 0 || !strings.Contains(out, "ok; 1 base Workspaces") {
				t.Fatalf("exit %d, output:\n%s\nwant exit 0 with one base Workspace", code, out)
			}
		})
	}
}

func TestNoBaseIsAFinding(t *testing.T) {
	code, out := runOn(t, map[string]string{
		"clusters/x/tenant.yaml": other,
		// A base under a tests/ folder is a fixture and is not read.
		"tests/base.yaml": observed,
	})
	if code != 1 || !strings.Contains(out, "no base Workspace") || !strings.Contains(out, "in 1 YAML files") {
		t.Fatalf("exit %d, output:\n%s\nwant exit 1 and the no-base finding", code, out)
	}
}

func TestUnreadable(t *testing.T) {
	dir := write(t, map[string]string{"infra/base.yaml": observed})
	if err := os.Remove(filepath.Join(dir, "infra/base.yaml")); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	if code := run([]string{"--root", dir}, &stdout, &stderr); code != 2 || !strings.Contains(stderr.String(), "infra/base.yaml cannot be read") {
		t.Fatalf("exit %d, stderr %q; want exit 2 and the unreadable file named", code, stderr.String())
	}
	stdout.Reset()
	stderr.Reset()
	if code := run([]string{"--root", filepath.Join(dir, "missing")}, &stdout, &stderr); code != 2 || !strings.Contains(stderr.String(), "git ls-files") {
		t.Fatalf("exit %d, stderr %q; want exit 2 on a root Git cannot list", code, stderr.String())
	}
	stdout.Reset()
	stderr.Reset()
	if code := run([]string{"stray"}, &stdout, &stderr); code != 2 || !strings.Contains(stderr.String(), "usage:") {
		t.Fatalf("exit %d, stderr %q; want exit 2 and the usage", code, stderr.String())
	}
}

// TestTheRepositoryPasses reads this repository: its base Workspaces observe.
func TestTheRepositoryPasses(t *testing.T) {
	var stdout, stderr bytes.Buffer
	if code := run(nil, &stdout, &stderr); code != 0 {
		t.Fatalf("exit %d, output:\n%s%s", code, stdout.String(), stderr.String())
	}
}
