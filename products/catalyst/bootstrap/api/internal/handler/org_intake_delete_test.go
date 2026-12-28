// org_intake_delete_test.go — CTL-207: the provisioning service removes what
// a deleted tenant owns through DELETE /api/v1/internal/organizations/{id}.

package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-chi/chi/v5"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func (f *intakeFixture) deleteOrg(t *testing.T, slug, auth string) (int, map[string]any) {
	t.Helper()
	r := chi.NewRouter()
	r.Delete("/api/v1/internal/organizations/{id}", f.rt.HandleDelete)
	req := httptest.NewRequest(http.MethodDelete, "/api/v1/internal/organizations/"+slug, nil)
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

// TestInternalOrgDelete_NamesTheTenant — the name alone never decides: the
// Organization of another tenant that holds the name stays (200 "absent",
// nothing committed), the one of the named tenant is deleted.
func TestInternalOrgDelete_NamesTheTenant(t *testing.T) {
	f := newIntakeFixture(t)
	f.controllerRan(t, "zeta")
	if code, ans := f.call(t, provisioningBearer, intakeJSON(t, order("zeta", "order-1", "m")), false); code != http.StatusCreated {
		t.Fatalf("the order: %d %v", code, ans)
	}
	n := f.orgCommits()
	for _, other := range []string{"tenant-of-before", ""} {
		if code, ans := f.deleteOrg(t, "zeta?tenant="+other, provisioningBearer); code != http.StatusOK || ans["status"] != "absent" || f.orgCommits() != n {
			t.Fatalf("tenant %q: %d %v, %d commits; want 200 absent and none", other, code, ans, f.orgCommits()-n)
		}
	}
	if code, ans := f.deleteOrg(t, "nobody?tenant=tenant-zeta", provisioningBearer); code != http.StatusOK || ans["status"] != "absent" || f.orgCommits() != n {
		t.Fatalf("no Organization of the name: %d %v, %d commits; want 200 absent and none", code, ans, f.orgCommits()-n)
	}
	if code, ans := f.deleteOrg(t, "zeta?tenant=tenant-zeta", provisioningBearer); code != http.StatusAccepted || f.orgCommits() != n+1 {
		t.Fatalf("its own tenant: %d %v, %d commits; want 202 and one", code, ans, f.orgCommits()-n)
	}
}

// TestInternalOrgDelete_WithoutATenantLabel — an Organization without the
// label is deleted when no tenant is named, and is refused with 409, nothing
// committed, when one is: it is not known to be that tenant's.
func TestInternalOrgDelete_WithoutATenantLabel(t *testing.T) {
	f := newIntakeFixture(t)
	old := refTestOrganization("zeta")
	old.SetLabels(nil)
	if _, err := f.dyn.Resource(OrganizationGVR()).Create(context.Background(), old, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	n := f.orgCommits()
	if code, ans := f.deleteOrg(t, "zeta?tenant=tenant-zeta", provisioningBearer); code != http.StatusConflict || ans["error"] != "organization-without-tenant" || f.orgCommits() != n {
		t.Fatalf("a tenant is named: %d %v, %d commits; want 409 organization-without-tenant and none", code, ans, f.orgCommits()-n)
	}
	if code, ans := f.deleteOrg(t, "zeta?tenant=", provisioningBearer); code != http.StatusAccepted || f.orgCommits() == n {
		t.Fatalf("no tenant is named: %d %v, %d commits; want 202 and the deletion", code, ans, f.orgCommits()-n)
	}
}
