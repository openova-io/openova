// org_intake_delete_test.go — CTL-207: the provisioning service removes what
// a deleted tenant owns through DELETE /api/v1/internal/organizations/{id}.

package handler

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/go-chi/chi/v5"
)

// deleteOrg asks for the deletion of Organization slug with the id order gives it.
func (f *intakeFixture) deleteOrg(t *testing.T, slug, auth string) (int, map[string]any) {
	t.Helper()
	return f.deleteOrgAs(t, slug, "tenant-"+slug, auth)
}

// deleteOrgAs is deleteOrg with the given id; an empty id is not sent.
func (f *intakeFixture) deleteOrgAs(t *testing.T, slug, id, auth string) (int, map[string]any) {
	t.Helper()
	r := chi.NewRouter()
	r.Delete("/api/v1/internal/organizations/{id}", f.rt.HandleDelete)
	req := httptest.NewRequest(http.MethodDelete, "/api/v1/internal/organizations/"+slug+idQuery(id), nil)
	if auth != "" {
		req.Header.Set("Authorization", auth)
	}
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	out := map[string]any{}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("the answer is not JSON: %q", rec.Body.String())
	}
	return rec.Code, out
}

// idQuery is the query that names the Organization's id; empty for no id.
func idQuery(id string) string {
	if id == "" {
		return ""
	}
	return "?organization=" + url.QueryEscape(id)
}

// TestInternalOrgDelete — without the provisioning service's token 401 and
// nothing committed; an Organization that does not exist 200 "absent" and
// nothing committed; an ordered Organization 202 with one commit deleting its
// file.
func TestInternalOrgDelete(t *testing.T) {
	f := newIntakeFixture(t)
	f.controllerRan(t, "zeta")
	if code, ans := f.call(t, provisioningBearer, intakeJSON(t, order("zeta", "order-1", "m")), false); code != http.StatusCreated {
		t.Fatalf("the order: %d %v", code, ans)
	}
	n := f.orgCommits()
	if code, ans := f.deleteOrg(t, "zeta", ""); code != http.StatusUnauthorized || f.orgCommits() != n {
		t.Fatalf("no token: %d %v, %d commits; want 401 and none", code, ans, f.orgCommits()-n)
	}
	if code, ans := f.deleteOrg(t, "nobody", provisioningBearer); code != http.StatusOK || ans["status"] != "absent" || f.orgCommits() != n {
		t.Fatalf("an Organization that does not exist: %d %v, %d commits; want 200 absent and none", code, ans, f.orgCommits()-n)
	}
	if code, ans := f.deleteOrg(t, "zeta", provisioningBearer); code != http.StatusAccepted || f.orgCommits() != n+1 {
		t.Fatalf("an ordered Organization: %d %v, %d commits; want 202 and one", code, ans, f.orgCommits()-n)
	}
}
