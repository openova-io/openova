package main

import (
	"bytes"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

const (
	mark  = "reflector.v1.k8s.emberstack.com/reflection-auto-enabled"
	list  = "reflector.v1.k8s.emberstack.com/reflection-auto-namespaces"
	chart = "name: fixture\nversion: 0.1.0\n"

	allowedFile = "infra/p/t.tftpl"
)

// controls is a tree with one allowed finding and the look-alikes the guard must not count.
func controls() map[string]string {
	return map[string]string{
		allowedFile:                              "  " + list + ": \"\"\n",
		allowFile:                                allowedFile + ":1\n",
		"clusters/c/ok.yaml":                     "    " + list + ": \"a,b\"\n",
		"clusters/c/comment.yaml":                "# " + list + ": \"\"\n",
		"platform/a/chart/Chart.yaml":            chart,
		"platform/a/chart/templates/t.yaml":      "    " + list + ": {{ join \",\" . | quote }}\n",
		"platform/a/chart/templates/peer.yaml":   "kind: ExternalSecret\nspec:\n  secretStoreRef:\n    name: vault-peer\n",
		"platform/a/chart/templates/cm.yaml":     "kind: ConfigMap\nmetadata:\n  name: vault-region1\n",
		"platform/a/chart/charts/up/Chart.yaml":  chart,
		"platform/a/chart/charts/up/templates/x": "    " + mark + ": \"true\"\n",
		"docs/x.md":                              list + ": \"\"\n",
		"core/a/marked_test.go":                  "\ta[\"" + mark + "\"] = \"true\"\n",
		"clusters/c/marked.yaml": "  annotations:\n    " + mark + ": \"true\"\n    # why these two\n    other: x\n    " +
			list + ": \"a,b\"\n",
		"clusters/c/list-first.yaml": "    " + list + ": \"a\"\n    " + mark + ": \"true\"\n",
		"clusters/c/off.yaml":        "    " + mark + ": \"false\"\n",
		"platform/a/chart/templates/marked.yaml": "{{/*\n" + mark + ": true mirrors it\n*/}}\n" +
			"{{- with .Values.to }}\n    " + mark + ": \"true\"\n    " + list + ": {{ . | quote }}\n{{- end }}\n" +
			"{{- $a := dict \"" + mark + "\" \"true\" \"" + list + "\" $nss }}\n" +
			"  kubectl annotate secret x \\\n    \"" + mark + "=true\" \\\n    \"" + list + "=${NS}\"\n",
		"core/a/marked.go": "package a\n\nconst mark = \"" + mark + "\"\n\nfunc f() {\n" +
			"\ta[p+\"reflection-auto-enabled\"] = \"true\"\n\ta[p+\"reflection-auto-namespaces\"] = list\n" +
			"\tif a[\"" + mark + "\"] == \"true\" {\n\t}\n}\n",
	}
}

// judge writes the tree and runs the guard on it.
func judge(t *testing.T, tree map[string]string) (int, string) {
	t.Helper()
	root := t.TempDir()
	for f, text := range tree {
		p := filepath.Join(root, filepath.FromSlash(f))
		if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	var out bytes.Buffer
	code, err := check(root, sortedKeys(tree), &out)
	if err != nil {
		out.WriteString("error: " + err.Error())
	}
	return code, out.String()
}

func TestAllowList(t *testing.T) {
	for name, c := range map[string]struct {
		change map[string]string // an empty text removes the file
		code   int
		want   string
	}{
		"the tree at its allow-list passes":  {nil, 0, "OK " + title + ": 1 finding(s) in 1 file(s)"},
		"a rise of an allowed file fails":    {map[string]string{allowedFile: strings.Repeat("  "+list+": \"org-.*\"\n", 2)}, 1, "allows 1"},
		"a removed finding asks for its end": {map[string]string{allowedFile: ""}, 0, "delete the line '" + allowedFile + ":1'"},
		"a fallen count asks for the lower number": {map[string]string{allowFile: allowedFile + ":3\n"}, 0,
			"with '" + allowedFile + ":1'"},
		"a malformed line is a setup error": {map[string]string{allowFile: allowedFile + ":x\n"}, 2, "line 1 is not a new path:count line"},
		"a line twice is a setup error":     {map[string]string{allowFile: strings.Repeat(allowedFile+":1\n", 2)}, 2, "line 2 is not"},
		"no allow-list is a setup error":    {map[string]string{allowFile: ""}, 2, "error"},
	} {
		t.Run(name, func(t *testing.T) {
			tree := controls()
			for f, text := range c.change {
				tree[f] = text
				if text == "" {
					delete(tree, f)
				}
			}
			code, out := judge(t, tree)
			if code != c.code || !strings.Contains(out, c.want) {
				t.Errorf("exit %d, want %d with %q:\n%s", code, c.code, c.want, out)
			}
			if name == "the tree at its allow-list passes" && strings.Contains(out, "LOWER") {
				t.Errorf("a tree at its allow-list asks for a change:\n%s", out)
			}
		})
	}
}

func TestEachRuleCanFail(t *testing.T) {
	const template = "platform/a/chart/templates/r.yaml"
	for name, c := range map[string]struct {
		file, text string
		line       string // the one line found
	}{
		"a mark without a list in the annotations an operator inherits (SEC-616)": {
			"platform/a/chart/templates/cluster.yaml", "kind: Cluster\nspec:\n  inheritedMetadata:\n    annotations:\n" +
				"      reflector.v1.k8s.emberstack.com/reflection-allowed: \"true\"\n" +
				"      " + mark + ": \"true\"\n\n  postgresql: {}\n", "6"},
		"a mark without a list on a Secret":   {"clusters/d/s.yaml", "metadata:\n  annotations:\n    " + mark + ": true\n", "3"},
		"a mark whose list is only a comment": {"clusters/d/s.yaml", "    " + mark + ": \"true\"\n    # " + list + ": \"a\"\n", "1"},
		"a mark whose list belongs to another object": {"clusters/d/s.yaml", "metadata:\n  annotations:\n    " + mark +
			": \"true\"\n---\nmetadata:\n  annotations:\n    " + list + ": \"a\"\n", "3"},
		"a mark whose list is written under a condition": {template, "    " + mark + ": \"true\"\n{{- with .Values.to }}\n    " +
			list + ": {{ . }}\n{{- end }}\n", "1"},
		"a mark whose list before it is written under a condition": {template, "{{- with .Values.to }}\n    " +
			list + ": {{ . }}\n{{- end }}\n    " + mark + ": \"true\"\n", "4"},
		"a mark whose list stands in the other branch": {template, "{{- if .Values.a }}\n    " + mark +
			": \"true\"\n{{- else }}\n    " + list + ": a\n{{- end }}\n", "2"},
		"a mark with a value the guard cannot read": {template, "    " + mark + ": {{ .Values.mirror | quote }}\n", "1"},
		"a mark without a list in a template dict":  {template, "{{- $a := dict \"" + mark + "\" \"true\" \"" + list + "\" \"\" }}\n", "1"},
		"a mark without a list in kubectl annotate": {"platform/a/chart/templates/j.yaml",
			"  kubectl annotate secret x \\\n    \"" + mark + "=true\" \\\n    y=z\n", "2"},
		"a mark without a list in Go code": {"core/b/r.go", "package b\n\nfunc f() {\n\ta[\"" + mark + "\"] = \"true\"\n" +
			"\tb[\"" + list + "\"] = list\n}\n", "4"},
		"an empty list in Go code":        {"core/b/r.go", "package b\n\nfunc f() {\n\ta[\"" + list + "\"] = \"\"\n}\n", "4"},
		"an empty list":                   {"clusters/d/n.yaml", "    " + list + ": \"\"\n", "1"},
		"a list that is a [a-z] pattern":  {template, "    " + list + ": \"[a-z][a-z0-9-]*\"\n", "1"},
		"a mark with an empty list, once": {"clusters/d/n.yaml", "    " + mark + ": \"true\"\n    " + list + ": \"\"\n", "2"},
		"an ExternalSecret on the legacy store": {template, "kind: ExternalSecret\nspec:\n  secretStoreRef:\n" +
			"    name: {{ .Values.store | default \"vault-region1\" }}\n", "4"},
		"a PushSecret on the legacy store": {template, "kind: PushSecret\nspec:\n  secretStoreRefs:\n    - name: vault-region1\n", "4"},
	} {
		t.Run(name, func(t *testing.T) {
			tree := controls()
			maps.Copy(tree, map[string]string{c.file: c.text})
			code, out := judge(t, tree)
			if code != 1 || !strings.Contains(out, "FAIL "+c.file+": 1 finding(s), the allow-list allows 0\n  "+c.file+":"+c.line+": ") {
				t.Errorf("exit %d, want 1 with one finding at %s:%s:\n%s", code, c.file, c.line, out)
			}
		})
	}
}

func TestSelectByPath(t *testing.T) {
	found := map[string][]int{"infra/p/t": {1}, "infra/px/t": {2, 3}}
	for path, want := range map[string][]string{
		".": {"infra/p/t", "infra/px/t"}, "infra/p": {"infra/p/t"}, "infra/px/t": {"infra/px/t"}, "docs": {},
	} {
		if got := sortedKeys(sel(found, path)); !reflect.DeepEqual(got, want) {
			t.Errorf("under %q: %v, want %v", path, got, want)
		}
	}
}

func TestRunReadsTheTrackedFiles(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "a.go"), []byte("\tm[\""+mark+"\"] = \"true\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := git(root, "init", "-q"); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if code, err := run([]string{"--root", root}, &out); code != 2 || err == nil {
		t.Errorf("a tree without a tracked file: exit %d, error %v", code, err)
	}
	if _, err := git(root, "add", "a.go"); err != nil {
		t.Fatal(err)
	}
	for _, c := range [][2]string{{"--count", "1\n"}, {"--list", "a.go:1\n"}} {
		out.Reset()
		if code, err := run([]string{"--root", root, c[0], "."}, &out); code != 0 || err != nil || out.String() != c[1] {
			t.Errorf("%s: exit %d, error %v, printed %q, want %q", c[0], code, err, out.String(), c[1])
		}
	}
	if code, err := run([]string{"--root", root, "more"}, &out); code != 2 || err == nil {
		t.Errorf("an unknown argument: exit %d, error %v", code, err)
	}
}
