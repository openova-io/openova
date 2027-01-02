package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const good = `configSchema:
    type: object
    properties:
      size: {type: integer}
      kind: {enum: [a, b]}
      names: {type: array, items: {type: string}}
      none: {type: object, maxProperties: 0}
      shut: {type: object, additionalProperties: false}
      labels:
        type: object
        additionalProperties: {type: string}
        x-catalyst-open-keys: labels of a Kubernetes object
    allOf:
      - if: {required: [size], properties: {size: {const: 1}}}
        then: {required: [names], properties: {names: {minItems: 1}}}
`

func tree(t *testing.T, files map[string]string) string {
	t.Helper()
	root := t.TempDir()
	for _, top := range []string{"platform", "products"} {
		if err := os.MkdirAll(filepath.Join(root, top), 0o750); err != nil {
			t.Fatal(err)
		}
	}
	for name, body := range files {
		p := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

func blueprint(schema string) string {
	return "kind: Blueprint\nmetadata: {name: bp-x}\nspec:\n  visibility: unlisted\n  " + schema
}

func TestEachOpenQuestionIsRed(t *testing.T) {
	prop := func(s string) string { return "configSchema: {type: object, properties: {a: " + s + "}}\n" }
	for name, tc := range map[string]struct {
		schema string
		want   string // "" when it is clean
	}{
		"clean":                        {good, ""},
		"offers nothing":               {"configSchema: {type: object, description: Nothing is offered.}\n", ""},
		"no schema":                    {"version: 1.0.0\n", "configSchema: is missing"},
		"an empty schema":              {"configSchema: {}\n", "configSchema: is missing"},
		"an object without names":      {prop("{type: object}"), "configSchema a: is an object that names no setting"},
		"one of two types":             {prop("{type: [object, 'null']}"), "configSchema a: is an object that names no setting"},
		"open without a reason":        {prop("{type: object, additionalProperties: true}"), "configSchema a: takes names of the installer's choice"},
		"open by a schema":             {prop("{type: object, additionalProperties: {type: string}}"), "configSchema a: takes names"},
		"an empty reason":              {prop("{type: object, additionalProperties: true, x-catalyst-open-keys: ' '}"), "configSchema a: takes names"},
		"an open root":                 {"configSchema: {type: object, additionalProperties: true}\n", "configSchema: takes names"},
		"a reason without an opening":  {prop("{type: object, additionalProperties: false, x-catalyst-open-keys: why}"), "but is not open"},
		"a list without items":         {prop("{type: array}"), "configSchema a: is a list that does not say"},
		"a setting without a type":     {prop("{description: a thing}"), "configSchema a: has no type"},
		"a setting that takes all":     {prop("true"), "configSchema a: is the schema `true`"},
		"inside a list":                {prop("{type: array, items: {type: object}}"), "configSchema a[]: is an object that names no setting"},
		"inside an open object":        {prop("{type: object, x-catalyst-open-keys: why, additionalProperties: {type: array}}"), "configSchema a.*: is a list"},
		"opened by a branch":           {"configSchema: {type: object, properties: {a: {type: object, properties: {b: {type: string}}}}, anyOf: [{properties: {a: {additionalProperties: true}}}]}\n", "configSchema a: takes names"},
		"a definition beside the root": {"configSchema: {type: object, properties: {a: {$ref: '#/$defs/x'}}, $defs: {x: {type: object}}}\n", "configSchema $defs/x: is an object that names no setting"},
	} {
		var out bytes.Buffer
		code := run(tree(t, map[string]string{"platform/x/blueprint.yaml": blueprint(tc.schema)}), &out)
		if tc.want == "" && code != 0 || tc.want != "" && (code != 1 || !strings.Contains(out.String(), tc.want)) {
			t.Errorf("%s: exit %d\n%s", name, code, out.String())
		}
	}
}

// A Blueprint is found by its file and its kind, wherever it lies under the two
// folders, and beside other documents of its file.
func TestABlueprintNobodyListedIsFound(t *testing.T) {
	root := tree(t, map[string]string{
		"platform/x/blueprint.yaml":              blueprint(good),
		"platform/crds/blueprint.yaml":           "kind: CustomResourceDefinition\nspec: {}\n",
		"products/new/deep/chart/blueprint.yaml": "---\n---\nkind: ConfigMap\n---\n" + blueprint("version: 1.0.0\n"),
	})
	var out bytes.Buffer
	if code := run(root, &out); code != 1 || !strings.Contains(out.String(), "products/new/deep/chart/blueprint.yaml (bp-x): configSchema: is missing") {
		t.Errorf("exit %d\n%s", code, out.String())
	}
	if !strings.Contains(out.String(), "2 Blueprints, 1 objects open with a reason, 1 findings") {
		t.Errorf("the count: %s", out.String())
	}
}

// A chart of another repository has its Blueprint in the register and no file of its own.
func TestABlueprintOfTheRegisterIsJudged(t *testing.T) {
	for name, tc := range map[string]struct {
		register string
		code     int
		want     string
	}{
		"no entry":        {"entries: []\n", 0, "1 Blueprints, 1 objects open with a reason, 0 findings"},
		"no schema":       {"entries:\n- version: 1.0.0\n  blueprint: {kind: Blueprint, metadata: {name: bp-y}, spec: {}}\n", 1, "external.yaml (bp-y): configSchema: is missing"},
		"a schema":        {"entries:\n- blueprint: {kind: Blueprint, metadata: {name: bp-y}, spec: {configSchema: {type: object}}}\n", 0, "2 Blueprints"},
		"no Blueprint":    {"entries:\n- version: 1.0.0\n", 2, "entry 1 holds no Blueprint"},
		"another form":    {"entries: {}\n", 2, "no list of entries"},
		"no such a thing": {"", 0, "1 Blueprints"},
	} {
		files := map[string]string{"platform/x/blueprint.yaml": blueprint(good)}
		if tc.register != "" {
			files["platform/_catalog/external.yaml"] = tc.register
		}
		var out bytes.Buffer
		if code := run(tree(t, files), &out); code != tc.code || !strings.Contains(out.String(), tc.want) {
			t.Errorf("%s: exit %d\n%s", name, code, out.String())
		}
	}
}

func TestWhatCannotBeReadIsNoPass(t *testing.T) {
	for name, files := range map[string]map[string]string{
		"no file":      {},
		"no Blueprint": {"platform/x/blueprint.yaml": "kind: ConfigMap\n"},
		"no YAML":      {"platform/x/blueprint.yaml": "kind: [\n"},
	} {
		if code := run(tree(t, files), &bytes.Buffer{}); code != 2 {
			t.Errorf("%s: exit %d", name, code)
		}
	}
}

func TestTheTree(t *testing.T) {
	var out bytes.Buffer
	if code := run("../../../..", &out); code != 0 {
		t.Errorf("exit %d\n%s", code, out.String())
	}
}
