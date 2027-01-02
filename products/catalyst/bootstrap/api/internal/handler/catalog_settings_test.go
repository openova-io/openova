package handler

import (
	"context"
	"encoding/json"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/auth"
	"sigs.k8s.io/yaml"
)

// Each Blueprint of the catalog gets a setting it does not name, from the
// console: the Organization's install route answers with the setting's name when
// the Blueprint is offered there, and the create dialog of the sovereign-admin
// does for every one.
func TestEachBlueprintOfTheCatalogAnswersASettingItDoesNotName(t *testing.T) {
	t.Setenv("SOVEREIGN_FQDN", "t01.omani.works")
	read, listed := 0, 0
	for _, top := range []string{"platform", "products"} {
		err := filepath.WalkDir(filepath.Join("../../../../../..", top), func(path string, e fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if e.Name() == "node_modules" {
				return filepath.SkipDir
			}
			if e.Name() != "blueprint.yaml" {
				return nil
			}
			raw, err := os.ReadFile(path) //nolint:gosec // a Blueprint of this repository
			if err != nil {
				return err
			}
			for _, doc := range strings.Split("\n"+string(raw), "\n---") {
				var bp map[string]interface{}
				if err := yaml.Unmarshal([]byte(doc), &bp); err != nil || bp["kind"] != "Blueprint" {
					continue // a document of another kind
				}
				read++
				name, _, _ := unstructured.NestedString(bp, "metadata", "name")
				visibility, _, _ := unstructured.NestedString(bp, "spec", "visibility")
				entry := &CatalogBlueprint{Name: name, Version: "1.2.3", Visibility: visibility, Raw: bp}

				var seed []runtime.Object
				if name != "bp-postgres" { // the handler's fixture has it
					seed = append(seed, refTestBlueprint(name))
				}
				h, _ := newTestHandlerWithEndpoint(t, seed...)
				h.SetTenantIndex(orgAppTestRegistry(t))
				h.catalogClient = newFakeCatalog(entry)
				body, _ := json.Marshal(map[string]any{"blueprint": name, "version": "1.2.3", "name": "web", "values": map[string]any{"notOffered": "x"}})
				req := httptest.NewRequest(http.MethodPost, "/api/v1/org/applications", strings.NewReader(string(body)))
				req.Header.Set("X-Tenant-Host", "console.demo.omani.homes")
				rec := httptest.NewRecorder()
				h.HandleOrgApplicationInstall(rec, req.WithContext(context.WithValue(req.Context(), auth.ClaimsKey, &auth.Claims{Tier: orgScopedTier, Org: "demo"})))
				if visibility == "listed" {
					listed++
					if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), `\"notOffered\"`) {
						t.Errorf("%s, the install route: %d %s", name, rec.Code, rec.Body)
					}
				} else if rec.Code != http.StatusForbidden && !strings.Contains(rec.Body.String(), "blueprint-deprecated") && !strings.Contains(rec.Body.String(), "blueprint-not-built") {
					t.Errorf("%s, not offered to Organizations: %d %s", name, rec.Code, rec.Body)
				}

				h, _ = newTestHandlerWithEndpoint(t, seed...)
				h.tenants = orgRegistry(t, orgConsoleHost4937, "acme")
				h.SetCatalogClient(newFakeCatalog(entry))
				req = httptest.NewRequest(http.MethodPost, "/catalyst/v1/apps/instances",
					strings.NewReader(`{"blueprint":"`+name+`","org":"acme","name":"web","topology":"singleton","values":{"notOffered":"x"}}`))
				req.Header.Set("Content-Type", "application/json")
				req.Header.Set("X-Forwarded-Host", "console.t01.omani.works")
				rec = httptest.NewRecorder()
				newTestRouter(h).ServeHTTP(rec, withTestClaims(req, &testClaimsSpec{Email: "admin@example.com", Tier: "admin", Org: "acme"}))
				if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), `\"notOffered\"`) {
					t.Errorf("%s, the create dialog: %d %s", name, rec.Code, rec.Body)
				}
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	if read < 100 || listed < 10 {
		t.Errorf("only %d Blueprints were read, %d of them listed", read, listed)
	}
}
