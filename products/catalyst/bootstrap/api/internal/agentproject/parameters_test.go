package agentproject

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	k8sjson "k8s.io/apimachinery/pkg/util/json"
	"sigs.k8s.io/yaml"

	"github.com/openova-io/openova/core/controllers/pkg/validate"
)

// published is the Blueprint in the file of this repository.
func published(t *testing.T, path string) *unstructured.Unstructured {
	t.Helper()
	raw, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		t.Fatal(err)
	}
	js, err := yaml.YAMLToJSON(raw)
	bp := &unstructured.Unstructured{}
	if err == nil {
		err = bp.UnmarshalJSON(js)
	}
	if err != nil {
		t.Fatalf("%s: %v", path, err)
	}
	return bp
}

func platformFile(dir string) string {
	return filepath.Join("..", "..", "..", "..", "..", "..", "platform", dir, "blueprint.yaml")
}

// TestNoParameterNamesASiblingsObject: with the published Blueprints, whose
// schemas are open and call each of these valid, no parameter gives an object
// of the Application a name, a namespace, a service account or a free
// manifest: neither on a create nor on an update.
func TestNoParameterNamesASiblingsObject(t *testing.T) {
	for _, c := range []struct{ name, dir, params, at string }{
		{"the sibling's server", "postgres", `{"instance":{"name":"wiki-pg"}}`, "instance.name"},
		{"a server in another Organization", "postgres", `{"instance":{"namespace":"globex"}}`, "instance.namespace"},
		{"the sibling's Application object", "postgres", `{"bootstrapOwned":{"enabled":true}}`, "bootstrapOwned"},
		{"the sibling's database", "wordpress-tenant", `{"database":{"cnpgClusterName":"wiki-db"}}`, "database"},
		{"the sibling's route", "wordpress-tenant", `{"gateway":{"name":"wiki-bp-wordpress-tenant","host":"wiki.example.test"}}`, "gateway"},
		{"the workspace's service account", "wordpress-tenant", `{"serviceAccount":{"create":false,"name":"agenity"}}`, "serviceAccount"},
		{"a renamed release", "wordpress-tenant", `{"fullnameOverride":"wiki"}`, "fullnameOverride"},
		{"a Pod under the workspace's service account", "langfuse", `{"langfuse":{"extraManifests":[{"apiVersion":"v1","kind":"Pod","metadata":{"name":"x","namespace":"globex"},"spec":{"serviceAccountName":"agenity"}}]}}`, "langfuse"},
	} {
		bp := published(t, platformFile(c.dir))
		schema, _, _ := unstructured.NestedMap(bp.Object, "spec", "configSchema")
		if rep, err := validate.Parameters(schema, decoded(t, c.params)); err != nil || !rep.Valid {
			t.Errorf("%s: the schema itself refuses it, so the case shows nothing: %v %v", c.name, err, rep.Errors)
		}
		mine := app("web", bp.GetName(), shopMark, nil)
		for method, call := range map[string][2]string{
			http.MethodPost: {installPath, `{"blueprintRef":{"name":"` + bp.GetName() + `","version":"1.0.0"},"name":"web2","parameters":` + c.params + `}`},
			http.MethodPut:  {installPath + "/web?namespace=acme", `{"parameters":` + c.params + `}`},
		} {
			r := newRig(t)
			r.live["blueprint//"+bp.GetName()] = bp
			r.put(t, mine, mine)
			code, out := r.call(agentFor("shop"), method, call[0], call[1])
			if code != http.StatusForbidden || out["error"] != "parameter-refused" || !strings.Contains(out["detail"], "parameter "+c.at) || r.calls != 0 {
				t.Errorf("%s: %s %d %v, the route ran %d times; want 403 parameter-refused for %s", c.name, method, code, out, r.calls, c.at)
			}
		}
	}
}

// TestWhatAnAgentSetsOnThePublishedBlueprints: the counts and the choices that
// these Blueprints declare pass, on the first create and beside what stands.
func TestWhatAnAgentSetsOnThePublishedBlueprints(t *testing.T) {
	for dir, params := range map[string][2]string{
		"postgres":         {`{"topology":{"mode":"singleton","instances":2}}`, `{"instance":{"name":"web"},"topology":{"mode":"singleton","instances":2}}`},
		"wordpress-tenant": {`{"replicas":2}`, `{"instance":{"name":"web"},"replicas":2}`},
		"langfuse":         {`{"replicas":2}`, `{"instance":{"name":"web"},"replicas":2}`},
	} {
		bp := published(t, platformFile(dir))
		mine := app("web", bp.GetName(), shopMark, map[string]any{"instance": map[string]any{"name": "web"}})
		r := newRig(t)
		r.live["blueprint//"+bp.GetName()] = bp
		if code, out := r.call(agentFor("shop"), http.MethodPost, installPath, `{"blueprintRef":{"name":"`+bp.GetName()+`","version":"1.0.0"},"name":"web2","parameters":`+params[0]+`}`); code != http.StatusOK {
			t.Errorf("%s: create %d %v", dir, code, out)
		}
		r.put(t, mine, mine)
		if code, out := r.call(agentFor("shop"), http.MethodPut, installPath+"/web?namespace=acme", `{"parameters":`+params[1]+`}`); code != http.StatusOK || r.calls != 2 {
			t.Errorf("%s: update %d %v", dir, code, out)
		}
	}
}

// TestParametersOfOddBodies: the parameters are judged as they are passed on,
// whatever the body makes of them; a key with a dot is not the path it spells.
func TestParametersOfOddBodies(t *testing.T) {
	stands := map[string]any{"a": map[string]any{"b": map[string]any{"fullnameOverride": "web-db"}}}
	for _, body := range []string{
		`{"parameters":{"a":{"b":{"fullnameOverride":"wiki-db"}},"a.b":{"fullnameOverride":"web-db"}}}`,
		`{"parameters":{"a":{"b":{"fullnameOverride":"web-db"}},"a.b":{"fullnameOverride":"web-db"}}}`,
		`{"parameters":{"replicas":2},"parameters":{"a":{"b":{"fullnameOverride":"wiki-db"}}}}`,
		`{"parameters":{"a":{"b":{"fullnameOverride":"wiki-db"}}},"PARAMETERS":{"replicas":2}}`,
		`{"parameters":{"a":{"b":{"\u0066ullnameOverride":"wiki-db"}}}}`,
		`{"parameters":{"a":{"b":{"fullnameOverride":["web-db"]}}}}`,
		`{"parameters":{"a":{"b":{"fullnameOverride":"web-db"}},"x":[[{"nameOverride":"wiki"}]]}}`,
		`{"parameters":{"replicas":2}}`, // it removes what stands
	} {
		r := newRig(t)
		mine := app("web", "bp-wordpress", shopMark, stands)
		r.put(t, mine, mine)
		if code, out := r.call(agentFor("shop"), http.MethodPut, installPath+"/web?namespace=acme", body); code != http.StatusForbidden || out["error"] != "parameter-refused" || r.calls != 0 {
			t.Errorf("%s: %d %v, the route ran %d times; want 403 parameter-refused", body, code, out, r.calls)
		}
	}
}

const everyKind = `{"type":"object","properties":{
	"replicas":{"type":"integer"},"ratio":{"type":"number"},"on":{"type":"boolean"},
	"mode":{"type":"string","enum":["one","two"]},"fixed":{"const":"x"},"size":{"enum":[1,null,{"name":"x"}]},
	"title":{"type":"string","x-catalyst-agent-settable":true},"notes":{"type":"object","x-catalyst-agent-settable":true},
	"shut":{"type":"integer","x-catalyst-agent-settable":false},"said":{"type":"string","x-catalyst-agent-settable":"true"},
	"name":{"type":"string"},"hosts":{"type":"array","items":{"type":"string"}},"free":{"type":"object","additionalProperties":true},
	"elsewhere":{"$ref":"#/definitions/x","type":"integer","properties":{"n":{"type":"integer"}}},
	"db":{"type":"object","additionalProperties":{"type":"integer"},"patternProperties":{"^x":{"type":"integer"}},"properties":{"count":{"type":"integer"},"name":{"type":"string"}}},
	"a.b":{"type":"integer"},"broken":true}}`

// TestParameterRefusal: by default a parameter is refused; what the schema
// declares by name as a number, a boolean, a choice or as an agent's passes,
// and so does what stays as it stands. at is the refused place, "" for none.
func TestParameterRefusal(t *testing.T) {
	schema := decoded(t, everyKind)
	for _, c := range []struct{ asked, stands, at string }{
		{`{"replicas":3,"ratio":0.5,"on":true,"mode":"two","fixed":"x","size":1}`, `{}`, ""},
		{`{"title":"Our shop","notes":{"any":["thing"]},"db":{"count":2},"a.b":1}`, `{}`, ""},
		{`{"mode":"three"}`, `{}`, "mode"},
		{`{"fixed":"y"}`, `{}`, "fixed"},
		{`{"size":{"name":"x"}}`, `{}`, "size"},
		{`{"title":null}`, `{}`, "title"},
		{`{"replicas":null}`, `{"replicas":1}`, "replicas"},
		{`{"replicas":"3"}`, `{}`, "replicas"},
		{`{"replicas":true}`, `{}`, "replicas"},
		{`{"on":1}`, `{}`, "on"},
		{`{"replicas":{"name":"wiki"}}`, `{}`, "replicas"},
		{`{"shut":1}`, `{}`, "shut"},
		{`{"said":"x"}`, `{}`, "said"},
		{`{"name":"wiki"}`, `{}`, "name"},
		{`{"hosts":["wiki.example.test"]}`, `{}`, "hosts"},
		{`{"free":{}}`, `{}`, "free"},
		{`{"elsewhere":1}`, `{}`, "elsewhere"},
		{`{"elsewhere":{"n":1}}`, `{}`, "elsewhere"},
		{`{"broken":1}`, `{}`, "broken"},
		{`{"db":{"name":"wiki"}}`, `{}`, "db.name"},
		{`{"db":{"x1":1}}`, `{}`, "db.x1"},
		{`{"db":{"other":1}}`, `{}`, "db.other"},
		{`{"db":1}`, `{}`, "db"},
		{`{"a":{"b":1}}`, `{}`, "a"},
		{`{"x.y":1}`, `{}`, `"x.y"`},
		{`{"undeclared":1}`, `{}`, "undeclared"},
		// What stands stays, is not changed, and is not removed.
		{`{"name":"web","hosts":["a"],"free":{"k":1.5},"replicas":2,"db":{"name":"web","count":2}}`, `{"name":"web","hosts":["a"],"free":{"k":1.5},"replicas":1,"db":{"name":"web","count":1}}`, ""},
		{`{}`, `{"replicas":1,"mode":"one","title":"x","db":{"count":1}}`, ""},
		{`{"name":"wiki"}`, `{"name":"web"}`, "name"},
		{`{}`, `{"name":"web"}`, "name"},
		{`{}`, `{"undeclared":"web"}`, "undeclared"},
		{`{"db":{}}`, `{"db":{"name":"web","count":1}}`, "db.name"},
		{`{"db":{"count":1}}`, `{"db":"web"}`, "db"},
		{`{"free":{"k":2}}`, `{"free":{"k":1}}`, "free"},
		{`{"hosts":["a","b"]}`, `{"hosts":["a"]}`, "hosts"},
	} {
		stands := map[string]any{}
		if err := k8sjson.Unmarshal([]byte(c.stands), &stands); err != nil { // as the file in Git is read
			t.Fatal(err)
		}
		got := parameterRefusal(schema, decoded(t, c.asked), stands)
		if (c.at == "") != (got == "") || !strings.HasPrefix(got, map[bool]string{false: "parameter " + c.at + " is not"}[c.at == ""]) {
			t.Errorf("%s over %s: %q, want a refusal of %q", c.asked, c.stands, got, c.at)
		}
	}
	const may = `"a.b" (integer), db.count (integer), fixed (one of "x"), mode (one of "one", "two"), notes (any value its schema allows), on (boolean), ratio (number), replicas (integer), size (one of 1), title (any value its schema allows).`
	if got := parameterRefusal(schema, decoded(t, `{"name":"x"}`), nil); !strings.Contains(got, "an agent may set "+may) {
		t.Errorf("the refusal does not say what the agent may set:\n%s", got)
	}
	for name, schema := range map[string]map[string]any{"no schema": nil, "an open schema": {"type": "object", "additionalProperties": true}} {
		if got := parameterRefusal(schema, decoded(t, `{"replicas":1}`), nil); !strings.Contains(got, "lets an agent set no parameter") {
			t.Errorf("%s: %q", name, got)
		}
	}
}

// TestMarkedParametersOfThePublishedBlueprints: a mark opens a property to an
// agent whatever the agent writes into it. Add one here with the reason why no
// template makes a name, a namespace, an address, a reference or a manifest of
// the value.
func TestMarkedParametersOfThePublishedBlueprints(t *testing.T) {
	reasons := map[string]string{}
	files := 0
	for _, dir := range []string{"platform", "products"} {
		paths, err := filepath.Glob(filepath.Join("..", "..", "..", "..", "..", "..", dir, "*", "blueprint.yaml"))
		if err != nil {
			t.Fatal(err)
		}
		files += len(paths)
		for _, path := range paths {
			bp := published(t, path)
			schema, _, _ := unstructured.NestedMap(bp.Object, "spec", "configSchema")
			for _, at := range marked(schema, nil) {
				if reasons[bp.GetName()+" "+at] == "" {
					t.Errorf("%s: %s is marked %s and has no reason here", bp.GetName(), at, SettableKey)
				}
			}
		}
	}
	if files < 50 {
		t.Fatalf("read %d Blueprints, want the repository's", files)
	}
}

// marked lists the places of v, a schema or a part of one, that carry the mark.
func marked(v any, at []string) []string {
	var out []string
	switch t := v.(type) {
	case map[string]any:
		for k, x := range t {
			if k == SettableKey {
				out = append(out, spelled(at))
			}
			out = append(out, marked(x, append(at[:len(at):len(at)], k))...)
		}
	case []any:
		for _, x := range t {
			out = append(out, marked(x, at)...)
		}
	}
	return out
}

// decoded reads an object as the gate reads a body.
func decoded(t *testing.T, s string) map[string]any {
	t.Helper()
	dec := json.NewDecoder(strings.NewReader(s))
	dec.UseNumber()
	out := map[string]any{}
	if err := dec.Decode(&out); err != nil {
		t.Fatalf("%s: %v", s, err)
	}
	return out
}
