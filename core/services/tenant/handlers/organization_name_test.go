package handlers

import (
	"context"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/openova-io/openova/core/services/shared/middleware"
	"github.com/openova-io/openova/core/services/shared/orgname"
	"github.com/openova-io/openova/core/services/tenant/store"
)

// POST /organizations answers a name the platform cannot store with 400 and the
// sentence of the shared check, before the store is asked.
func TestCreateOrg_RefusesANameItCannotStore(t *testing.T) {
	for body, want := range map[string]string{
		`{"slug":"acme-co","name":"Acme $(x)"}`: orgname.Refusal("$("),
		`{"slug":"acme-co","name":"Acme ${x}"}`: orgname.Refusal("${"),
		`{"slug":"acme-co","name":"Acme\nBau"}`: orgname.OneLine,
	} {
		rec := createOrgAs(t, body)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("%s: status = %d, want 400", body, rec.Code)
		}
		if got := decode(t, rec); got["error"] != want {
			t.Fatalf("%s: body = %v, want the sentence %q", body, got, want)
		}
	}
}

// The owner's address of the sign-in is checked the same way, before the store.
func TestCreateOrg_RefusesAnOwnerAddressThatIsNone(t *testing.T) {
	for _, email := range []string{"o@@acme.example", "owner", "o@acme.example\nx"} {
		req := httptest.NewRequest(http.MethodPost, "/tenant/orgs", strings.NewReader(`{"slug":"acme-co","name":"Acme"}`))
		req = req.WithContext(middleware.WithClaims(context.Background(), map[string]any{"sub": "u-1", "email": email}))
		rec := httptest.NewRecorder()
		(&Handler{}).CreateOrg(rec, req)
		if rec.Code != http.StatusBadRequest || decode(t, rec)["error"] != orgname.NotAnAddress {
			t.Fatalf("%q: answer = %d %s, want 400 with the sentence", email, rec.Code, rec.Body.String())
		}
	}
}

// PUT /organizations/{id} answers such a new name the same way and applies no
// field of the body.
func TestUpdateOrganization_RefusesANewNameItCannotStore(t *testing.T) {
	s := &oneTenantStore{t: store.Tenant{ID: "t-1", Slug: "acme", Name: "Old", Industry: "retail"}}
	before := s.t
	rec := httptest.NewRecorder()
	updateOrganization(rec, httptest.NewRequest(http.MethodPut, "/", nil), s, "t-1", orgUpdate{Name: ptr("New $(x)"), Industry: ptr("health")}, nil)
	if rec.Code != http.StatusBadRequest || decode(t, rec)["error"] != orgname.Refusal("$(") {
		t.Fatalf("answer = %d %s, want 400 with the sentence", rec.Code, rec.Body.String())
	}
	if !reflect.DeepEqual(s.t, before) {
		t.Fatalf("the record changed on a refusal: %+v", s.t)
	}
}

// An Organization keeps the name it already has: a form that sends it back
// unchanged saves its other fields.
func TestUpdateOrganization_AnUnchangedNameIsNotJudged(t *testing.T) {
	s := &oneTenantStore{t: store.Tenant{ID: "t-1", Slug: "acme", Name: "Old $(x)", Industry: "retail"}}
	rec := httptest.NewRecorder()
	updateOrganization(rec, httptest.NewRequest(http.MethodPut, "/", nil), s, "t-1", orgUpdate{Name: ptr("Old $(x)"), Industry: ptr("health")}, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("refused: %d %s", rec.Code, rec.Body.String())
	}
	if s.t.Name != "Old $(x)" || s.t.Industry != "health" {
		t.Fatalf("record = %+v, want the old name and the new industry", s.t)
	}
}
