package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/auth"
)

const testCatalogSession = "test-session"

// sessionCatalog is the chained catalog client over an HTTP catalog that, like
// catalyst-catalog, answers 401 to a request without the caller's session. With
// it, a known card is answered 200 and any other one with `unknown`. The cluster
// holds no Blueprint, so nothing answers in the catalog's place.
func sessionCatalog(t *testing.T, unknown int, known ...*CatalogBlueprint) CatalogClient {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		c, err := r.Cookie("catalyst_session")
		if err != nil || c.Value != testCatalogSession {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":"unauthorized","message":"no session token"}`))
			return
		}
		for _, bp := range known {
			if r.URL.Path == "/api/v1/catalog/"+bp.Name {
				_ = json.NewEncoder(w).Encode(bp)
				return
			}
		}
		w.WriteHeader(unknown)
	}))
	t.Cleanup(srv.Close)
	t.Setenv("CATALYST_CATALOG_URL", srv.URL)
	return NewChainedCatalogClient(NewCatalogClientFromEnv(), emptyBlueprintDynClient())
}

// alloyCard is a card that only the catalog holds: nothing is committed for it.
func alloyCard() *CatalogBlueprint {
	return &CatalogBlueprint{Name: "bp-alloy", Version: "1.0.0", Raw: map[string]interface{}{
		"apiVersion": "catalyst.openova.io/v1", "kind": "Blueprint",
		"metadata": map[string]interface{}{"name": "bp-alloy"},
		"spec": map[string]interface{}{
			"version": "1.0.0", "class": "application", "lifecycle": "supported", "visibility": "listed",
			"card": map[string]interface{}{"title": "Alloy"},
		},
	}}
}

func serveWithSession(register func(chi.Router), session, method, path, body string) *httptest.ResponseRecorder {
	return serveAs(&auth.Claims{Sub: "op-sub", Email: "admin@example.test", Tier: "owner",
		RealmAccess: auth.RealmAccess{Roles: []string{"sovereign-admin"}}}, register, session, method, path, body)
}

func serveAs(claims *auth.Claims, register func(chi.Router), session, method, path, body string) *httptest.ResponseRecorder {
	r := chi.NewRouter()
	register(r)
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if session != "" {
		req.AddCookie(&http.Cookie{Name: "catalyst_session", Value: session})
	}
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req.WithContext(context.WithValue(req.Context(), auth.ClaimsKey, claims)))
	return rec
}

// TestCurate_ANewCardIsReadWithTheCallersSession: curate looks the card up in
// the catalog as the caller. "Not found" is the answer that makes the card new
// and it is committed; any other failure stays a refusal that commits nothing.
func TestCurate_ANewCardIsReadWithTheCallersSession(t *testing.T) {
	for _, c := range []struct {
		name, session string
		catalog, want int
		wantBody      string
	}{
		{"the catalog does not know the card", testCatalogSession, http.StatusNotFound, http.StatusOK, ""},
		{"the catalog fails", testCatalogSession, http.StatusServiceUnavailable, http.StatusBadGateway, "upstream 503"},
		{"the caller has no session", "", http.StatusNotFound, http.StatusBadGateway, "upstream 401"},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := NewWithPDM(silentLogger(), &fakePDM{})
			gc := newFakeGitea()
			h.SetGiteaClient(gc)
			h.SetCatalogClient(sessionCatalog(t, c.catalog))
			dep := installUserAccessDeployment(t, h, "dep-curate-new-card")
			gc.files[giteaKey("acme", sharedBlueprintsRepo, blueprintBranch, "bp-new/blueprint.yaml")] = []byte(validBlueprintYAML("bp-new", "0.1.0"))

			rec := serveWithSession(func(r chi.Router) { registerBlueprintRoutes(r, h) }, c.session, http.MethodPost,
				"/api/v1/sovereigns/"+dep.ID+"/blueprints/curate", `{"sourceOrg":"acme","blueprintName":"bp-new"}`)
			if rec.Code != c.want || !strings.Contains(rec.Body.String(), c.wantBody) {
				t.Fatalf("got %d %s; want %d with %q", rec.Code, rec.Body.String(), c.want, c.wantBody)
			}
			_, committed := gc.files[giteaKey(catalogSovereignOrg, "bp-new", blueprintBranch, "blueprint.yaml")]
			if committed != (c.want == http.StatusOK) {
				t.Fatalf("committed=%v after a %d", committed, rec.Code)
			}
		})
	}
}

// TestCatalogEdits_ReadTheCardWithTheCallersSession: the other routes that read
// the live card, for a card that only the catalog holds.
func TestCatalogEdits_ReadTheCardWithTheCallersSession(t *testing.T) {
	store := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"slug":"alloy"}`))
	}))
	defer store.Close()
	defer overrideOrgCatalog(store.URL)()

	edited, err := json.Marshal(map[string]string{"blueprintYaml": strings.Replace(validBlueprintYAML("bp-new", "0.1.0"), "Test Blueprint", "New card", 1)})
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ name, method, path, body, want, committed string }{
		{"card edit", http.MethodPut, "/api/v1/org/commerce/apps/alloy", `{"slug":"alloy","name":"Alloy (edited)"}`, `"committed":true`, "bp-alloy"},
		{"IaC editor opens", http.MethodGet, "/api/v1/catalog/bp-alloy/iac", "", `"source":"live-cr"`, ""},
		{"IaC edit of a new card", http.MethodPut, "/api/v1/catalog/bp-new/iac", string(edited), "", "bp-new"},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := NewWithPDM(silentLogger(), &fakePDM{})
			h.SetOrgJWTSecret(orgBillingTestSecret)
			gc := newFakeGitea()
			h.SetGiteaClient(gc)
			h.SetCatalogClient(sessionCatalog(t, http.StatusNotFound, alloyCard()))

			rec := serveWithSession(func(r chi.Router) {
				r.Put("/api/v1/org/commerce/{kind}/{id}", h.HandleOrgCommerceUpdate)
				r.Get("/api/v1/catalog/{name}/iac", h.HandleGetCatalogBlueprintIaC)
				r.Put("/api/v1/catalog/{name}/iac", h.HandleCatalogBlueprintIaCEdit)
			}, testCatalogSession, c.method, c.path, c.body)
			if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), c.want) {
				t.Fatalf("got %d %s; want 200 with %s", rec.Code, rec.Body.String(), c.want)
			}
			if c.committed == "" {
				return
			}
			if _, ok := gc.files[giteaKey(catalogSovereignOrg, c.committed, catalogEditGitBranch, catalogEditBlueprintPath)]; !ok {
				t.Fatalf("nothing committed for %s: %s", c.committed, rec.Body.String())
			}
		})
	}
}
