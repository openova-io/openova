package main

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

const constants = "const (\n\tMinimum = \"2.8.0\"\n\tFloor   = \"2.7.0\"\n)\n"

const release = `apiVersion: helm.toolkit.fluxcd.io/v2
kind: HelmRelease
metadata: {name: app}
spec:
  interval: 5m
  values: {any: {name: free}}
  chart: {spec: {chart: app, sourceRef: {kind: HelmRepository, name: app}}}
`

const checks = "  healthCheckExprs:\n    - {apiVersion: v1, kind: Thing, current: 'true'}\n"

const step = `apiVersion: kustomize.toolkit.fluxcd.io/v1
kind: Kustomization
metadata: {name: step}
spec:
  path: ./x
  postBuild: {substitute: {ANY: name}}
  patches:
    - target: {kind: HelmRelease}
      patch: |
        PATCH
`

func run(t *testing.T, files map[string]string) (int, string) {
	t.Helper()
	for _, program := range []string{"git", "yq"} {
		if _, err := exec.LookPath(program); err != nil {
			t.Fatalf("%s is needed: %v", program, err)
		}
	}
	root := t.TempDir()
	if _, there := files[program]; !there {
		files[program] = constants
	}
	for path, text := range files {
		full := filepath.Join(root, filepath.FromSlash(path))
		if err := os.MkdirAll(filepath.Dir(full), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, args := range [][]string{{"init", "-q"}, {"add", "."}} {
		cmd := exec.Command("git", append([]string{"-C", root}, args...)...) // #nosec G204 -- git with the test's own arguments
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
	}
	var out bytes.Buffer
	code := judge(root, &out)
	return code, out.String()
}

func TestJudge(t *testing.T) {
	patched := func(p string) string { return strings.ReplaceAll(step, "PATCH", p) }
	for _, c := range []struct {
		name string
		file map[string]string
		code int
		want string
	}{
		{"declared fields", map[string]string{slots + "a.yaml": release, kit + "root/b.yaml": strings.Split(step, "  patches:")[0]}, 0, "2 objects and patches"},
		{"a planted field", map[string]string{slots + "a.yaml": release + "  planted: true\n"}, 1, "HelmRelease app: spec.planted is a field Flux 2.8.0 does not declare"},
		{"a planted field in a list", map[string]string{slots + "a.yaml": release + "  dependsOn: [{name: b}, {name: c, planted: 1}]\n"}, 1, "spec.dependsOn[1].planted"},
		{"a planted field of a Kustomization", map[string]string{slots + "a.yaml": strings.ReplaceAll(patched("[]"), "path:", "paths:")}, 1, "Kustomization step: spec.paths"},
		{"a field of the minimum in a slot", map[string]string{slots + "a.yaml": release + checks}, 0, "0 findings"},
		{"a field of the minimum before the move", map[string]string{kit + "bootstrap-secrets/a.yaml": release + checks}, 1, "spec.healthCheckExprs is a field Flux 2.7.0 does not declare"},
		{"a dropped version", map[string]string{slots + "a.yaml": strings.Replace(release, "/v2", "/v2beta2", 1)}, 1, "written at helm.toolkit.fluxcd.io/v2beta2"},
		{"a strategic patch", map[string]string{kit + "root/a.yaml": patched("{apiVersion: helm.toolkit.fluxcd.io/v2, kind: HelmRelease, metadata: {name: p}, spec: {$patch: merge, planted: 1}}")}, 1, "HelmRelease p: spec.planted"},
		{"a JSON patch", map[string]string{kit + "root/a.yaml": patched("[{op: add, path: /spec/dependsOn/-, value: {planted: b}}, {op: remove, path: /spec/other}]")}, 1, "spec.dependsOn[0].planted"},
		{"another Kustomization", map[string]string{slots + "kustomization.yaml": "apiVersion: kustomize.config.k8s.io/v1beta1\nkind: Kustomization\nresources: []\n"}, 2, "nothing was judged"},
		{"a file that is no YAML", map[string]string{slots + "a.yaml": release + "  a: b: c\n"}, 2, "yq"},
		{"a version without its list", map[string]string{slots + "a.yaml": release, program: strings.Replace(constants, "2.8.0", "2.9.0", 1)}, 2, "no field list for Flux 2.9.0"},
		{"no versions", map[string]string{slots + "a.yaml": release, program: "package fluxfirst\n"}, 2, "does not name Minimum and Floor"},
	} {
		t.Run(c.name, func(t *testing.T) {
			code, out := run(t, c.file)
			if code != c.code || !strings.Contains(out, c.want) {
				t.Fatalf("exit %d, want %d with %q:\n%s", code, c.code, c.want, out)
			}
		})
	}
}

func TestAChangedListIsRefused(t *testing.T) {
	kept := sums["2.8.0"]
	defer func() { sums["2.8.0"] = kept }()
	sums["2.8.0"] = "another"
	if code, out := run(t, map[string]string{slots + "a.yaml": release}); code != 2 || !strings.Contains(out, "checksum") {
		t.Fatalf("exit %d:\n%s", code, out)
	}
}
