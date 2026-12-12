package capabilityapi

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/yaml"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/capability"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/capability/binding"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/compliance"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/intent"
)

// sharedIndex is testIndex with the placement of bp-object-bucket: one shared Application per region in its
// module object-bucket.
var sharedIndex = strings.Replace(testIndex, `"providers": []},`, `"providers": [], "implementations": [
  {"blueprint": "bp-object-bucket", "namespace": "seaweedfs", "sharedInstance": "bp-object-bucket", "module": "object-bucket"}]},`, 1)

// consumer is the file of an Application of Organization acme that binds alias to bp-object-bucket with a Context
// the chart renders, whose consumer namespace and path are ns's.
func consumer(name, alias, ns string) *unstructured.Unstructured {
	path := "mounted/data/" + ns + "/shared/binding-" + alias + "/e1"
	return &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "apps.openova.io/v1", "kind": "Application",
		"metadata": map[string]interface{}{"name": name, "namespace": "acme"},
		"spec": map[string]interface{}{"parameters": map[string]interface{}{"bindings": map[string]interface{}{
			alias: map[string]interface{}{"capability": "object-storage", "implementation": "bp-object-bucket", "path": path,
				"context": map[string]interface{}{"name": name, "capability": "object-storage", "contract": "v1", "alias": alias,
					"binding": map[string]interface{}{"path": path}, "consumer": map[string]interface{}{"namespace": ns}}},
		}}},
	}}
}

// newBindingsEnv: Organization acme's repository holds wiki and blog, both bound to bp-object-bucket, and shop,
// whose Context names the namespace of another Organization; the fleet repository has two regions, and only
// wiki's Context is in the section of object-bucket.
func newBindingsEnv(t *testing.T) *policyEnv {
	t.Helper()
	e := newPolicyEnv(t)
	idx, err := capability.LoadIndex([]byte(sharedIndex))
	if err != nil {
		t.Fatal(err)
	}
	e.rt.index = func() (capability.Index, error) { return idx, nil }
	for _, r := range []string{"r-a", "r-b"} {
		e.git.Put(compliance.FleetRepo, "clusters/"+testFQDN+"/regions/"+r+"/orgs/acme.yaml", []byte("kind: Organization\n"))
	}
	wiki, blog := consumer("wiki", "objects", "acme"), consumer("blog", "files", "acme")
	for _, app := range []*unstructured.Unstructured{wiki, blog, consumer("shop", "files", "bravo")} {
		raw, err := yaml.Marshal(app.Object)
		if err != nil {
			t.Fatal(err)
		}
		e.git.Put(intent.TenantRepo("acme"), intent.ApplicationPath(app.GetName()), raw)
	}
	p, _ := idx.Placement("object-storage", "bp-object-bucket")
	if _, err := binding.Project(context.Background(), e.git, testFQDN, "acme", []capability.Placement{p}, nil,
		binding.Fixed([]*unstructured.Unstructured{wiki}), gitwrite.Identity{Name: "test", Email: "test@t01.omani.works"}); err != nil {
		t.Fatal(err)
	}
	return e
}

// The catalogue's read route shows, per binding of the Organization, whether its section is in place: a
// binding whose section waits is visible there until the next call of the install route writes it, and one the
// projection refuses is never in place and shows why.
func TestGetShowsWhetherEachBindingsSectionIsInPlace(t *testing.T) {
	e := newBindingsEnv(t)
	rec := do(e.rt, http.MethodGet, "/api/v1/catalog/capabilities/object-storage?organization=acme", "", admin)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d (body=%s)", rec.Code, rec.Body.String())
	}
	var it Item
	if err := json.Unmarshal(rec.Body.Bytes(), &it); err != nil {
		t.Fatal(err)
	}
	want := []BindingState{
		{Application: "blog", Alias: "files", Implementation: "bp-object-bucket", Path: "mounted/data/acme/shared/binding-files/e1"},
		{Application: "shop", Alias: "files", Implementation: "bp-object-bucket", Path: "mounted/data/bravo/shared/binding-files/e1",
			Refused: `consumer.namespace "bravo" is not the namespace of Organization acme`},
		{Application: "wiki", Alias: "objects", Implementation: "bp-object-bucket", Path: "mounted/data/acme/shared/binding-objects/e1", SectionInPlace: true},
	}
	if len(it.Bindings) != len(want) {
		t.Fatalf("bindings = %+v, want %+v", it.Bindings, want)
	}
	for i := range want {
		if it.Bindings[i] != want[i] {
			t.Fatalf("binding %d = %+v, want %+v", i, it.Bindings[i], want[i])
		}
	}
	// Another capability of the same Organization has no binding of these.
	rec = do(e.rt, http.MethodGet, "/api/v1/catalog/capabilities/queue?organization=acme", "", admin)
	if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), `"bindings"`) {
		t.Fatalf("queue answered %d %s; want 200 without bindings", rec.Code, rec.Body.String())
	}
	// Without the parameter the answer is the catalogue's item alone.
	rec = do(e.rt, http.MethodGet, "/api/v1/catalog/capabilities/object-storage", "", admin)
	if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), `"bindings"`) {
		t.Fatalf("object-storage answered %d %s; want 200 without bindings", rec.Code, rec.Body.String())
	}
}

func TestGetBindingsRefusals(t *testing.T) {
	e := newBindingsEnv(t)
	rec := do(e.rt, http.MethodGet, "/api/v1/catalog/capabilities/object-storage?organization=acme", "", viewer)
	if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "sovereign-admin-only") {
		t.Fatalf("a viewer got %d %s; want 403 sovereign-admin-only", rec.Code, rec.Body.String())
	}
	e.rt.deps = nil
	rec = do(e.rt, http.MethodGet, "/api/v1/catalog/capabilities/object-storage?organization=acme", "", admin)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("without the commit library got %d %s; want 503", rec.Code, rec.Body.String())
	}
}
