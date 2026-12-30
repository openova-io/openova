package handlers

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/openova-io/openova/core/services/shared/middleware"
	"github.com/openova-io/openova/core/services/shared/orgpool"
	"github.com/openova-io/openova/core/services/shared/orgslug"
)

// createOrgAs posts body to CreateOrg as the signed-in user u-1. The Handler
// has no store, so a request that reaches the slug-uniqueness check panics: a
// test that passes proves the refusal comes before the store is asked.
func createOrgAs(t *testing.T, body string) *httptest.ResponseRecorder {
	t.Helper()
	return createOrgWith(t, &Handler{}, body)
}

// createOrgWith does the same on the given Handler.
func createOrgWith(t *testing.T, h *Handler, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/tenant/orgs", strings.NewReader(body))
	req = req.WithContext(middleware.WithClaims(context.Background(), map[string]any{"sub": "u-1"}))
	rec := httptest.NewRecorder()
	h.CreateOrg(rec, req)
	return rec
}

func assertReserved(t *testing.T, slug string, rec *httptest.ResponseRecorder) {
	t.Helper()
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("slug %q: status %d, want %d; body %s", slug, rec.Code, http.StatusUnprocessableEntity, rec.Body.String())
	}
	var got map[string]string
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("slug %q: body is not JSON: %v: %s", slug, err, rec.Body.String())
	}
	if !strings.HasPrefix(got["error"], "slug is reserved: ") {
		t.Fatalf("slug %q: error %q, want %q", slug, got["error"], "slug is reserved: ")
	}
}

// TestCreateOrg_SlugMgmtIsRefused: the slug mgmt is answered with HTTP 422
// and a message that begins "slug is reserved: ".
func TestCreateOrg_SlugMgmtIsRefused(t *testing.T) {
	assertReserved(t, "mgmt", createOrgAs(t, `{"slug":"mgmt","name":"Mgmt"}`))
}

// TestCreateOrg_RefusesEveryReservedSlug: every word of orgslug is
// answered with HTTP 422, before the store is asked.
func TestCreateOrg_RefusesEveryReservedSlug(t *testing.T) {
	if n := len(orgslug.Words()); n < 80 {
		t.Fatalf("orgslug holds %d words, want at least 80", n)
	}
	for _, slug := range orgslug.Words() {
		b, err := json.Marshal(map[string]string{"slug": slug, "name": "Reserved"})
		if err != nil {
			t.Fatal(err)
		}
		assertReserved(t, slug, createOrgAs(t, string(b)))
	}
}

// TestValidTenantSlug_RefusesReserved: validTenantSlug is false for every
// reserved word and stays true for an ordinary slug.
func TestValidTenantSlug_RefusesReserved(t *testing.T) {
	for _, slug := range orgslug.Words() {
		if validTenantSlug(slug) {
			t.Errorf("validTenantSlug(%q) = true for a reserved slug", slug)
		}
	}
	for _, slug := range []string{"acme-co", "bank-engineering", "mgmt-team"} {
		if !validTenantSlug(slug) {
			t.Errorf("validTenantSlug(%q) = false, want true", slug)
		}
	}
}

// TestCreateOrg_RefusesTheNameOfTheSovereign: a slug whose zone is the
// Sovereign's own name is answered with HTTP 422 before the store is asked,
// on the apps pool and on a pool domain the person picked.
func TestCreateOrg_RefusesTheNameOfTheSovereign(t *testing.T) {
	for _, h := range []*Handler{
		{Pool: orgpool.New("orgs.example"), SovereignFQDN: "north.orgs.example"},
		{Pool: orgpool.New("apps.example", "orgs.example"), SovereignFQDN: "north.orgs.example"},
	} {
		req := httptest.NewRequest(http.MethodPost, "/tenant/orgs", strings.NewReader(`{"slug":"north","name":"North","parent_domain":".orgs.example"}`))
		req = req.WithContext(middleware.WithClaims(context.Background(), map[string]any{"sub": "u-1"}))
		rec := httptest.NewRecorder()
		h.CreateOrg(rec, req)
		assertReserved(t, "north", rec)
	}
}

// TestCreateOrg_RefusesTheNameOfAnotherPoolDomain: a slug whose zone is or holds
// another domain the Sovereign serves is refused by both doors, also where the
// service knows no name of the Sovereign.
func TestCreateOrg_RefusesTheNameOfAnotherPoolDomain(t *testing.T) {
	h := &Handler{Pool: orgpool.New("orgs.example", "eu.west.orgs.example")}
	req := httptest.NewRequest(http.MethodPost, "/tenant/orgs", strings.NewReader(`{"slug":"west","name":"West"}`))
	req = req.WithContext(middleware.WithClaims(context.Background(), map[string]any{"sub": "u-1"}))
	rec := httptest.NewRecorder()
	h.CreateOrg(rec, req)
	assertReserved(t, "west", rec)
	check := httptest.NewRequest(http.MethodGet, "/tenant/check-slug/west", nil)
	check.SetPathValue("slug", "west")
	rec = httptest.NewRecorder()
	h.CheckSlug(rec, check)
	if !strings.Contains(rec.Body.String(), `"available":false`) {
		t.Errorf("check-slug: %s; want available false", rec.Body.String())
	}
}

// TestCheckSlug_SaysAReservedSlugIsNotAvailable: the sign-up form learns it
// before it is sent; the store is not asked.
func TestCheckSlug_SaysAReservedSlugIsNotAvailable(t *testing.T) {
	h := &Handler{Pool: orgpool.New("orgs.example"), SovereignFQDN: "north.orgs.example"}
	for _, slug := range []string{"registry", "keycloak", "north"} {
		req := httptest.NewRequest(http.MethodGet, "/tenant/check-slug/"+slug, nil)
		req.SetPathValue("slug", slug)
		rec := httptest.NewRecorder()
		h.CheckSlug(rec, req)
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"available":false`) {
			t.Errorf("slug %q: %d %s; want 200 available false", slug, rec.Code, rec.Body.String())
		}
	}
}
