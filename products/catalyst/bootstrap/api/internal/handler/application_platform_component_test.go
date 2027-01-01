// A platform component belongs to the sovereign-admin (contract C1, spec.class):
// a session of an Organization neither installs one nor changes its values, by
// any route. The hub of Agenity is the case that needs it, because its values
// decide on a public address and on the annotations of a load balancer.
package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/yaml"

	"github.com/openova-io/openova/core/controllers/pkg/validate"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/auth"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/store"
)

var sovereignAdminClaims = &auth.Claims{Tier: "admin", RealmAccess: auth.RealmAccess{Roles: []string{"catalyst-admin"}}}

// wordpressOf is the sample Blueprint with a class and a lifecycle.
func wordpressOf(class, lifecycle string) *CatalogBlueprint {
	bp := sampleWordpressBlueprint()
	spec := bp.Raw["spec"].(map[string]interface{})
	spec["class"], spec["lifecycle"] = class, lifecycle
	return bp
}

// hubCard is spec of products/agenity-hub/blueprint.yaml.
func hubCard(t *testing.T) (class string, form map[string]interface{}) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(repoRootFor5389Tokens(t), "products", "agenity-hub", "blueprint.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var card map[string]interface{}
	if err := yaml.Unmarshal(raw, &card); err != nil {
		t.Fatal(err)
	}
	class, _, _ = unstructured.NestedString(card, "spec", "class")
	form, _, err = unstructured.NestedMap(card, "spec", "configSchema")
	if err != nil || len(form) == 0 {
		t.Fatalf("the card has no spec.configSchema (%v): every value would pass", err)
	}
	return class, form
}

// installOnCore posts one install to the shared core by the Organization's
// route or by the Sovereign's, and counts what it committed.
func installOnCore(t *testing.T, bp *CatalogBlueprint, orgRoute bool, claims *auth.Claims) (*httptest.ResponseRecorder, int) {
	t.Helper()
	h, _, sim, base := intentFixture(t, false)
	h.SetCatalogClient(newFakeCatalog(bp))
	t.Setenv("CATALYST_SELF_DEPLOYMENT_ID", "dep-intent")
	reg, err := newTestTenantIndex(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := seedIndex(reg, store.TenantRegistration{Host: "console.acme.omani.homes", TenantID: "acme-uuid", TenantKind: store.TenantKindOrg, OrganizationNamespace: "acme"}); err != nil {
		t.Fatal(err)
	}
	h.SetTenantIndex(reg)

	raw, _ := json.Marshal(installWP)
	path := base
	if orgRoute {
		path = "/api/v1/org/applications"
	}
	req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(raw))
	req.Header.Set("X-Tenant-Host", "console.acme.omani.homes")
	req = req.WithContext(context.WithValue(req.Context(), auth.ClaimsKey, claims))
	rec := httptest.NewRecorder()
	if orgRoute {
		h.HandleOrgApplicationInstall(rec, req)
	} else {
		r := chi.NewRouter()
		registerApplicationRoutes(r, h)
		r.ServeHTTP(rec, req)
	}
	return rec, len(sim.Commits())
}

func TestInstallCore_ClassAndLifecycle(t *testing.T) {
	hubClass, _ := hubCard(t)
	orgSession := &auth.Claims{Tier: orgScopedTier, Org: "acme"}
	agent := &auth.Claims{Tier: orgScopedTier, Org: "acme", Typ: "agent"}
	for _, c := range []struct {
		name             string
		class, lifecycle string
		orgRoute         bool
		claims           *auth.Claims
		code             int
		refusal          string
	}{
		{"hub, Organization session", hubClass, "experimental", true, orgSession, http.StatusForbidden, "class-not-installable"},
		{"hub, agent of the Organization", hubClass, "experimental", true, agent, http.StatusForbidden, "class-not-installable"},
		{"hub, sovereign-admin", hubClass, "experimental", false, sovereignAdminClaims, http.StatusCreated, ""},
		{"application, Organization session", "application", "supported", true, orgSession, http.StatusCreated, ""},
		{"no class, Organization session", "", "", true, orgSession, http.StatusCreated, ""},
		{"deprecated, Organization session", "application", "deprecated", true, orgSession, http.StatusConflict, "blueprint-deprecated"},
		{"deprecated, sovereign-admin", "application", "deprecated", false, sovereignAdminClaims, http.StatusConflict, "blueprint-deprecated"},
	} {
		t.Run(c.name, func(t *testing.T) {
			rec, commits := installOnCore(t, wordpressOf(c.class, c.lifecycle), c.orgRoute, c.claims)
			if rec.Code != c.code || !strings.Contains(rec.Body.String(), c.refusal) {
				t.Fatalf("got %d, want %d %s; body=%s", rec.Code, c.code, c.refusal, rec.Body.String())
			}
			if want := map[bool]int{true: 1, false: 0}[c.refusal == ""]; commits != want {
				t.Fatalf("%d commits, want %d", commits, want)
			}
		})
	}
}

// The instance route refuses the hub's own class too.
func TestInstanceRoute_RefusesTheHubsClass(t *testing.T) {
	hubClass, _ := hubCard(t)
	rec, created := createWordpress(t, hubClass, "experimental", nil)
	if rec.Code != http.StatusForbidden || errorCode(t, rec) != "class-not-installable" || created {
		t.Fatalf("got %d created=%v, want 403 class-not-installable; body=%s", rec.Code, created, rec.Body.String())
	}
}

// What a sovereign-admin installed in an Organization's namespace, the
// Organization's session must not turn into something else.
func TestOrgApplicationUpdate_PlatformComponentIsTheSovereignAdmins(t *testing.T) {
	hubClass, _ := hubCard(t)
	params := map[string]any{"parameters": map[string]any{"domain": "changed.example"}}
	version := map[string]any{"blueprintRef": map[string]any{"name": "bp-wordpress", "version": "1.2.3"}}
	catalog := func(class string) *fakeCatalogClient { return newFakeCatalog(wordpressOf(class, "experimental")) }
	// The installed version has left the catalog, the Blueprint has not.
	newer := wordpressOf(hubClass, "experimental")
	newer.Version = "2.0.0"
	down := catalog(hubClass)
	down.getErr = errors.New("connection refused")

	for _, c := range []struct {
		name    string
		catalog *fakeCatalogClient
		claims  *auth.Claims
		body    map[string]any
		code    int
		refusal string
	}{
		{"hub, values, Organization session", catalog(hubClass), demoClaims, params, http.StatusForbidden, "class-not-installable"},
		{"hub, version, Organization session", catalog(hubClass), demoClaims, version, http.StatusForbidden, "class-not-installable"},
		{"hub, values, its version left the catalog", newFakeCatalog(newer), demoClaims, params, http.StatusForbidden, "class-not-installable"},
		{"values while the catalog does not answer", down, demoClaims, params, http.StatusBadGateway, "catalog-upstream"},
		{"hub, values, sovereign-admin", catalog(hubClass), sovereignAdminClaims, params, http.StatusOK, ""},
		{"application, values, Organization session", catalog("application"), demoClaims, params, http.StatusOK, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newOrgManageFixture(t, makeAppCR(demoOrgNS, "shop", "1.2.3", "single-region", []string{"fsn1"}))
			f.h.SetCatalogClient(c.catalog)
			before, _ := f.get(t, demoOrgNS, "shop")
			rec := f.call(t, http.MethodPut, "/api/v1/org/applications/shop", "console.demo.omani.homes", c.claims, c.body)
			if rec.Code != c.code || !strings.Contains(rec.Body.String(), c.refusal) {
				t.Fatalf("got %d, want %d %s; body=%s", rec.Code, c.code, c.refusal, rec.Body.String())
			}
			after, _ := f.get(t, demoOrgNS, "shop")
			if same := reflect.DeepEqual(before.Object["spec"], after.Object["spec"]); same != (c.refusal != "") {
				t.Fatalf("spec unchanged = %v after a %d", same, rec.Code)
			}
		})
	}
}

// The order form takes every value that the README names, and nothing else.
func TestAgenityHubOrderForm(t *testing.T) {
	class, form := hubCard(t)
	if class != "platform-component" {
		t.Errorf("spec.class = %q: only a platform-component is kept to the sovereign-admin", class)
	}
	type m = map[string]interface{}
	epoch := func(v m) m { return m{"generatedSecrets": m{"turn-secret": v}} }
	for _, c := range []struct {
		name  string
		extra m
		valid bool
	}{
		{"the two required answers", nil, true},
		{"the Sovereign's own registry", m{"global": m{"imageRegistry": "registry.example.com"}}, true},
		{"a new secret of the relay", epoch(m{"epoch": 2}), true},
		{"the caller's address", m{"forwardedAddress": m{"enabled": true}}, true},
		{"epoch 0", epoch(m{"epoch": 0}), false},
		{"another delivery of the secret", epoch(m{"epoch": 2, "delivery": "secret"}), false},
		{"another secret", m{"generatedSecrets": m{"other": m{"epoch": 1}}}, false},
		{"another global value", m{"global": m{"other": "x"}}, false},
		{"an unknown value", m{"image": m{"tag": "x"}}, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			params := m{
				"httpRoute": m{"hostnames": []interface{}{"hub.example.com"}},
				"relay":     m{"publicAddress": "203.0.113.10"},
			}
			for k, v := range c.extra {
				params[k] = v
			}
			rep, err := validate.Parameters(form, params)
			if err != nil {
				t.Fatal(err)
			}
			if rep.Valid != c.valid {
				t.Fatalf("valid = %v, want %v: %v", rep.Valid, c.valid, rep.Errors)
			}
		})
	}
}
