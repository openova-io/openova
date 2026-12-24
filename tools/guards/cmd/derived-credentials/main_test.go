package main

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// The fixtures of selftest.go are the cases of the rule; CI also runs them
// through scripts/check-no-derived-credentials.sh --self-test.
func TestSelfTest(t *testing.T) {
	var out bytes.Buffer
	if code := selfTest(&out); code != 0 {
		t.Fatalf("code %d\n%s", code, out.String())
	}
}

func TestPlaces(t *testing.T) {
	in := strings.ReplaceAll(`a: @
b:
  - name: @
    c: {d: @, "e": [@]}
  - @
@: x
f: |
  g: @

  @
h:
@
# @
i: "x: @"
`, "@", string(mark))
	want := "a b/<each>/name b/<each>/c/d b/<each>/c/e/<each> b/<each> <key> f/<text> f/<text> h <comment> i"
	got := make([]string, 0, 11)
	for _, p := range places(in) {
		got = append(got, shown(p))
	}
	if g := strings.Join(got, " "); g != want {
		t.Errorf("got  %s\nwant %s", g, want)
	}
}

func TestFlow(t *testing.T) {
	const kind = "kind: X\n"
	for name, c := range map[string]struct {
		body string
		want int
	}{
		"a variable set in a branch":      {kind + "{{- $v := \"\" }}{{ if .a }}{{ $v = sha256sum .b }}{{ end }}\ndata:\n  a: {{ $v }}\n", 1},
		"a set on the values":             {kind + "{{- $_ := set .Values \"x\" (sha256sum .b) }}\ndata:\n  a: {{ .Values.x }}\n", 1},
		"another field of the same map":   {kind + "{{- $_ := set .Values \"x\" (sha256sum .b) }}\ndata:\n  a: {{ .Values.y }}\n", 0},
		"a map printed whole":             {kind + "metadata:\n  {{- toYaml (dict \"name\" (sha256sum .b)) | nindent 2 }}\n", 0},
		"a map printed whole into data":   {kind + "data:\n  {{- toYaml (dict \"name\" (sha256sum .b)) | nindent 2 }}\n", 1},
		"a sum as a key of a map in data": {kind + "data:\n  {{- range $k, $v := dict (sha256sum .b) 1 }}\n  {{ $k }}: {{ $v }}\n  {{- end }}\n", 1},
		"index and with":                  {kind + "{{- $m := dict \"l\" (list (sha256sum .b)) }}\ndata:\n{{- with index $m \"l\" 0 }}\n  a: {{ . }}\n{{- end }}\n", 1},
		"a sum of a sum in a name":        {kind + "metadata:\n  name: {{ sha256sum (sha256sum .b) }}\n", 0},
		"an object of an include glued to the line above": {
			"{{- define \"q.o\" }}\n---\nkind: X\nmetadata:\n  name: {{ sha256sum .b }}\n{{- end }}\n" + kind +
				"metadata:\n  labels:\n    a: b{{- include \"q.o\" . }}\n", 0},
		"data of an include glued to a label": {
			"{{- define \"q.o\" }}\ndata:\n  a: {{ sha256sum .b }}\n{{- end }}\n" + kind +
				"metadata:\n  labels:\n    a: b{{- include \"q.o\" . }}\n", 1},
		"a template name built at run time": {
			"{{- define \"q.a\" }}{{ sha256sum .b }}{{ end }}\n" + kind + "data:\n  a: {{ include (printf \"q.%s\" .c) . }}\n", 1},
		"a template that calls itself": {
			"{{- define \"q.r\" }}{{ if .n }}{{ include \"q.r\" (dict \"n\" .m \"v\" (sha256sum .b)) }}{{ end }}{{ .v }}{{ end }}\n" +
				kind + "data:\n  a: {{ include \"q.r\" . }}\n", 1},
	} {
		if got := findings(base(one(c.body))); total(got) != c.want+1 { // and the allowed one of the base tree
			t.Errorf("%s: %d finding(s), want %d: %v", name, total(got)-1, c.want, got)
		}
	}
}

func TestRun(t *testing.T) {
	root := t.TempDir()
	files := base(map[string]string{"n.yaml": "password: {{ .Values.p | sha256sum }}\n"})
	for p, s := range files {
		full := filepath.Join(root, p)
		if err := os.MkdirAll(filepath.Dir(full), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(s), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, args := range [][]string{{"init", "-q"}, {"add", "-A"}} {
		cmd := exec.Command("git", append([]string{"-C", root}, args...)...) // #nosec G204 -- fixed arguments and the test's own folder
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	n := inB + "templates/n.yaml"
	for _, c := range []struct {
		args []string
		code int
		want string
	}{
		{nil, 1, n + ":1: password"},
		{[]string{"--count", "."}, 0, "2\n"},
		{[]string{"--count", "platform/none"}, 0, "0\n"},
		{[]string{"--list", "products"}, 0, n + ":1\n"},
		{[]string{"--other"}, 2, "unknown arguments: --other"},
	} {
		var out bytes.Buffer
		code := run(append([]string{"-root", root}, c.args...), &out, &out)
		if code != c.code || !strings.Contains(out.String(), c.want) {
			t.Errorf("%v: code %d, want %d with %q\n%s", c.args, code, c.code, c.want, out.String())
		}
	}
	var out bytes.Buffer
	if code := run([]string{"-root", filepath.Join(root, "none")}, &out, &out); code != 2 {
		t.Errorf("no repository: code %d, want 2\n%s", code, out.String())
	}
}
