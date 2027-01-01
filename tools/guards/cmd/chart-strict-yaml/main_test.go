package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/openova-io/openova/tools/guards/internal/kitunits"
	"github.com/openova-io/openova/tools/guards/internal/kubeversion"
)

// needTools skips a test whose tools are absent, unless CHART_STRICT_YAML_TOOLS=required
// (the tree-guards step sets it): then a missing tool fails it.
func needTools(t *testing.T, tools ...string) {
	t.Helper()
	for _, tool := range tools {
		if _, err := exec.LookPath(tool); err != nil {
			if os.Getenv("CHART_STRICT_YAML_TOOLS") == "required" {
				t.Fatalf("%s is not on PATH, and CHART_STRICT_YAML_TOOLS=required", tool)
			}
			t.Skipf("%s is not on PATH", tool)
		}
	}
}

func write(t *testing.T, files map[string]string) string {
	t.Helper()
	root := t.TempDir()
	for p, text := range files {
		full := filepath.Join(root, filepath.FromSlash(p))
		if err := os.MkdirAll(filepath.Dir(full), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

const (
	head          = "apiVersion: apps/v1\nkind: Deployment\nmetadata:\n  name: d\n"
	ownAnnotation = "the object's own annotation"
)

// Each document is judged twice: by the guard, and by the kustomize that kubectl
// holds, the library Flux's post-renderer parses a render with. They must agree but
// for ownAnnotation, where the engine silently keeps the last value: the chart's
// other value is lost, so the guard refuses that too.
func TestDuplicatesAreThoseTheDeliveryEngineRefuses(t *testing.T) {
	needTools(t, "yq", "kubectl")
	for _, c := range []struct{ name, yaml, want string }{
		{"a label", head + "  labels:\n    app.kubernetes.io/name: a\n    x: y\n    app.kubernetes.io/name: b\n", `metadata.labels."app.kubernetes.io/name"`},
		{"the same value twice", head + "  labels: {a: b, a: b}\n", "metadata.labels.a"},
		{"a container's env as a map", head + "spec:\n  template:\n    spec:\n      containers:\n        - name: c\n          env:\n            - name: A\n              value: x\n              value: y\n", "spec.template.spec.containers[0].env[0].value"},
		{"at the top", head + "spec: {}\nspec: {}\n", "spec"},
		{"quoted and plain", head + "  labels:\n    a: b\n    \"a\": c\n", "metadata.labels.a"},
		{"a pod's annotation", head + "spec:\n  template:\n    metadata:\n      annotations: {a: b, a: c}\n", "spec.template.metadata.annotations.a"},
		{ownAnnotation, head + "  annotations: {a: b, a: c}\n", "metadata.annotations.a"},
		{"one key in two maps", head + "  labels: {a: b}\n  annotations: {a: b}\n", ""},
		{"a name twice in a list", head + "spec:\n  template:\n    spec:\n      containers:\n        - {name: c, env: [{name: A, value: x}, {name: A, value: y}]}\n", ""},
		{"text that looks like YAML", "apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: d\ndata:\n  f: |\n    a: b\n    a: c\n", ""},
		{"a merge that is overridden", head + "  labels: &l {a: b}\n  annotations:\n    <<: *l\n    a: c\n", ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := &env{work: t.TempDir()}
			found, err := e.duplicates([]byte(c.yaml))
			if err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, f := range found {
				got = append(got, f.Key)
			}
			if strings.Join(got, " ") != c.want {
				t.Errorf("the guard finds %q, want %q", got, c.want)
			}
			dir := write(t, map[string]string{"kustomization.yaml": "resources: [d.yaml]\n", "d.yaml": c.yaml})
			_, err = e.cmd(nil, "", nil, "kubectl", "kustomize", dir)
			if (err != nil) != (c.want != "" && c.name != ownAnnotation) {
				t.Errorf("the engine's parse says %v, the guard %q", err, got)
			}
			if err != nil && !strings.Contains(err.Error(), "already defined") {
				t.Errorf("the engine's parse fails for another reason: %v", err)
			}
		})
	}
}

func TestReport(t *testing.T) {
	twice := finding{Chart: "bp-a", Document: "Job/<release>-x", Key: "metadata.labels.a", source: "bp-a/templates/x.yaml"}
	known := twice
	known.Removes = "SVC-1"
	noWord := twice
	other := known
	other.Document = "Job/<release>-y"
	bad := func(defaults bool, set string) *render {
		return &render{chart: "bp-a", defaults: defaults, sets: []string{set}, failed: errors.New("helm: x is required")}
	}
	good := &render{chart: "bp-a", sets: []string{"kit"}}
	faulty := &render{chart: "bp-a", sets: []string{"kit", "kit, own zone"}, found: []finding{twice}}
	for _, c := range []struct {
		name    string
		renders []*render
		allowed []finding
		code    int
		says    string
	}{
		{"clean", []*render{good}, nil, 0, "1 chart(s) at 1 value set(s), 1 different render(s); 0 finding(s), 0 known, 0 stale"},
		{"a finding", []*render{faulty}, nil, 1, "FINDING bp-a: Job/<release>-x: the key metadata.labels.a stands twice; bp-a/templates/x.yaml [kit; kit, own zone]"},
		{"a known finding", []*render{faulty}, []finding{known}, 0, "KNOWN (SVC-1) bp-a: Job/<release>-x"},
		{"the entry of another document", []*render{faulty}, []finding{other}, 1, "FINDING bp-a: Job/<release>-x"},
		{"a stale entry", []*render{good}, []finding{known}, 1, "STALE the entry"},
		{"an entry nothing removes", []*render{faulty}, []finding{noWord}, 1, "STALE the entry"},
		{"defaults that ask for a value", []*render{bad(true, "defaults"), good}, nil, 0, "NOTE bp-a does not render at its defaults"},
		{"defaults, and no other set renders", []*render{bad(true, "defaults")}, nil, 1, "FINDING bp-a does not render: helm: x is required [defaults]"},
		{"a kit value set that fails", []*render{good, bad(false, "kit two")}, nil, 1, "FINDING bp-a does not render: helm: x is required [kit two]"},
	} {
		t.Run(c.name, func(t *testing.T) {
			var out bytes.Buffer
			if code := report(&out, c.renders, c.allowed); code != c.code || !strings.Contains(out.String(), c.says) {
				t.Errorf("exit %d, want %d with %q:\n%s", code, c.code, c.says, out.String())
			}
		})
	}
}

// A tree of one kit and two charts whose faults show only where a template's
// condition holds, as on the installations that failed.
func TestGuard(t *testing.T) {
	needTools(t, "git", "bash", "go", "helm", "yq")
	label := func(when string) string {
		return "{{- if " + when + " }}\napiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: {{ .Release.Name }}-m\n  labels:\n    a: b\n    a: c\n{{- end }}\n"
	}
	const issuer = `hasSuffix "-own-zone" .Values.issuer`
	files := map[string]string{
		"platform/a/chart/Chart.yaml":          "apiVersion: v2\nname: bp-a\nversion: 1.0.0\n",
		"platform/a/chart/values.yaml":         "issuer: none\nregion: one\nci: false\n",
		"platform/a/chart/ci/more-values.yaml": "ci: true\n",
		"platform/lib/chart/Chart.yaml":        "apiVersion: v2\nname: lib\nversion: 1.0.0\ntype: library\n",
		"platform/lib/chart/templates/x.yaml":  "a: b\na: c\n",
		"infra/providers/p/pack.yaml":          "{}\n",
		kitunits.SharedKit:                     "resources: [10-a.yaml]\n",
		"clusters/_template/bootstrap-kit/10-a.yaml": "apiVersion: helm.toolkit.fluxcd.io/v2\nkind: HelmRelease\nmetadata: {name: a, namespace: flux-system}\nspec:\n  releaseName: a\n" +
			"  chart: {spec: {chart: bp-a}}\n  values:\n    issuer: ${WILDCARD_CERT_ISSUER}\n    region: ${REGION}\n",
		kitunits.BaseVars: "WILDCARD_CERT_ISSUER=provider\nREGION=one\n",
		// The files of two regions name an own-zone issuer, as those of the tree do.
		kubeversion.Manifest: "k3sVersion: v1.35.10+k3s1\n",
		primaryVars:          "REGION=first\nWILDCARD_CERT_ISSUER=x-own-zone\n",
		secondaryVars:        "REGION=second\nWILDCARD_CERT_ISSUER=x-own-zone\n",
	}
	for _, c := range []struct{ name, when, shownAt string }{
		{"no fault", "false", ""},
		{"at the defaults", `eq .Values.issuer "none"`, "[defaults; ci/more-values.yaml]"},
		{"at a values file of the chart", ".Values.ci", "[ci/more-values.yaml]"},
		{"at the secondary of two regions", `eq .Values.region "second"`, "[clusters/_template/bootstrap-kit, pack p, secondary of two regions; clusters/_template/bootstrap-kit, pack p, secondary of two regions, own zone]"},
		{"at the own zone of a primary", "and (" + issuer + `) (eq .Values.region "first")`, "[clusters/_template/bootstrap-kit, pack p, primary of two regions, own zone]"},
	} {
		t.Run(c.name, func(t *testing.T) {
			files["platform/a/chart/templates/m.yaml"] = label(c.when)
			root := write(t, files)
			empty := filepath.Join(t.TempDir(), "allowed.json")
			if err := os.WriteFile(empty, []byte("[]"), 0o600); err != nil {
				t.Fatal(err)
			}
			want, line := 0, "1 chart(s) at 8 value set(s)"
			if c.shownAt != "" {
				want, line = 1, "FINDING bp-a: ConfigMap/<release>-m: the key metadata.labels.a stands twice; bp-a/templates/m.yaml "+c.shownAt
			}
			var out, errs bytes.Buffer
			if code := run([]string{"-root", root, "-allowed", empty}, &out, &errs); code != want || !strings.Contains(out.String(), line) {
				t.Errorf("exit %d, want %d with %q:\n%s%s", code, want, line, out.String(), errs.String())
			}
		})
	}
	var out, errs bytes.Buffer
	if code := run([]string{"-root", t.TempDir()}, &out, &errs); code != 2 {
		t.Errorf("a tree without a chart: exit %d, want 2", code)
	}
}

// The list in the tree is readable, each entry once.
func TestAllowedList(t *testing.T) {
	var list []finding
	if err := json.Unmarshal(allowedHere, &list); err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, a := range list {
		if a.Chart == "" || a.Document == "" || a.Key == "" || a.Removes == "" || seen[a.id()] {
			t.Errorf("the entry %q (removed by %q) is incomplete or stands twice", a.id(), a.Removes)
		}
		seen[a.id()] = true
	}
}
