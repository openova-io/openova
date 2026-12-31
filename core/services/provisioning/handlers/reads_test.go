package handlers

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/golang-jwt/jwt/v5"

	"github.com/openova-io/openova/core/services/provisioning/store"
	"github.com/openova-io/openova/core/services/shared/middleware"
)

// An Organization's day-2 Jobs are read by its members, of any role, and by
// nobody else: through the handler main.go mounts (Serve).
func TestListJobs_OnlyForAMember(t *testing.T) {
	tenant := tenantFake(t)
	jobs := newMemJobs()
	jobs.byKey["a"] = &store.Job{ID: "a", TenantID: "org-a", AppSlug: "job-of-org-a"}
	jobs.byKey["b"] = &store.Job{ID: "b", TenantID: "org-b", AppSlug: "job-of-org-b"}
	h := &Handler{Jobs: jobs, TenantURL: tenant.URL}
	for _, c := range []struct {
		name, user, query string
		status            int
	}{
		{"no identity", "", "?tenant_id=org-a", http.StatusUnauthorized},
		{"another customer's Organization", "u-owner", "?tenant_id=org-b", http.StatusForbidden},
		{"a signed-in stranger", "u-stranger", "?tenant_id=org-a", http.StatusForbidden},
		{"no Organization", "u-owner", "", http.StatusBadRequest},
		{"the owner", "u-owner", "?tenant_id=org-a", http.StatusOK},
		{"a viewer", "u-viewer", "?tenant_id=org-a&limit=5", http.StatusOK},
	} {
		req := httptest.NewRequest(http.MethodGet, "/provisioning/jobs"+c.query, nil)
		if c.user != "" {
			req.Header.Set("Authorization", bearerOf(t, c.user))
		}
		rec := httptest.NewRecorder()
		Serve(h.Routes(), []byte(callerTestSecret), nil).ServeHTTP(rec, req)
		body := rec.Body.String()
		if rec.Code != c.status {
			t.Errorf("%s: answered %d %s, want %d", c.name, rec.Code, body, c.status)
		}
		if got, want := strings.Contains(body, "job-of-org-a"), c.status == http.StatusOK; got != want || strings.Contains(body, "job-of-org-b") {
			t.Errorf("%s: answered %s, want org-a's Job only for a member", c.name, body)
		}
	}
}

// The list over every Organization is refused to a caller without the
// superadmin role before the store is read (there is none here: a read would
// panic), and passes the check with it.
func TestList_OnlyTheSuperadminRole(t *testing.T) {
	h := &Handler{}
	for _, role := range []string{"", "owner", "sovereign-admin"} {
		rec := listAs(t, h, role)
		if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "superadmin role required") {
			t.Errorf("role %q: answered %d %s, want 403", role, rec.Code, rec.Body.String())
		}
	}
	defer func() {
		if recover() == nil {
			t.Error("the superadmin role did not pass to the store")
		}
	}()
	listAs(t, h, "superadmin")
}

func listAs(t *testing.T, h *Handler, role string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/provisioning/admin/list", nil)
	claims := jwt.MapClaims{"sub": "u-1"}
	if role != "" {
		claims["role"] = role
	}
	req = req.WithContext(middleware.WithClaims(req.Context(), claims))
	rec := httptest.NewRecorder()
	h.List(rec, req)
	return rec
}
