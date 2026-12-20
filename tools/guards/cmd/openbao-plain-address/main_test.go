package main

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// The address and the helper are built here, so that this file holds none.
var (
	addr       = scheme + "openbao.openbao.svc.cluster.local" + port
	helperText = `{{- define "x.openbao.listenerAddress" -}}
{{- $s := .stage | default "" | toString | trim -}}
{{- if eq $s "both-clients-plain" -}}{{ printf "` + scheme + `%s` + port + `" .host }}
{{- else if has $s (list "" "tls" "both-clients-tls") -}}{{ printf "https://%s:8202" .host }}
{{- else -}}{{- fail (printf "MSG %q" $s) -}}
{{- end -}}
{{- end -}}
`
)

func TestScan(t *testing.T) {
	cases := []struct {
		name    string
		text    string
		plain   int
		helpers int
	}{
		{"a default address", "addr: " + addr + "\n", 1, 0},
		{"a templated host", `value: "` + scheme + `%s-openbao` + port + `"` + "\n", 1, 0},
		{"a shell variable host", "curl " + scheme + "${HOST}" + port + "/v1/sys/health\n", 1, 0},
		{"the TLS address", "addr: https://openbao.openbao.svc.cluster.local:8202\n", 0, 0},
		{"another port", "addr: " + scheme + "x" + port + "0\n", 0, 0},
		{"the helper", helperText, 0, 1},
		{"the helper's printf outside a helper", `{{ printf "` + scheme + `%s` + port + `" .host }}` + "\n", 1, 0},
		{"a literal inside a helper", strings.Replace(helperText, "{{- end -}}\n{{- end -}}", "{{ \""+addr+"\" }}\n{{- end -}}", 1), 1, 1},
	}
	for _, c := range cases {
		r := scan(c.text)
		if len(r.findings) != c.plain || len(r.helpers) != c.helpers {
			t.Errorf("%s: %d plain and %d helpers, want %d and %d", c.name, len(r.findings), len(r.helpers), c.plain, c.helpers)
		}
	}
}

func TestInScope(t *testing.T) {
	for p, want := range map[string]bool{
		"platform/openbao/chart/values.yaml":                               true,
		"core/services/model-meter/upstream_key.go":                        true,
		"products/axon/src/config.ts":                                      true,
		"tests/hermetic/handover/fixtures/ownership-pivot-job.yaml":        true,
		"clusters/_template/infrastructure/base/tofu-state-token.yaml":     true,
		"tests/e2e/eso-openbao-conformance.sh":                             false,
		"platform/openbao/chart/templates/tests/function-test.yaml":        false,
		"platform/openbao/chart/templates/listener-ca.yaml":                true,
		"scripts/values-image-pins.sh":                                     false,
		"core/services/model-meter/upstream_key_test.go":                   false,
		"products/axon/src/config.test.ts":                                 false,
		"products/catalyst/bootstrap/ui/e2e/gate/x.spec.ts":                false,
		"products/catalyst/bootstrap/api/internal/handler/testdata/a.json": false,
		"platform/openbao/chart/tests/render.sh":                           false,
		".github/workflows/test-bp-openbao-fresh-prov.yaml":                false,
		"docs/RUNBOOKS.md":                               false,
		"platform/openbao/README.md":                     false,
		"tools/guards/cmd/openbao-plain-address/main.go": false,
		"": false,
	} {
		if got := inScope(p); got != want {
			t.Errorf("inScope(%q) = %v, want %v", p, got, want)
		}
	}
}

func TestHelperCopiesCompareWithoutTheFailMessage(t *testing.T) {
	a := scan(helperText).helpers[0].Body
	b := scan(strings.Replace(helperText, "MSG", "another value name", 1)).helpers[0].Body
	if a != b {
		t.Errorf("the fail message changed the body:\n%s\n%s", a, b)
	}
	after := scan(helperText + "{{- /* a note after the helper */ -}}\n" + `{{ printf "` + scheme + `%s` + port + `" .host }}` + "\n")
	if after.helpers[0].Body != a || len(after.findings) != 1 {
		t.Errorf("the text after the helper's end is read as its body: %q, %d findings", after.helpers[0].Body, len(after.findings))
	}
	c := scan(strings.Replace(helperText, ":8202", ":8443", 1)).helpers[0].Body
	if a == c {
		t.Error("a helper with another TLS port reads as the same body")
	}
}

func repo(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for p, text := range files {
		full := filepath.Join(dir, p)
		if err := os.MkdirAll(filepath.Dir(full), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	cmd := exec.Command("git", "init", "-q")
	cmd.Dir = dir
	if b, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git init: %v: %s", err, b)
	}
	return dir
}

func TestRun(t *testing.T) {
	cases := []struct {
		name  string
		files map[string]string
		code  int
		want  string
	}{
		{"clean", map[string]string{"a/_h.tpl": helperText, "b/_h.tpl": helperText, "c/values.yaml": "x: 1\n"}, 0, "2 listenerAddress helpers alike"},
		{"a leftover", map[string]string{"a/_h.tpl": helperText, "c/values.yaml": "addr: " + addr + "\n"}, 1, "FAIL plain c/values.yaml:1"},
		{"a document", map[string]string{"a/_h.tpl": helperText, "docs/x.txt": addr, "c/README.md": addr}, 0, "OK"},
		{"a copy that differs", map[string]string{"a/_h.tpl": helperText, "b/_h.tpl": strings.Replace(helperText, ":8202", ":8443", 1)}, 1, "FAIL copy b/_h.tpl:1"},
		{"nothing read", map[string]string{"docs/x.txt": "x"}, 2, ""},
	}
	useRegister(t, nil)
	for _, c := range cases {
		dir := repo(t, c.files)
		var out, errw bytes.Buffer
		if code := run([]string{"--root", dir}, &out, &errw); code != c.code || !strings.Contains(out.String(), c.want) {
			t.Errorf("%s: exit %d, want %d with %q:\n%s%s", c.name, code, c.code, c.want, out.String(), errw.String())
		}
	}
}
