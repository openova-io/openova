package agentproject

import (
	"encoding/json"
	"errors"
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
			r.offer(bp)
			r.put(t, mine, mine)
			code, out := r.call(agentFor("shop"), method, call[0], call[1])
			if code != http.StatusForbidden || out["error"] != "parameter-refused" || !strings.Contains(out["detail"], "parameter "+c.at) || r.calls != 0 {
				t.Errorf("%s: %s %d %v, the route ran %d times; want 403 parameter-refused for %s", c.name, method, code, out, r.calls, c.at)
			}
		}
	}
}

// TestWhatAnAgentSetsOnThePublishedBlueprints: the number of instances that
// these Blueprints declare passes, on the first create and beside what stands.
func TestWhatAnAgentSetsOnThePublishedBlueprints(t *testing.T) {
	for dir, params := range map[string][2]string{
		"postgres":         {`{"topology":{"instances":2}}`, `{"instance":{"name":"web"},"topology":{"instances":2}}`},
		"wordpress-tenant": {`{"wordpress":{"replicas":2}}`, `{"instance":{"name":"web"},"wordpress":{"replicas":2}}`},
		"langfuse":         {`{"replicas":2}`, `{"instance":{"name":"web"},"replicas":2}`},
	} {
		bp := published(t, platformFile(dir))
		mine := app("web", bp.GetName(), shopMark, map[string]any{"instance": map[string]any{"name": "web"}})
		r := newRig(t)
		r.offer(bp)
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
	"replicas":{"type":"integer"},"shards":{"type":"integer"},"ratio":{"type":"number"},"on":{"type":"boolean"},
	"mode":{"type":"string","enum":["one","two"]},"fixed":{"const":"x"},"size":{"enum":[1,null,{"name":"x"}]},
	"title":{"type":"string","x-catalyst-agent-settable":true},"notes":{"type":"object","x-catalyst-agent-settable":true},
	"debug":{"type":"boolean","x-catalyst-agent-settable":true},"days":{"type":"integer","x-catalyst-agent-settable":true},
	"shut":{"properties":{"replicas":{"type":"integer","x-catalyst-agent-settable":false},"instances":{"type":"integer","x-catalyst-agent-settable":"true"}}},
	"odd":{"properties":{"replicas":{"type":"string"},"instances":{"type":"number"},"Replicas":{"type":"integer"}}},
	"said":{"type":"string","x-catalyst-agent-settable":"true"},
	"name":{"type":"string"},"hosts":{"type":"array","items":{"type":"string"}},"free":{"type":"object","additionalProperties":true},
	"elsewhere":{"$ref":"#/definitions/x","type":"integer","properties":{"replicas":{"type":"integer"}}},
	"db":{"type":"object","additionalProperties":{"type":"integer"},"patternProperties":{"^x":{"type":"integer"}},"properties":{"instances":{"type":"integer"},"name":{"type":"string"}}},
	"a.b":{"type":"integer"},"broken":true}}`

// TestParameterRefusal: by default a parameter is refused, also a number, a
// boolean and a choice; the number of instances and what the schema marks as an
// agent's pass, and so does what stays as it stands. at is the refused place, ""
// for none.
func TestParameterRefusal(t *testing.T) {
	schema := decoded(t, everyKind)
	for _, c := range []struct{ asked, stands, at string }{
		{`{"replicas":3,"db":{"instances":2}}`, `{}`, ""},
		{`{"title":"Our shop","notes":{"any":["thing"]},"debug":true,"days":7}`, `{"debug":false,"days":1}`, ""},
		{`{"shards":1}`, `{}`, "shards"},
		{`{"shards":1}`, `{"shards":512}`, "shards"},
		{`{}`, `{"shards":512}`, "shards"},
		{`{"ratio":0.5}`, `{}`, "ratio"},
		{`{"on":true}`, `{}`, "on"},
		{`{"on":true}`, `{"on":false}`, "on"},
		{`{"mode":"two"}`, `{}`, "mode"},
		{`{"mode":"two"}`, `{"mode":"one"}`, "mode"},
		{`{"fixed":"x"}`, `{}`, "fixed"},
		{`{"size":1}`, `{}`, "size"},
		{`{"a.b":1}`, `{}`, `"a.b"`},
		{`{"odd":{"replicas":"3"}}`, `{}`, "odd.replicas"},
		{`{"odd":{"instances":3}}`, `{}`, "odd.instances"},
		{`{"odd":{"Replicas":3}}`, `{}`, "odd.Replicas"},
		{`{"size":{"name":"x"}}`, `{}`, "size"},
		{`{"title":null}`, `{}`, "title"},
		{`{"replicas":null}`, `{"replicas":1}`, "replicas"},
		{`{"replicas":"3"}`, `{}`, "replicas"},
		{`{"replicas":true}`, `{}`, "replicas"},
		{`{"replicas":{"name":"wiki"}}`, `{}`, "replicas"},
		{`{"shut":{"replicas":1}}`, `{}`, "shut.replicas"},
		{`{"shut":{"instances":1}}`, `{}`, "shut.instances"},
		{`{"said":"x"}`, `{}`, "said"},
		{`{"name":"wiki"}`, `{}`, "name"},
		{`{"hosts":["wiki.example.test"]}`, `{}`, "hosts"},
		{`{"free":{}}`, `{}`, "free"},
		{`{"elsewhere":1}`, `{}`, "elsewhere"},
		{`{"elsewhere":{"replicas":1}}`, `{}`, "elsewhere"},
		{`{"broken":1}`, `{}`, "broken"},
		{`{"db":{"name":"wiki"}}`, `{}`, "db.name"},
		{`{"db":{"x1":1}}`, `{}`, "db.x1"},
		{`{"db":{"other":1}}`, `{}`, "db.other"},
		{`{"db":1}`, `{}`, "db"},
		{`{"a":{"b":1}}`, `{}`, "a"},
		{`{"x.y":1}`, `{}`, `"x.y"`},
		{`{"undeclared":1}`, `{}`, "undeclared"},
		// What stands stays, is not changed, and is not removed.
		{`{"name":"web","hosts":["a"],"free":{"k":1.5},"replicas":2,"on":true,"shards":512,"db":{"name":"web","instances":2}}`, `{"name":"web","hosts":["a"],"free":{"k":1.5},"replicas":1,"on":true,"shards":512,"db":{"name":"web","instances":1}}`, ""},
		{`{}`, `{"replicas":1,"title":"x","db":{"instances":1}}`, ""},
		{`{"name":"wiki"}`, `{"name":"web"}`, "name"},
		{`{}`, `{"name":"web"}`, "name"},
		{`{}`, `{"undeclared":"web"}`, "undeclared"},
		{`{"db":{}}`, `{"db":{"name":"web","instances":1}}`, "db.name"},
		{`{"db":{"instances":1}}`, `{"db":"web"}`, "db"},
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
	const may = `days (any value its schema allows), db.instances (integer), debug (any value its schema allows), notes (any value its schema allows), replicas (integer), title (any value its schema allows).`
	if got := parameterRefusal(schema, decoded(t, `{"name":"x"}`), nil); !strings.Contains(got, "an agent may set "+may) {
		t.Errorf("the refusal does not say what the agent may set:\n%s", got)
	}
	for name, schema := range map[string]map[string]any{"no schema": nil, "an open schema": {"type": "object", "additionalProperties": true}} {
		if got := parameterRefusal(schema, decoded(t, `{"replicas":1}`), nil); !strings.Contains(got, "lets an agent set no parameter") {
			t.Errorf("%s: %q", name, got)
		}
	}
}

// TestAnAgentChangesTheInstancesAndTheVersionOnly: of the published Blueprints a
// boolean, a choice and a number that is no count of instances stay a person's,
// on a create and on a change, beside a new version too; the count and the
// version pass together. mode loses its own mark here, so the rule alone decides.
func TestAnAgentChangesTheInstancesAndTheVersionOnly(t *testing.T) {
	product := filepath.Join("..", "..", "..", "..", "..", "..", "products", "cortex", "blueprint.yaml")
	for _, c := range []struct{ name, file, stands, asks, at string }{
		{"a boolean", product, `{"policy":{"allowExternalModels":false}}`, `{"policy":{"allowExternalModels":true}}`, "policy.allowExternalModels"},
		{"a boolean of the network", platformFile("vllm"), `{}`, `{"networkPolicy":{"hubEgress":true}}`, "networkPolicy.hubEgress"},
		{"a number", platformFile("temporal"), `{"historyShards":512}`, `{"historyShards":1}`, "historyShards"},
		{"a choice", platformFile("postgres"), `{"topology":{"mode":"active-hot-standby"}}`, `{"topology":{"mode":"singleton"}}`, "topology.mode"},
		{"a parameter that is not declared", platformFile("postgres"), `{}`, `{"topology":{"replicas":2}}`, "topology.replicas"},
		{"the instances", platformFile("postgres"), `{"topology":{"instances":1}}`, `{"topology":{"instances":2}}`, ""},
	} {
		bp := published(t, c.file)
		unstructured.RemoveNestedField(bp.Object, "spec", "configSchema", "properties", "topology", "properties", "mode", SettableKey)
		stands := map[string]any{}
		if err := k8sjson.Unmarshal([]byte(c.stands), &stands); err != nil {
			t.Fatal(err)
		}
		mine := app("web", bp.GetName(), shopMark, stands) // at 1.0.0
		older := bp.DeepCopy()
		_ = unstructured.SetNestedField(older.Object, "1.0.0", "spec", "version")
		for how, call := range map[string][3]string{
			"a create":                    {http.MethodPost, installPath, `{"blueprintRef":{"name":"` + bp.GetName() + `","version":"1.0.0"},"name":"web2","parameters":` + c.asks + `}`},
			"a change":                    {http.MethodPut, installPath + "/web?namespace=acme", `{"parameters":` + c.asks + `}`},
			"a change beside the version": {http.MethodPut, installPath + "/web?namespace=acme", `{"version":"1.1.0","parameters":` + c.asks + `}`},
		} {
			r := newRig(t)
			r.offer(bp)
			if how == "a change beside the version" {
				_ = unstructured.SetNestedField(r.live["blueprint//"+bp.GetName()].Object, "1.1.0", "spec", "version")
				r.catalog = serving(older)
			}
			if how != "a create" {
				r.put(t, mine, mine)
				r.live["helmrelease/acme/web"] = release("web", "web", "web")
			}
			code, out := r.call(agentFor("shop"), call[0], call[1], call[2])
			if c.at == "" {
				if code != http.StatusOK || r.calls != 1 {
					t.Errorf("%s, %s: %d %v, want it to reach the route", c.name, how, code, out)
				}
			} else if code != http.StatusForbidden || out["error"] != "parameter-refused" || !strings.HasPrefix(out["detail"], "parameter "+c.at+" is not an agent's to set") || r.calls != 0 {
				t.Errorf("%s, %s: %d %v, the route ran %d times; want 403 parameter-refused for %s", c.name, how, code, out, r.calls, c.at)
			}
		}
	}
}

// serving is a catalog that has these Blueprints, each at its own version.
func serving(bps ...*unstructured.Unstructured) Catalog {
	return func(_ *http.Request, blueprint, version string) (map[string]any, error) {
		for _, bp := range bps {
			if bp.GetName() == blueprint && versionOf(bp) == version {
				return bp.Object, nil
			}
		}
		return nil, errors.New("not in the catalog")
	}
}

// TestBothVersionsDecideAParameter: the version an Application runs and the one
// it moves to, or the cluster carries, must both leave a parameter to the agent.
// A mark that only the new version has opens nothing in the change that brings
// this version; it does in the next one. A version the catalog does not tell of
// opens nothing, and the version alone still moves.
func TestBothVersionsDecideAParameter(t *testing.T) {
	const count, open = `{"properties":{"replicas":{"type":"integer"},"title":{"type":"string"}}}`,
		`{"properties":{"replicas":{"type":"integer"},"title":{"type":"string","x-catalyst-agent-settable":true}}}`
	const shut = `{"properties":{"replicas":{"type":"integer","x-catalyst-agent-settable":false}}}`
	for _, c := range []struct {
		name       string
		runs, next string // the schema of 1.0.0, "" when the catalog has none, and of 1.1.0 in the cluster
		at, body   string // the version in the file and what the agent asks
		want       string // part of the refusal, "" when it passes
	}{
		{"the instances and the version", count, count, "1.0.0", `{"version":"1.1.0","parameters":{"replicas":2}}`, ""},
		{"a mark of both and the version", open, open, "1.0.0", `{"version":"1.1.0","parameters":{"title":"x"}}`, ""},
		{"a mark of the new version alone", count, open, "1.0.0", `{"version":"1.1.0","parameters":{"title":"x"}}`, "version 1.0.0 of Blueprint bp-wordpress, which the Application runs, decides this too: parameter title"},
		{"the same without the version", count, open, "1.0.0", `{"parameters":{"title":"x"}}`, "version 1.0.0 of Blueprint bp-wordpress"},
		{"the same once it runs the new version", count, open, "1.1.0", `{"parameters":{"title":"x"}}`, ""},
		{"a mark of the old version alone", open, count, "1.0.0", `{"version":"1.1.0","parameters":{"title":"x"}}`, "parameter title is not"},
		{"instances that the old version closes", shut, count, "1.0.0", `{"version":"1.1.0","parameters":{"replicas":2}}`, "version 1.0.0 of Blueprint bp-wordpress"},
		{"instances that the new version closes", count, shut, "1.0.0", `{"version":"1.1.0","parameters":{"replicas":2}}`, "parameter replicas is not"},
		{"instances the old version does not declare", `{"properties":{}}`, count, "1.0.0", `{"version":"1.1.0","parameters":{"replicas":2}}`, "version 1.0.0 of Blueprint bp-wordpress"},
		{"an unread version", "", count, "1.0.0", `{"version":"1.1.0","parameters":{"replicas":2}}`, `Move the Application to version "1.1.0" in a change of its own`},
		{"an unread version and no change of a parameter", "", count, "1.0.0", `{"version":"1.1.0","parameters":{}}`, ""},
		{"an unread version and the version alone", "", count, "1.0.0", `{"version":"1.1.0"}`, ""},
		{"no parameter before the version rule", open, open, "1.0.0", `{"version":"1.2.0","parameters":{"title":"x"}}`, `which is "1.1.0"`},
	} {
		r := newRig(t)
		now := r.live["blueprint//bp-wordpress"]
		older := now.DeepCopy()
		_ = unstructured.SetNestedMap(now.Object, decoded(t, c.next), "spec", "configSchema")
		_ = unstructured.SetNestedField(now.Object, "1.1.0", "spec", "version")
		r.catalog = serving()
		if c.runs != "" {
			_ = unstructured.SetNestedMap(older.Object, decoded(t, c.runs), "spec", "configSchema")
			r.catalog = serving(older)
		}
		mine := app("web", "bp-wordpress", shopMark, nil)
		_ = unstructured.SetNestedField(mine.Object, c.at, "spec", "blueprintRef", "version")
		r.put(t, mine, mine)
		r.live["helmrelease/acme/web"] = release("web", "web", "web")
		code, out := r.call(agentFor("shop"), http.MethodPut, installPath+"/web?namespace=acme", c.body)
		if c.want == "" {
			if code != http.StatusOK || r.calls != 1 {
				t.Errorf("%s: %d %v, want it to reach the route", c.name, code, out)
			}
		} else if code != http.StatusForbidden || !strings.Contains(out["detail"], c.want) || r.calls != 0 {
			t.Errorf("%s: %d %v, the route ran %d times; want 403 with %q", c.name, code, out, r.calls, c.want)
		}
	}
	// A catalog that serves another version than the one asked for tells nothing.
	r := newRig(t)
	other := r.live["blueprint//bp-wordpress"].DeepCopy()
	_ = unstructured.SetNestedField(r.live["blueprint//bp-wordpress"].Object, "1.1.0", "spec", "version")
	_ = unstructured.SetNestedField(other.Object, "0.9.0", "spec", "version")
	r.catalog = func(*http.Request, string, string) (map[string]any, error) { return other.Object, nil }
	mine := app("web", "bp-wordpress", shopMark, nil)
	r.put(t, mine, mine)
	r.live["helmrelease/acme/web"] = release("web", "web", "web")
	if code, out := r.call(agentFor("shop"), http.MethodPut, installPath+"/web?namespace=acme", `{"parameters":{"replicas":2}}`); code != http.StatusForbidden || !strings.Contains(out["detail"], "could not be read") || r.calls != 0 {
		t.Errorf("another version than asked for: %d %v, %d runs", code, out, r.calls)
	}
}

// TestMarkedParametersOfThePublishedBlueprints: a mark opens a property to an
// agent whatever the agent writes into it. Add one here with the reason why no
// template makes a name, a namespace, an address, a reference or a manifest of
// the value.
func TestMarkedParametersOfThePublishedBlueprints(t *testing.T) {
	reasons := map[string]string{
		stageBlueprint + " properties.image": "the image is what a staging runs; it is the image of its one container and nothing else, by digest, in a Pod without an account token or a secret",
		stageBlueprint + " properties.port":  "a number from 1024 on: the port of that container and of its own Service",
	}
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

// marked lists the places of v, a schema or a part of one, that the mark opens.
func marked(v any, at []string) []string {
	var out []string
	switch t := v.(type) {
	case map[string]any:
		for k, x := range t {
			if k == SettableKey && x == true {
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
