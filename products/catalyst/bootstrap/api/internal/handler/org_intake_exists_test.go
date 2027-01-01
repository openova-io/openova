// org_intake_exists_test.go — ACC-650: the provisioning service asks whether an
// Organization holds a name through GET /api/v1/internal/organizations/{id}.

package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-chi/chi/v5"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/intent"
)

func (f *intakeFixture) nameHeld(t *testing.T, slug, auth string) (int, any) {
	t.Helper()
	r := chi.NewRouter()
	r.Get("/api/v1/internal/organizations/{id}", f.rt.HandleExists)
	req := httptest.NewRequest(http.MethodGet, "/api/v1/internal/organizations/"+slug, nil)
	if auth != "" {
		req.Header.Set("Authorization", auth)
	}
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	out := map[string]any{}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("the answer is not JSON: %q", rec.Body.String())
	}
	return rec.Code, out["exists"]
}

// TestInternalOrgExists — an Organization known by its file alone or by its
// object alone holds its name, and so does what still stands of a removed one,
// for which a start would be refused; a free name does not; without the provisioning
// service's token 401; what is no name 422; a file that cannot be read is
// refused, never "free". Nothing is committed.
func TestInternalOrgExists(t *testing.T) {
	f := newIntakeFixture(t)
	if code, held := f.nameHeld(t, "zeta", provisioningBearer); code != http.StatusOK || held != false {
		t.Fatalf("a free name: %d exists=%v; want 200 false", code, held)
	}

	live := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": organizationGVR().GroupVersion().String(), "kind": "Organization",
		"metadata": map[string]any{"name": "live-only"},
	}}
	if _, err := f.dyn.Resource(organizationGVR()).Create(context.Background(), live, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	content, err := intent.Serialize(live)
	if err != nil {
		t.Fatal(err)
	}
	f.org.Put(intent.OfferRepo, intent.OrganizationPath(orgSimFQDN, "file-only"), content)
	f.org.Put(intent.OfferRepo, intent.OrganizationPath(orgSimFQDN, "unreadable"), []byte("- no object"))

	f.app.Put(intent.TenantRepo("removed"), intent.ApplicationPath("site"), []byte("kind: Application\nmetadata:\n  name: site\n"))

	for _, slug := range []string{"live-only", "file-only", "removed"} {
		if code, held := f.nameHeld(t, slug, provisioningBearer); code != http.StatusOK || held != true {
			t.Errorf("%s: %d exists=%v; want 200 true", slug, code, held)
		}
	}
	for _, c := range []struct {
		what, slug, auth string
		wrong            func(code int) bool
	}{
		{"no token", "live-only", "", func(code int) bool { return code != http.StatusUnauthorized }},
		{"no name", "Not_A_Name", provisioningBearer, func(code int) bool { return code != http.StatusUnprocessableEntity }},
		{"unreadable file", "unreadable", provisioningBearer, func(code int) bool { return code < 500 }},
	} {
		if code, held := f.nameHeld(t, c.slug, c.auth); c.wrong(code) || held != nil {
			t.Errorf("%s: %d exists=%v; want a refusal without an answer", c.what, code, held)
		}
	}
	if n := f.orgCommits(); n != 0 {
		t.Errorf("%d commits; want none", n)
	}
}
