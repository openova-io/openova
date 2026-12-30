package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// repoRoot is the repository root seen from this package's folder.
const repoRoot = "../../../.."

// copyTree copies the two pinned schemas and every golden of the export into a new
// folder laid out like the repository and returns its root.
func copyTree(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	names := []string{Kinds[0].schema, Kinds[1].schema}
	goldens, err := filepath.Glob(filepath.Join(repoRoot, GoldenDir, "*.json"))
	if err != nil || len(goldens) == 0 {
		t.Fatalf("no golden under %s: %v", GoldenDir, err)
	}
	for _, g := range goldens {
		names = append(names, filepath.Join(GoldenDir, filepath.Base(g)))
	}
	for _, n := range names {
		b, err := os.ReadFile(filepath.Clean(filepath.Join(repoRoot, n)))
		if err != nil {
			t.Fatal(err)
		}
		write(t, root, n, b)
	}
	return root
}

func write(t *testing.T, root, name string, b []byte) {
	t.Helper()
	p := filepath.Join(root, name)
	if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, b, 0o600); err != nil {
		t.Fatal(err)
	}
}

// edit decodes one golden of the copied tree, lets change alter it and writes it back.
func edit(t *testing.T, root, golden string, change func(doc map[string]any)) {
	t.Helper()
	p := filepath.Clean(filepath.Join(root, GoldenDir, golden))
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	x, err := decode(b)
	if err != nil {
		t.Fatal(err)
	}
	doc := x.(map[string]any)
	change(doc)
	out, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	write(t, root, filepath.Join(GoldenDir, golden), out)
}

func obj(x any, keys ...string) map[string]any {
	for _, k := range keys {
		x = x.(map[string]any)[k]
	}
	return x.(map[string]any)
}

func TestTheTreeHolds(t *testing.T) {
	var out, errw bytes.Buffer
	if code := run([]string{"-root", repoRoot}, &out, &errw); code != 0 {
		t.Fatalf("exit %d\n%s%s", code, out.String(), errw.String())
	}
	res, err := Check(repoRoot)
	if err != nil {
		t.Fatal(err)
	}
	if res.Counted["component-definition"] == 0 || res.Counted["assessment-results"] == 0 {
		t.Fatalf("validated %v, want at least one golden of each kind", res.Counted)
	}
}

// Every rule of the guard can fail: each case breaks the copied tree one way and names
// the finding it must produce.
func TestEveryRuleCanFail(t *testing.T) {
	cases := []struct {
		name   string
		break_ func(t *testing.T, root string)
		want   string
	}{
		{"a required key is missing", func(t *testing.T, root string) {
			edit(t, root, "component-definition.json", func(d map[string]any) {
				delete(obj(d, "component-definition", "metadata"), "title")
			})
		}, "schema " + GoldenDir + "/component-definition.json: $.component-definition.metadata: title is required"},
		{"a key the model does not have", func(t *testing.T, root string) {
			edit(t, root, "assessment-results-fw.json", func(d map[string]any) {
				obj(d, "assessment-results")["score"] = "50"
			})
		}, "$.assessment-results: score is not a property of this object"},
		{"a uuid that is not one", func(t *testing.T, root string) {
			edit(t, root, "assessment-results-nat.json", func(d map[string]any) {
				obj(d, "assessment-results")["uuid"] = "not-a-uuid"
			})
		}, `$.assessment-results.uuid: "not-a-uuid" does not match`},
		{"a time without its zone", func(t *testing.T, root string) {
			edit(t, root, "component-definition.json", func(d map[string]any) {
				obj(d, "component-definition", "metadata")["last-modified"] = "2026-12-05T10:00:00"
			})
		}, "$.component-definition.metadata.last-modified:"},
		{"an empty list where the model wants one item", func(t *testing.T, root string) {
			edit(t, root, "assessment-results-fw.json", func(d map[string]any) {
				obj(d, "assessment-results")["results"] = []any{}
			})
		}, "$.assessment-results.results: has 0 items, want at least 1"},
		{"a number where the model wants a string", func(t *testing.T, root string) {
			edit(t, root, "assessment-results-dated.json", func(d map[string]any) {
				obj(d, "assessment-results", "metadata")["version"] = json.Number("3")
			})
		}, "$.assessment-results.metadata.version: is integer, want string"},
		{"a schema file that is not the pinned bytes", func(t *testing.T, root string) {
			b, err := os.ReadFile(filepath.Clean(filepath.Join(root, Kinds[1].schema)))
			if err != nil {
				t.Fatal(err)
			}
			write(t, root, Kinds[1].schema, append(b, '\n'))
		}, "pin " + Kinds[1].schema + ": SHA-256 is"},
		{"a golden of another model", func(t *testing.T, root string) {
			write(t, root, filepath.Join(GoldenDir, "catalog.json"), []byte(`{"catalog":{}}`))
		}, "kind " + GoldenDir + "/catalog.json: holds 0 of the top-level keys"},
		{"a golden that is not JSON", func(t *testing.T, root string) {
			write(t, root, filepath.Join(GoldenDir, "broken.json"), []byte(`{"assessment-results":`))
		}, "schema " + GoldenDir + "/broken.json: is not one JSON document"},
		{"no golden of one kind", func(t *testing.T, root string) {
			if err := os.Remove(filepath.Join(root, GoldenDir, "component-definition.json")); err != nil {
				t.Fatal(err)
			}
		}, "missing " + GoldenDir + "/*.json: no golden is a component-definition document"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			root := copyTree(t)
			c.break_(t, root)
			var out, errw bytes.Buffer
			code := run([]string{"-root", root}, &out, &errw)
			if code != 1 || !strings.Contains(out.String(), c.want) {
				t.Fatalf("exit %d, want 1 with %q\nstdout:\n%s\nstderr:\n%s", code, c.want, out.String(), errw.String())
			}
		})
	}
}

func TestATreeItCannotReadStops(t *testing.T) {
	cases := []struct {
		name   string
		break_ func(t *testing.T, root string)
		want   string
	}{
		{"no schema file", func(t *testing.T, root string) {
			if err := os.Remove(filepath.Join(root, Kinds[0].schema)); err != nil {
				t.Fatal(err)
			}
		}, Kinds[0].schema},
		{"a schema keyword the validator does not implement", func(t *testing.T, root string) {
			write(t, root, Kinds[0].schema, []byte(`{"type":"object","maxItems":3}`))
		}, `keyword "maxItems" is not implemented`},
		{"a reference that names nothing", func(t *testing.T, root string) {
			write(t, root, Kinds[0].schema, []byte(`{"properties":{"a":{"$ref":"#nowhere"}}}`))
		}, `$ref "#nowhere" does not resolve`},
		{"an additionalProperties schema", func(t *testing.T, root string) {
			write(t, root, Kinds[0].schema, []byte(`{"additionalProperties":{"type":"string"}}`))
		}, "additionalProperties is implemented as false only"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			root := copyTree(t)
			c.break_(t, root)
			var out, errw bytes.Buffer
			code := run([]string{"-root", root}, &out, &errw)
			if code != 2 || !strings.Contains(errw.String(), c.want) {
				t.Fatalf("exit %d, want 2 with %q\nstdout:\n%s\nstderr:\n%s", code, c.want, out.String(), errw.String())
			}
		})
	}
}

// The validator on small schemas: the anchor beside a $ref, allOf, anyOf, the formats.
func TestValidator(t *testing.T) {
	const s = `{
	  "definitions": {
	    "Str": {"type": "string", "pattern": "^\\S+$"},
	    "named": {"$id": "#field_named", "$ref": "#/definitions/Str"},
	    "kind": {"anyOf": [{"$ref": "#/definitions/Str"}, {"enum": [1, 2]}]},
	    "both": {"allOf": [{"$ref": "#/definitions/Str"}, {"enum": ["a", "b"]}]}
	  },
	  "type": "object",
	  "properties": {
	    "n": {"$ref": "#field_named"},
	    "k": {"$ref": "#/definitions/kind"},
	    "b": {"$ref": "#/definitions/both"},
	    "t": {"type": "string", "format": "date-time"},
	    "u": {"type": "string", "format": "uri"},
	    "r": {"type": "string", "format": "uri-reference"},
	    "e": {"type": "string", "format": "email"},
	    "i": {"type": "integer", "minimum": 1},
	    "l": {"type": "array", "minItems": 1, "items": {"$ref": "#field_named"}}
	  },
	  "required": ["n"],
	  "additionalProperties": false
	}`
	x, err := decode([]byte(s))
	if err != nil {
		t.Fatal(err)
	}
	sc, err := compile(x.(map[string]any))
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct{ doc, want string }{
		{`{"n":"x","k":2,"b":"a","t":"2026-12-05T10:00:00.5Z","u":"https://a.b/c","r":"#x","e":"a@b.c","i":1,"l":["y"]}`, ""},
		{`{"n":"two words"}`, `$.n: "two words" does not match ^\S+$`},
		{`{"n":"x","k":3}`, "$.k: matches none of 2 anyOf schemas"},
		{`{"n":"x","b":"c"}`, `$.b: "c" is not one of ["a","b"]`},
		{`{"n":"x","t":"5 Dec"}`, `$.t: "5 Dec" is not a valid date-time`},
		{`{"n":"x","u":"/relative"}`, `$.u: "/relative" is not a valid uri`},
		{`{"n":"x","r":"%zz"}`, `$.r: "%zz" is not a valid uri-reference`},
		{`{"n":"x","e":"nobody"}`, `$.e: "nobody" is not a valid email`},
		{`{"n":"x","i":0}`, "$.i: 0 is below 1"},
		{`{"n":"x","i":1.5}`, "$.i: is number, want integer"},
		{`{"n":"x","l":[]}`, "$.l: has 0 items, want at least 1"},
		{`{"n":"x","l":["a b"]}`, `$.l[0]: "a b" does not match`},
		{`{}`, "$: n is required"},
		{`{"n":"x","z":1}`, "$: z is not a property of this object"},
		{`[]`, "$: is array, want object"},
	}
	for _, c := range cases {
		doc, err := decode([]byte(c.doc))
		if err != nil {
			t.Fatal(err)
		}
		got := strings.Join(sc.validate(doc), "\n")
		if c.want == "" && got != "" || !strings.Contains(got, c.want) {
			t.Errorf("%s: got %q, want %q", c.doc, got, c.want)
		}
	}
}

func TestTwoAnchorsOfOneNameStop(t *testing.T) {
	x, err := decode([]byte(`{"definitions":{"a":{"$id":"#x"},"b":{"$id":"#x"}}}`))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := compile(x.(map[string]any)); err == nil || !strings.Contains(err.Error(), "anchor #x is written twice") {
		t.Fatalf("err %v, want the anchor written twice", err)
	}
}
