package binding

import (
	"reflect"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/capability"
)

// TestPlan — Reuse plans the consumer's Contexts on an instance: a second element with an alias of its own
// joins the write of the first, and an entry the instance already holds (one name and one alias, or a name
// without an alias) is refused 409 context-exists, leaves its target as it was and plans no write. Writes lists
// one write for each Application in the order of the list; AppendTo puts every Context on the file.
func TestPlan(t *testing.T) {
	app := func(name string, params map[string]interface{}) *unstructured.Unstructured {
		return &unstructured.Unstructured{Object: map[string]interface{}{"apiVersion": "apps.openova.io/v1", "kind": "Application",
			"metadata": map[string]interface{}{"name": name, "namespace": "acme"}, "spec": map[string]interface{}{"parameters": params}}}
	}
	entry := func(alias string) map[string]interface{} {
		return map[string]interface{}{"name": "wiki", "alias": alias}
	}
	shared := app("shared", map[string]interface{}{"replicas": int64(1)})
	nameOnly := app("name-only", map[string]interface{}{"buckets": []interface{}{map[string]interface{}{"name": "wiki"}}})
	taken := app("taken", map[string]interface{}{"buckets": []interface{}{entry("media")}})

	var p Plan
	provider := app("wiki-objects", map[string]interface{}{})
	p.Create("acme", "acme.example", "bucket", provider)
	reused := shared.DeepCopy()
	for _, step := range []struct {
		target *unstructured.Unstructured
		alias  string
	}{{reused, "archive"}, {shared.DeepCopy(), "media"}} {
		if r := p.Reuse(step.target, "buckets", "bucket", entry(step.alias)); r != nil {
			t.Fatalf("reuse of shared as %s refused: %+v", step.alias, r)
		}
	}
	refusals := []struct {
		target *unstructured.Unstructured
		entry  map[string]interface{}
		want   string
	}{
		{shared, entry("media"), `instance "shared" already declares Context bucket/wiki with alias media`},
		{shared, map[string]interface{}{"name": "wiki"}, `instance "shared" already declares Context bucket/wiki`},
		{nameOnly, entry("media"), `instance "name-only" already declares Context bucket/wiki with alias media`},
		{taken, entry("media"), `instance "taken" already declares Context bucket/wiki with alias media`},
	}
	for _, rc := range refusals {
		target, want := rc.target.DeepCopy(), Refusal{Status: 409, Code: "context-exists", Message: rc.want}
		r := p.Reuse(target, "buckets", "bucket", rc.entry)
		if r == nil || *r != want {
			t.Fatalf("Reuse of %s = %+v, want %+v", rc.target.GetName(), r, want)
		}
		if !reflect.DeepEqual(target.Object, rc.target.Object) {
			t.Fatalf("a refused Reuse changed %s: %#v", rc.target.GetName(), target.Object)
		}
	}

	both := []map[string]interface{}{entry("archive"), entry("media")}
	want := []PlannedWrite{
		{Obj: provider, Namespace: "acme", Org: "acme.example", Kind: "bucket", Create: true},
		{Obj: reused, Namespace: "acme", Org: "acme", Kind: "bucket", valuesKey: "buckets", entries: both},
	}
	got := p.Writes()
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("Writes = %+v, want %+v", got, want)
	}
	file := shared.DeepCopy()
	if r := got[1].AppendTo(file); r != nil {
		t.Fatalf("AppendTo refused: %+v", r)
	}
	wantParams := map[string]interface{}{"replicas": int64(1), "buckets": []interface{}{entry("archive"), entry("media")}}
	for name, obj := range map[string]*unstructured.Unstructured{"planned object": reused, "file": file} {
		if params, _, _ := unstructured.NestedMap(obj.Object, "spec", "parameters"); !reflect.DeepEqual(params, wantParams) {
			t.Fatalf("%s parameters = %#v, want %#v", name, params, wantParams)
		}
	}
	if r := got[1].AppendTo(taken.DeepCopy()); r == nil || r.Code != "context-exists" {
		t.Fatalf("AppendTo of a file that holds the Context = %+v, want context-exists", r)
	}
}

// TestReuseRefusesAnOlderInstance — a Context for one service account is refused on an instance whose installed
// version keeps no such binding, on the live instance and on its file, and changes neither; a shared Context is
// taken by every version.
func TestReuseRefusesAnOlderInstance(t *testing.T) {
	db := func(version string) *unstructured.Unstructured {
		return &unstructured.Unstructured{Object: map[string]interface{}{"metadata": map[string]interface{}{"name": "db", "namespace": "acme"},
			"spec": map[string]interface{}{"blueprintRef": map[string]interface{}{"name": "bp-postgres", "version": version},
				"parameters": map[string]interface{}{"replicas": int64(1)}}}}
	}
	entry := func(account string) map[string]interface{} {
		return ContextEntry(&Resolved{Requirement: sqlFor(account)[0]}, "bp-wiki", "wiki", "acme", "PostgresDatabase")
	}
	older := func(what string, r *Refusal, target *unstructured.Unstructured, version string) {
		t.Helper()
		if r == nil || r.Status != 409 || r.Code != "provider-update-required" || !strings.Contains(r.Message, `"db"`) {
			t.Errorf("%s at %q: %+v, want 409 provider-update-required that names db", what, version, r)
		}
		if !reflect.DeepEqual(target.Object, db(version).Object) {
			t.Errorf("%s at %q: a refusal changed %v", what, version, target.Object)
		}
	}
	for _, version := range []string{"0.2.54", "0.1.99", ""} {
		var p Plan
		target := db(version)
		older("instance", p.Reuse(target, "databases", "PostgresDatabase", entry("vault")), target, version)
		if len(p.Writes()) != 0 {
			t.Errorf("a refused Reuse planned %+v", p.Writes())
		}
		if r := p.Reuse(target, "databases", "PostgresDatabase", entry("")); r != nil {
			t.Errorf("a shared Context at %q: %+v", version, r)
		}
	}
	for _, version := range []string{"0.2.55", "0.3.0", "0.10.0-rc.1", "1.0.0"} {
		var p Plan
		if r := p.Reuse(db(version), "databases", "PostgresDatabase", entry("vault")); r != nil {
			t.Fatalf("instance at %q: %+v", version, r)
		}
		file := db("0.2.54")
		older("file", p.Writes()[0].AppendTo(file), file, "0.2.54")
	}
}

func TestPath(t *testing.T) {
	if got := Path("acme", "", "objects", 7); got != "mounted/data/acme/shared/binding-objects/e7" {
		t.Fatalf("Path = %q", got)
	}
	if got := Path("acme", "vault", "sql", 7); got != "mounted/data/acme/sa/vault/binding-sql/e7" {
		t.Fatalf("Path of one service account = %q", got)
	}
	if got := PendingPath("acme", "", "objects", "object-storage"); got != "mounted/data/acme/shared/binding-objects/e{object-storage}" {
		t.Fatalf("PendingPath = %q", got)
	}
	if got := MountPath("objects"); got != "/bindings/objects" {
		t.Fatalf("MountPath = %q", got)
	}
}

// TestEmbeddedIndexLoads — the index this binary embeds is one LoadIndex reads (on main it lists no
// capability: the first contract file arrives with its first provider).
func TestEmbeddedIndexLoads(t *testing.T) {
	if _, err := embeddedIndex(); err != nil {
		t.Fatal(err)
	}
}

func TestWrite(t *testing.T) {
	app := map[string]interface{}{"spec": map[string]interface{}{"parameters": map[string]interface{}{"replicas": int64(2)}}}
	if err := Write(app, nil); err != nil || !reflect.DeepEqual(app["spec"], map[string]interface{}{"parameters": map[string]interface{}{"replicas": int64(2)}}) {
		t.Fatalf("Write with no bindings changed the object: %v %v", app, err)
	}
	bindings := map[string]interface{}{}
	Add(bindings, nil, "acme")
	Add(bindings, &Resolved{Requirement: capability.Requirement{Capability: "object-storage", Contract: "v1", Alias: "objects"}}, "acme")
	if err := Write(app, bindings); err != nil {
		t.Fatal(err)
	}
	want := map[string]interface{}{"replicas": int64(2), "bindings": map[string]interface{}{"objects": map[string]interface{}{
		"capability": "object-storage", "contract": "v1", "path": "mounted/data/acme/shared/binding-objects/e{object-storage}", "mountPath": "/bindings/objects"}}}
	if got := app["spec"].(map[string]interface{})["parameters"]; !reflect.DeepEqual(got, want) {
		t.Fatalf("parameters = %#v\nwant %#v", got, want)
	}
}
