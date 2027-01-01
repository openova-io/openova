package handler

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"

	"github.com/openova-io/openova/core/controllers/pkg/validate"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/auth"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/instances"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/store"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/typedparams"
)

func typedTestBlueprint(name, visibility string) *CatalogBlueprint {
	return &CatalogBlueprint{
		Name: name, Version: "1.2.3", Visibility: visibility,
		Raw: map[string]interface{}{"spec": map[string]interface{}{
			"version":    "1.2.3",
			"visibility": visibility,
			"configSchema": map[string]interface{}{
				"type": "object",
				"properties": map[string]interface{}{
					"title": map[string]interface{}{"type": "string"},
					"image": map[string]interface{}{"type": "object", "properties": map[string]interface{}{"tag": map[string]interface{}{"type": "string"}}},
				},
			},
		}},
	}
}

// The Organization's install route: a Blueprint that is not listed for
// Organizations, or that says nothing about it, is refused; a listed one is
// judged by its schema.
func TestOrgAppInstall_ListedBlueprintsAndNamedParametersOnly(t *testing.T) {
	claims := &auth.Claims{Tier: orgScopedTier, Org: "demo"}
	install := func(bp *CatalogBlueprint, values map[string]any) (int, string) {
		t.Helper()
		raw, _ := json.Marshal(map[string]any{"blueprint": bp.Name, "version": "1.2.3", "name": "web", "values": values, "parameters": values})
		req := httptest.NewRequest(http.MethodPost, "/api/v1/org/applications", strings.NewReader(string(raw)))
		req.Header.Set("X-Tenant-Host", "console.demo.omani.homes")
		req = req.WithContext(context.WithValue(req.Context(), auth.ClaimsKey, claims))
		t.Setenv("SOVEREIGN_FQDN", "t01.omani.works")
		h, _ := newTestHandlerWithEndpoint(t)
		h.SetTenantIndex(orgAppTestRegistry(t))
		h.catalogClient = newFakeCatalog(bp)
		rec := httptest.NewRecorder()
		h.HandleOrgApplicationInstall(rec, req)
		return rec.Code, rec.Body.String()
	}
	for _, visibility := range []string{"unlisted", "private", ""} {
		if code, body := install(typedTestBlueprint("bp-web", visibility), nil); code != http.StatusForbidden || !strings.Contains(body, typedparams.CodeNotOffered) {
			t.Errorf("visibility %q: %d %s", visibility, code, body)
		}
	}
	listed := typedTestBlueprint("bp-web", "listed")
	if code, body := install(listed, map[string]any{"hostNetwork": true}); code != http.StatusBadRequest || !strings.Contains(body, `no parameter named \"hostNetwork\"`) {
		t.Errorf("unnamed: %d %s", code, body)
	}
	if _, body := install(listed, map[string]any{"title": "x"}); strings.Contains(body, typedparams.CodeNotOffered) || strings.Contains(body, "invalid-parameters") {
		t.Errorf("a listed Blueprint with a named parameter was refused: %s", body)
	}
}

// The console's create dialog judges the same, for an Organization's session
// and for the sovereign-admin's; a catalog that does not answer refuses.
func TestCreateInstance_ListedBlueprintsAndNamedParametersOnly(t *testing.T) {
	admin := &testClaimsSpec{Email: "admin@example.com", Tier: "admin", Org: "acme"}
	create := func(catalog *fakeCatalogClient, claims *testClaimsSpec, values string) (int, string) {
		t.Helper()
		h, _ := newTestHandlerWithEndpoint(t, refTestBlueprint("bp-web"))
		h.tenants = orgRegistry(t, orgConsoleHost4937, "acme")
		h.SetCatalogClient(catalog)
		body := `{"blueprint":"bp-web","org":"acme","name":"web","topology":"singleton","values":` + values + `}`
		req := httptest.NewRequest(http.MethodPost, "/catalyst/v1/apps/instances", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		if claims == nil {
			req = withOrgConsole(req, orgConsoleHost4937, "acme")
		} else {
			req.Header.Set("X-Forwarded-Host", "console.t01.omani.works")
			req = withTestClaims(req, claims)
		}
		rec := httptest.NewRecorder()
		newTestRouter(h).ServeHTTP(rec, req)
		return rec.Code, errorCode(t, rec)
	}
	for _, tc := range []struct {
		visibility string
		claims     *testClaimsSpec
		values     string
		status     int
		code       string
	}{
		{"unlisted", nil, `{}`, http.StatusForbidden, typedparams.CodeNotOffered},
		{"unlisted", admin, `{}`, http.StatusCreated, ""},
		{"listed", nil, `{"title":"x"}`, http.StatusCreated, ""},
		{"listed", nil, `{"other":"x"}`, http.StatusBadRequest, typedparams.CodeInvalid},
		{"unlisted", admin, `{"other":"x"}`, http.StatusBadRequest, typedparams.CodeInvalid},
	} {
		if status, code := create(newFakeCatalog(typedTestBlueprint("bp-web", tc.visibility)), tc.claims, tc.values); status != tc.status || code != tc.code {
			t.Errorf("%+v: %d %q", tc, status, code)
		}
	}
	silent := newFakeCatalog()
	silent.getErr = errors.New("no answer")
	if status, code := create(silent, nil, `{}`); status != http.StatusServiceUnavailable || code != "blueprint-unavailable" {
		t.Errorf("a catalog without an answer: %d %q", status, code)
	}
}

// Every value the platform itself writes into an Application is known to the
// application-controller: by the Blueprint's schema or by the list of
// platform parameters. A writer that adds a value without either would leave
// the Application refused.
func TestPlatformWrittenParametersAreKnown(t *testing.T) {
	t.Setenv("SOVEREIGN_PRIMARY_REGION", "hz-fsn-rtz-prod")
	root := os.DirFS("../../../../../..")
	blueprints := map[string]map[string]interface{}{}
	for _, glob := range []string{"platform/*/blueprint.yaml", "products/*/blueprint.yaml"} {
		files, _ := fs.Glob(root, glob)
		for _, f := range files {
			raw, err := fs.ReadFile(root, f)
			if err != nil {
				t.Fatal(err)
			}
			doc := map[string]interface{}{}
			if err := yaml.Unmarshal(raw, &doc); err != nil {
				t.Fatalf("%s: %v", f, err)
			}
			meta, _ := doc["metadata"].(map[string]interface{})
			name, _ := meta["name"].(string)
			spec, _ := doc["spec"].(map[string]interface{})
			blueprints[strings.TrimPrefix(name, "bp-")] = spec
		}
	}
	judge := func(writer, blueprint string, params map[string]interface{}) {
		t.Helper()
		name := strings.TrimPrefix(blueprint, "bp-")
		spec := blueprints[name]
		if spec == nil {
			t.Fatalf("%s: no Blueprint %s", writer, blueprint)
		}
		schema, _ := spec["configSchema"].(map[string]interface{})
		visibility, _ := spec["visibility"].(string)
		if u := validate.Unnamed(schema, visibility, params, validate.PlatformParameters(blueprint, spec)); len(u) > 0 {
			t.Errorf("%s writes parameters of %s that nothing names: %v", writer, blueprint, u)
		}
	}
	for _, blueprint := range []string{"bp-agenity", "bp-openova-mcp", "bp-postgres", "bp-stalwart-tenant", "bp-wordpress-tenant"} {
		for _, mode := range []string{"singleton", "active-hot-standby"} {
			judge("the install route", blueprint, instances.NameServer(blueprint, "db", defaultedParameters(blueprint, mode, "t01.omani.works", "acme", "console.acme.omani.homes", nil)))
		}
	}
	for _, regions := range []string{"", "a", "a,b"} {
		t.Setenv("SOVEREIGN_REGIONS", regions)
		for _, mode := range []store.OrganizationDomainMode{store.OrganizationDomainFreeSubdomain, store.OrganizationDomainBYO} {
			files, err := renderOrganizationOverlay(store.OrganizationProvisionRecord{
				OrganizationID: "t-acme", Subdomain: "acme", ParentDomain: "omani.homes", BYODomain: "acme.omani.rest",
				DomainMode: mode, AdminEmail: "a@acme.omani.homes", OTECHFQDN: "t01.omani.works",
			}, OrganizationChartVersions{})
			if err != nil {
				t.Fatal(err)
			}
			apps, err := funnelApplicationsFromOverlay(files)
			if err != nil || len(apps) == 0 {
				t.Fatalf("%d applications, %v", len(apps), err)
			}
			for _, a := range apps {
				judge("the signup funnel", a.Blueprint, defaultedParameters(a.Blueprint, "singleton", "t01.omani.works", "acme", "console.acme.omani.homes", a.Parameters))
			}
		}
	}
}
