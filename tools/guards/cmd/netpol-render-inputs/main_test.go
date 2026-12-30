package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// tree writes a tree with the charts platform/a/chart and platform/b/chart and
// the data file inputs.
func tree(t *testing.T, inputs string) string {
	root := t.TempDir()
	for p, s := range map[string]string{
		"platform/a/chart/Chart.yaml":                               "name: bp-a\n",
		"platform/b/chart/Chart.yaml":                               "name: bp-b\n",
		"platform/network-policies/chart/templates/allow/plat.yaml": "",
		"clusters/_template/bootstrap-kit/10-b.yaml":                "spec:\n  chart:\n    spec:\n      chart: bp-b\n",
		inputsFile: inputs,
	} {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(root, p)), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, p), []byte(s), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

const good = `{
  "platform/a/chart": {"set": ["networkPolicy.enabled=true"], "release": "substrate", "why": "a reason"},
  "platform/b/chart": {"set": ["x=1", "y=2"]}
}`

func TestEveryRuleCanFail(t *testing.T) {
	for _, c := range []struct {
		name, inputs string
		code         int
		want         string
	}{
		{"every entry holds", good, 0, "2 entr(ies) of " + inputsFile},
		{"a misspelt key", `{"platform/a/chrat": {"set": ["x=1"]}}`, 1,
			`entry "platform/a/chrat" names no chart: platform/a/chrat/Chart.yaml is not in the tree`},
		{"a key that leaves the tree", `{"../a/chart": {"set": ["x=1"]}}`, 1,
			`entry "../a/chart" names no chart`},
		{"a key that names a folder with no chart", `{"platform/a": {"set": ["x=1"]}}`, 1,
			`entry "platform/a" names no chart`},
		{"a misspelt field", `{"platform/a/chart": {"sett": ["x=1"]}}`, 1,
			`entry "platform/a/chart" has the field "sett", which the script does not read`},
		{"an empty set", `{"platform/a/chart": {"set": []}}`, 1,
			`entry "platform/a/chart" has a set that is not a non-empty list of strings`},
		{"a set that is a string", `{"platform/a/chart": {"set": "x=1"}}`, 1,
			`entry "platform/a/chart" has a set that is not a non-empty list of strings`},
		{"a set with an item that is not a string", `{"platform/a/chart": {"set": ["x=1", 2]}}`, 1,
			`entry "platform/a/chart" has a set whose item 1 is not a string`},
		{"an empty release", `{"platform/a/chart": {"set": ["x=1"], "release": ""}}`, 1,
			`entry "platform/a/chart" has a release that is not a non-empty string`},
		{"a release that is not a string", `{"platform/a/chart": {"set": ["x=1"], "release": ["r"]}}`, 1,
			`entry "platform/a/chart" has a release that is not a non-empty string`},
		{"a platform chart before its slot", `{"platform/a/chart": {"namespace": "plat", "why": "a reason"}}`, 0, "1 entr(ies) of " + inputsFile},
		{"an empty namespace", `{"platform/a/chart": {"namespace": ""}}`, 1,
			`entry "platform/a/chart" has a namespace that is not a non-empty string`},
		{"a namespace the platform does not know", `{"platform/a/chart": {"namespace": "acme"}}`, 1,
			`declares the namespace "acme", which is no namespace of the platform`},
		{"a namespace that leaves the folder", `{"platform/a/chart": {"namespace": "../allow/plat"}}`, 1,
			`which is no namespace of the platform`},
		{"a namespace beside the kit slot", `{"platform/b/chart": {"namespace": "plat"}}`, 1,
			`10-b.yaml holds the slot of bp-b: remove the field`},
		{"a duplicate key", `{"platform/a/chart": {"set": ["x=1"]}, "platform/a/chart": {"set": ["y=1"]}}`, 1,
			`entry "platform/a/chart" is written twice`},
		{"a duplicate field", `{"platform/a/chart": {"set": ["x=1"], "set": []}}`, 1,
			`entry "platform/a/chart" writes the field "set" twice`},
		{"a file that is not an object", `["platform/a/chart"]`, 2, "it is not a JSON object"},
		{"an entry that is not an object", `{"platform/a/chart": ["x=1"]}`, 2, `entry "platform/a/chart": it is not a JSON object`},
		{"a file with two values", `{} {}`, 2, "it holds more than one JSON value"},
	} {
		t.Run(c.name, func(t *testing.T) {
			lines, code := judge(tree(t, c.inputs))
			out := strings.Join(lines, "\n")
			if code != c.code || !strings.Contains(out, c.want) {
				t.Fatalf("exit %d, want %d; output:\n%s\nwant a line holding: %s", code, c.code, out, c.want)
			}
		})
	}
}

// TestTheFileOfTheTree judges the data file this tree holds.
func TestTheFileOfTheTree(t *testing.T) {
	root, err := filepath.Abs("../../../..")
	if err != nil {
		t.Fatal(err)
	}
	if lines, code := judge(root); code != 0 {
		t.Fatalf("exit %d:\n%s", code, strings.Join(lines, "\n"))
	}
}
