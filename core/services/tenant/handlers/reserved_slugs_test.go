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

// assertReserved: 422 and the sentence for a name the platform keeps for itself.
func assertReserved(t *testing.T, slug string, rec *httptest.ResponseRecorder) {
	t.Helper()
	assertRefused(t, slug, slugTakenMessage, rec)
}

// assertRefused: 422 and a message that begins with want.
func assertRefused(t *testing.T, slug, want string, rec *httptest.ResponseRecorder) {
	t.Helper()
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("slug %q: status %d, want %d; body %s", slug, rec.Code, http.StatusUnprocessableEntity, rec.Body.String())
	}
	var got map[string]string
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("slug %q: body is not JSON: %v: %s", slug, err, rec.Body.String())
	}
	if !strings.HasPrefix(got["error"], want) {
		t.Fatalf("slug %q: error %q, want %q", slug, got["error"], want)
	}
}

// TestCreateOrg_SlugMgmtIsRefused: the slug mgmt is answered with HTTP 422
// and the sentence that says the name is taken.
func TestCreateOrg_SlugMgmtIsRefused(t *testing.T) {
	assertReserved(t, "mgmt", createOrgAs(t, `{"slug":"mgmt","name":"Mgmt"}`))
}

// TestCreateOrg_ThePlatformsOwnRealmsAreRefused: the realm of the Sovereign
// and the administration realm of the sign-in service are no Organization's
// name, nor are the Gitea Orgs that hold the platform's own repositories.
func TestCreateOrg_ThePlatformsOwnRealmsAreRefused(t *testing.T) {
	for _, slug := range []string{"sovereign", "master", "openova", "catalog-sovereign"} {
		assertReserved(t, slug, createOrgAs(t, `{"slug":"`+slug+`","name":"Taken"}`))
	}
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

// TestCreateOrg_RefusesTheGroupsOfARealm: no Organization takes the name of a group that a
// realm of the platform uses for its own people.
func TestCreateOrg_RefusesTheGroupsOfARealm(t *testing.T) {
	for _, slug := range []string{"sovereign-admins", "sovereign-ops", "sovereign-viewers", "org-admins", "org-ops", "org-viewers"} {
		assertReserved(t, slug, createOrgAs(t, `{"slug":"`+slug+`","name":"Group"}`))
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
		if !(&Handler{SignInRealm: "north"}).refuseSlug(rec, "north", "") {
			t.Fatal("the name of the Sovereign's own realm was accepted")
		}
		assertReserved(t, "north", rec)
		if (&Handler{}).refuseSlug(httptest.NewRecorder(), "north", "") {
			t.Fatal("an ordinary name was refused")
		}
	})
}

// TestUpdateOrganization_NeverTakesAReservedName: an update does not move an
// Organization to a name the platform keeps for itself, one case per name; the
// record is left as stored.
func TestUpdateOrganization_NeverTakesAReservedName(t *testing.T) {
	names := append([]string{"Sovereign", " master ", "north"}, signInRealms...)
	names = append(names, orgslug.Words()...)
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
		if got := strings.TrimSpace(rec.Body.String()); rec.Code != http.StatusOK || got != `{"available":false,"reason":"reserved"}` {
			t.Errorf("%q: %d %s, want 200 and available false", slug, rec.Code, got)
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
		assertRefused(t, "north", "slug is reserved: ", rec)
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
	assertRefused(t, "west", "slug is reserved: ", rec)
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
