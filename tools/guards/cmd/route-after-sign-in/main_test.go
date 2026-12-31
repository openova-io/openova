package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Every rule is shown to fail on a tree built here. No state of this repository is read.

const (
	blogChart = "platform/blog/chart"
	blogTest  = blogChart + "/tests/closed.sh"
	goodEntry = `{"entries":[{"blueprint":"bp-blog","test":"` + blogTest + `","why":"the pod answers 503 until then"}]}`
)

// tree is a repository in which the rule holds; change replaces files, "" removes one.
func tree(t *testing.T, change map[string]string) string {
	t.Helper()
	files := map[string]string{
		catalogFile: `{"blueprints":[
 {"id":"bp-blog","class":"application"},
 {"id":"bp-db","class":"data-service"},
 {"id":"bp-git","class":"platform-component"}]}`,
		registerFile:                          goodEntry,
		blogChart + "/Chart.yaml":             "name: bp-blog\n",
		blogChart + "/templates/route.yaml":   "{{- if .Values.host }}\nkind: HTTPRoute\n{{- end }}\n",
		blogTest:                              "#!/usr/bin/env bash\nhelm template x \"$1\" > out.yaml\n",
		"platform/db/chart/Chart.yaml":        "name: bp-db\n",
		"platform/db/chart/templates/db.yaml": "kind: Service\n",
		// A Helm test hook is no part of the installation.
		"platform/db/chart/templates/tests/r.yaml": "kind: Ingress\n",
		"platform/git/chart/Chart.yaml":            "name: bp-git\n",
		"platform/git/chart/templates/r.yaml":      "kind: HTTPRoute\n",
	}
	for name, text := range change {
		files[name] = text
	}
	root := t.TempDir()
	for name, text := range files {
		if text == "" {
			continue
		}
		file := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(file), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

func TestRules(t *testing.T) {
	entry := func(fields string) map[string]string {
		return map[string]string{registerFile: `{"entries":[{"blueprint":"bp-blog",` + fields + `}]}`}
	}
	for _, c := range []struct {
		name   string
		change map[string]string
		code   int
		says   string
	}{
		{"holds", nil, 0, "1 charts"},
		{"public by design", entry(`"public":true,"why":"a page without a sign-in"`), 0, "1 charts"},
		{"a route without an entry", map[string]string{registerFile: `{"entries":[]}`}, 1, "bp-blog: platform/blog/chart/templates/route.yaml opens a public route"},
		{"an Ingress counts", map[string]string{"platform/db/chart/templates/i.yaml": "kind: Ingress\n"}, 1, "bp-db: "},
		{"a TLSRoute counts", map[string]string{"platform/db/chart/templates/i.yaml": "  kind: TLSRoute\n"}, 1, "bp-db: "},
		{"stale entry", map[string]string{blogChart + "/templates/route.yaml": "kind: Service\n", "platform/db/chart/templates/i.yaml": "kind: Ingress\n"}, 1, "bp-blog: the entry in " + registerFile + " is stale"},
		{"no reason", entry(`"test":"` + blogTest + `","why":" "`), 1, "does not say why"},
		{"neither test nor public", entry(`"why":"x"`), 1, "one of the two"},
		{"both", entry(`"test":"` + blogTest + `","public":true,"why":"x"`), 1, "one of the two"},
		{"a test of another chart", entry(`"test":"platform/db/chart/tests/closed.sh","why":"x"`), 1, "is not a script in platform/blog/chart/tests"},
		{"a test that is not there", map[string]string{blogTest: ""}, 1, "cannot be read"},
		{"a test that renders nothing", map[string]string{blogTest: "# helm template\necho ok\n"}, 1, "does not render the chart"},
		{"two entries", map[string]string{registerFile: `{"entries":[{"blueprint":"bp-blog","public":true,"why":"x"},{"blueprint":"bp-blog","public":true,"why":"x"}]}`}, 1, "two entries"},
		{"no register", map[string]string{registerFile: ""}, 2, "register.json"},
		{"no chart with a route at all", map[string]string{blogChart + "/templates/route.yaml": ""}, 2, "wrong tree"},
	} {
		t.Run(c.name, func(t *testing.T) {
			var out bytes.Buffer
			if code := run(tree(t, c.change), &out, &out); code != c.code || !strings.Contains(out.String(), c.says) {
				t.Fatalf("exit %d, want %d with %q; it said:\n%s", code, c.code, c.says, out.String())
			}
		})
	}
}
