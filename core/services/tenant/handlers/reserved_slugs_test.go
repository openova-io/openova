package handlers

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/openova-io/openova/core/services/shared/middleware"
	"github.com/openova-io/openova/core/services/tenant/store"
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
	if got["error"] != slugTakenMessage {
		t.Fatalf("slug %q: error %q, want %q", slug, got["error"], slugTakenMessage)
	}
}

// TestCreateOrg_SlugMgmtIsRefused: the slug mgmt is answered with HTTP 422
// and the sentence that says the name is taken.
func TestCreateOrg_SlugMgmtIsRefused(t *testing.T) {
	assertReserved(t, "mgmt", createOrgAs(t, `{"slug":"mgmt","name":"Mgmt"}`))
}

// TestCreateOrg_RefusesEveryReservedSlug: every word of reservedSlugs is
// answered with HTTP 422, before the store is asked.
func TestCreateOrg_RefusesEveryReservedSlug(t *testing.T) {
	if len(reservedSlugs) < 60 {
		t.Fatalf("reservedSlugs holds %d words, want at least 60", len(reservedSlugs))
	}
	for slug := range reservedSlugs {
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
	for slug := range reservedSlugs {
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

// signInRealms are the names of the sign-in realms the platform owns: the realm
// of the Sovereign, Keycloak's own, the one of the private-network product, and
// the platform's own, which catalyst-api takes when no other is configured.
var signInRealms = []string{"sovereign", "master", "catalyst", "openova"}

// TestCreateOrg_RefusesASignInRealmOfThePlatform: no Organization is made with
// the name of a realm the platform owns, in any letter case, nor with the name
// this Sovereign gave its own realm.
func TestCreateOrg_RefusesASignInRealmOfThePlatform(t *testing.T) {
	for _, slug := range append([]string{"Sovereign", " master "}, signInRealms...) {
		t.Run(slug, func(t *testing.T) {
			assertReserved(t, slug, createOrgAs(t, `{"slug":"`+slug+`","name":"X"}`))
		})
	}
	t.Run("the realm of this Sovereign", func(t *testing.T) {
		rec := httptest.NewRecorder()
		if !(&Handler{SignInRealm: "north"}).refuseSlug(rec, "north") {
			t.Fatal("the name of the Sovereign's own realm was accepted")
		}
		assertReserved(t, "north", rec)
		if (&Handler{}).refuseSlug(httptest.NewRecorder(), "north") {
			t.Fatal("an ordinary name was refused")
		}
	})
}

// TestUpdateOrganization_NeverTakesAReservedName: an update does not move an
// Organization to a name the platform keeps for itself, one case per name; the
// record is left as stored.
func TestUpdateOrganization_NeverTakesAReservedName(t *testing.T) {
	names := append([]string{"Sovereign", " master ", "north"}, signInRealms...)
	for slug := range reservedSlugs {
		names = append(names, slug)
	}
	for _, slug := range names {
		t.Run(slug, func(t *testing.T) {
			s := &oneTenantStore{t: store.Tenant{ID: "t-1", Name: "Old", Slug: "acme-co", Subdomain: "acme-co"}}
			before := s.t
			rec := httptest.NewRecorder()
			updateOrganization(rec, httptest.NewRequest(http.MethodPut, "/", nil), s, "t-1", orgUpdate{Name: ptr("New"), Subdomain: ptr(slug)}, nil)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("an update to %q: %d %s, want 400", slug, rec.Code, rec.Body.String())
			}
			if s.t.Name != before.Name || s.t.Slug != before.Slug || s.t.Subdomain != before.Subdomain {
				t.Fatalf("a refused update changed the record: %+v", s.t)
			}
		})
	}
}

// TestCheckSlug_AReservedNameIsNotAvailable: the storefront's question while the
// customer types answers "not available", without asking the store.
func TestCheckSlug_AReservedNameIsNotAvailable(t *testing.T) {
	for _, slug := range append([]string{"mgmt", "north"}, signInRealms...) {
		req := httptest.NewRequest(http.MethodGet, "/tenant/check-slug/"+slug, nil)
		req.SetPathValue("slug", slug)
		rec := httptest.NewRecorder()
		(&Handler{SignInRealm: "north"}).CheckSlug(rec, req)
		if got := strings.TrimSpace(rec.Body.String()); rec.Code != http.StatusOK || got != `{"available":false}` {
			t.Errorf("%q: %d %s, want 200 and available false", slug, rec.Code, got)
		}
	}
}
