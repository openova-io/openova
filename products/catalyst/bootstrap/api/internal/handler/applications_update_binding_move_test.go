package handler

import (
	"context"
	"net/http"
	"reflect"
	"sort"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/intent"
)

// TestUpdateMovesABindingToOneServiceAccount — SEC-622: the next update of an installed Application whose Blueprint
// now names a service account for its database moves the binding: one commit writes both files, the login of before
// stands beside the new one, and the bindings of the file stay when the parameters of the request do not repeat them.
// A provider that cannot keep the new binding, by its kind or by its installed version, refuses with no commit.
func TestUpdateMovesABindingToOneServiceAccount(t *testing.T) {
	const old = "mounted/data/acme/shared/binding-sql/e3"
	for _, tc := range []struct {
		name, provider, version string
		status                  int
		says                    string
	}{
		{"moved", "bp-postgres", "1.0.0", http.StatusOK, ""},
		{"a provider without such bindings", "bp-postgres-managed", "1.0.0", http.StatusUnprocessableEntity, "service-account-not-supported"},
		{"a provider that must be updated first", "bp-postgres", "0.2.55", http.StatusConflict, "provider-update-required"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, client, sim, base := intentFixture(t, false)
			bp := sampleWordpressBlueprint()
			bp.Raw["spec"].(map[string]interface{})["requires"] = []interface{}{map[string]interface{}{
				"capability": "postgres", "contract": "v1", "alias": "sql", "serviceAccount": "vault"}}
			h.SetCatalogClient(newFakeCatalog(bp))
			ctx, apps := context.Background(), client.Resource(ApplicationGVR()).Namespace("acme")
			wp, err := apps.Get(ctx, "wp-prod", metav1.GetOptions{})
			if err != nil {
				t.Fatal(err)
			}
			_ = unstructured.SetNestedMap(wp.Object, map[string]interface{}{"sql": map[string]interface{}{
				"capability": "postgres", "contract": "v1", "path": old, "mountPath": "/m"}}, "spec", "parameters", "bindings")
			if _, err := apps.Update(ctx, wp, metav1.UpdateOptions{}); err != nil {
				t.Fatal(err)
			}
			if _, err := client.Resource(blueprintCRGVR()).Create(ctx, refTestBlueprint(tc.provider), metav1.CreateOptions{}); err != nil {
				t.Fatal(err)
			}
			db := makeAppCR("acme", "db", tc.version, "single-region", []string{"hz-fsn-rtz-prod"})
			_ = unstructured.SetNestedField(db.Object, tc.provider, "spec", "blueprintRef", "name")
			_ = unstructured.SetNestedMap(db.Object, map[string]interface{}{"databases": []interface{}{map[string]interface{}{
				"name": "wp-prod", "alias": "sql", "binding": map[string]interface{}{"path": old},
				"consumer": map[string]interface{}{"namespace": "acme", "application": "wp-prod"}}}}, "spec", "parameters")
			if _, err := apps.Create(ctx, db, metav1.CreateOptions{}); err != nil {
				t.Fatal(err)
			}
			_, _ = sim.deps(ctx, "acme") // gives the live Applications their files
			before := len(sim.Commits())

			rec := intentRequest(h, http.MethodPut, base+"/wp-prod?namespace=acme",
				applicationUpdateRequest{Parameters: map[string]interface{}{"domain": "shop.acme.com", "replicas": 3}}, nil)
			if rec.Code != tc.status || !strings.Contains(rec.Body.String(), tc.says) {
				t.Fatalf("%d %s; want %d %s", rec.Code, rec.Body.String(), tc.status, tc.says)
			}
			commits := sim.Commits()[before:]
			if tc.status != http.StatusOK {
				if len(commits) != 0 {
					t.Fatalf("a refused update made %d commits", len(commits))
				}
				return
			}
			if len(commits) != 1 {
				t.Fatalf("%d commits; want one", len(commits))
			}
			paths := append([]string(nil), commits[0].Paths...)
			sort.Strings(paths)
			if want := []string{"intent/applications/db.yaml", "intent/applications/wp-prod.yaml", intent.EpochsPath}; !reflect.DeepEqual(paths, want) {
				t.Fatalf("the commit holds %v; want %v", paths, want)
			}
			at, _, _ := unstructured.NestedString(sim.fileOf(t, "acme", "wp-prod").Object, "spec", "parameters", "bindings", "sql", "path")
			dbs, _, _ := unstructured.NestedSlice(sim.fileOf(t, "acme", "db").Object, "spec", "parameters", "databases")
			held := dbs[0].(map[string]interface{})["binding"].(map[string]interface{})
			account := dbs[0].(map[string]interface{})["consumer"].(map[string]interface{})["serviceAccount"]
			if !strings.HasPrefix(at, "mounted/data/acme/sa/vault/binding-sql/e") || held["path"] != at || held["previous"] != old || account != "vault" {
				t.Fatalf("wp-prod binds %q; db holds %v for %v", at, held, account)
			}
		})
	}
}
