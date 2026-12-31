package handlers

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"github.com/openova-io/openova/core/services/provisioning/store"
)

// oneProvision is a store that holds the provision p1 of the Organization org-a.
// The two reads are all it answers: the embedded store is nil, so any other
// call fails the test.
type oneProvision struct {
	provisionStore
	p *store.Provision
}

func (s oneProvision) GetProvision(_ context.Context, id string) (*store.Provision, error) {
	if id == s.p.ID {
		return s.p, nil
	}
	return nil, nil
}

func (s oneProvision) GetProvisionByTenant(_ context.Context, tenantID string) (*store.Provision, error) {
	if tenantID == s.p.TenantID {
		return s.p, nil
	}
	return nil, nil
}

func signedAs(t *testing.T, secret string, claims jwt.MapClaims) string {
	t.Helper()
	claims["exp"] = time.Now().Add(time.Hour).Unix()
	s, err := jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString([]byte(secret))
	if err != nil {
		t.Fatal(err)
	}
	return "Bearer " + s
}

// Both reads, through the handler main.go mounts (Serve): the record goes to a
// member and to the superadmin role, and everybody else is refused with nothing
// of it.
func TestProvisionReads_TheRecordOnlyForAMember(t *testing.T) {
	tenant := tenantFake(t)
	down := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "down", http.StatusServiceUnavailable)
	}))
	t.Cleanup(down.Close)
	p := &store.Provision{
		ID: "p1", TenantID: "org-a", OrderID: "order-of-org-a", PlanID: "plan-of-org-a",
		Apps: []string{"app-of-org-a"}, Subdomain: "subdomain-of-org-a", Status: "failed", Progress: 40,
		Steps: []store.ProvisionStep{
			{Name: "Create the Organization", Status: "completed", Message: "note-of-a-good-step"},
			{Name: "Install", Status: "failed", Message: "why it failed"},
		},
	}

	for _, path := range []string{"/provisioning/status/p1", "/provisioning/tenant/org-a"} {
		for _, c := range []struct {
			name, bearer, tenantURL string
			status                  int
		}{
			{"no token", "", tenant.URL, http.StatusUnauthorized},
			{"no bearer form", "Basic x", tenant.URL, http.StatusUnauthorized},
			{"a token of another signer", signedAs(t, "another-secret", jwt.MapClaims{"sub": "u-owner"}), tenant.URL, http.StatusUnauthorized},
			{"a superadmin of another signer", signedAs(t, "another-secret", jwt.MapClaims{"sub": "x", "role": "superadmin"}), tenant.URL, http.StatusUnauthorized},
			{"a signed-in stranger", bearerOf(t, "u-stranger"), tenant.URL, http.StatusForbidden},
			{"the owner", bearerOf(t, "u-owner"), tenant.URL, http.StatusOK},
			{"a viewer", bearerOf(t, "u-viewer"), tenant.URL, http.StatusOK},
			{"the superadmin role", signedAs(t, callerTestSecret, jwt.MapClaims{"sub": "x", "role": "superadmin"}), tenant.URL, http.StatusOK},
			{"the owner, the tenant service is down", bearerOf(t, "u-owner"), down.URL, http.StatusBadGateway},
			{"no token, the tenant service is down", "", down.URL, http.StatusUnauthorized},
		} {
			h := &Handler{Provisions: oneProvision{p: p}, TenantURL: c.tenantURL}
			req := httptest.NewRequest(http.MethodGet, path, nil)
			if c.bearer != "" {
				req.Header.Set("Authorization", c.bearer)
			}
			rec := httptest.NewRecorder()
			Serve(h.Routes(), []byte(callerTestSecret), nil).ServeHTTP(rec, req)
			body := strings.TrimSpace(rec.Body.String())
			if rec.Code != c.status {
				t.Errorf("%s, %s: answered %d %s, want %d", path, c.name, rec.Code, body, c.status)
				continue
			}
			switch {
			case c.status == http.StatusOK:
				var got store.Provision
				if err := json.Unmarshal([]byte(body), &got); err != nil || got.OrderID != p.OrderID || got.Subdomain != p.Subdomain || len(got.Steps) != 2 || got.Steps[1].Message != "why it failed" {
					t.Errorf("%s, %s: answered %s, want the record", path, c.name, body)
				}
			case strings.Contains(body, "org-a"):
				t.Errorf("%s, %s: answered %s, want nothing of the record", path, c.name, body)
			}
		}
	}
}

// The waiting page and the gate test read the steps as a list, also before the
// first one is written; an unknown provision is a 404 to the superadmin role,
// and of an Organization a caller is no member of he does not learn even that.
func TestProvisionReads_NoStepsAndNoProvision(t *testing.T) {
	h := &Handler{Provisions: oneProvision{p: &store.Provision{ID: "p1", TenantID: "org-a", Status: "pending"}}, TenantURL: tenantFake(t).URL}
	admin := signedAs(t, callerTestSecret, jwt.MapClaims{"sub": "x", "role": "superadmin"})
	for _, c := range []struct {
		path, bearer string
		status       int
		holds        string
	}{
		{"/provisioning/tenant/org-a", bearerOf(t, "u-owner"), http.StatusOK, `"steps":[]`},
		{"/provisioning/tenant/org-b", admin, http.StatusNotFound, `{"error":"provision not found for tenant"}`},
		{"/provisioning/status/p2", admin, http.StatusNotFound, `{"error":"provision not found"}`},
		{"/provisioning/tenant/org-b", bearerOf(t, "u-owner"), http.StatusForbidden, `{"error":"not a member of this organization"}`},
	} {
		req := httptest.NewRequest(http.MethodGet, c.path, nil)
		req.Header.Set("Authorization", c.bearer)
		rec := httptest.NewRecorder()
		Serve(h.Routes(), []byte(callerTestSecret), nil).ServeHTTP(rec, req)
		if got := rec.Body.String(); rec.Code != c.status || !strings.Contains(got, c.holds) {
			t.Errorf("%s: answered %d %s, want %d with %s", c.path, rec.Code, got, c.status, c.holds)
		}
	}
}

// A slug that is not an Organization's is refused before it becomes a part of
// a cluster API path; a well-formed one reaches the cluster call (there is no
// cluster here, which this route answers with unknown states).
func TestBackingServices_OnlyAWellFormedSlug(t *testing.T) {
	clearK8sEnv(t)
	h := &Handler{}
	for query, want := range map[string]int{
		"slug=acme&services=postgres":                      http.StatusOK,
		"slug=acme-2&services=postgres":                    http.StatusOK,
		"services=postgres":                                http.StatusBadRequest,
		"slug=..&services=postgres":                        http.StatusBadRequest,
		"slug=acme/pods/x&services=postgres":               http.StatusBadRequest,
		"slug=acme%2Fpods&services=postgres":               http.StatusBadRequest,
		"slug=..%2F..%2Fnodes%3Fx%3D&services=postgres":    http.StatusBadRequest,
		"slug=acme%3FlabelSelector%3Dx&services=postgres":  http.StatusBadRequest,
		"slug=acme%23&services=postgres":                   http.StatusBadRequest,
		"slug=acme%252Fpods&services=postgres":             http.StatusBadRequest,
		"slug=ACME&services=postgres":                      http.StatusBadRequest,
		"slug=a" + strings.Repeat("b", 63) + "&services=x": http.StatusBadRequest,
	} {
		req := httptest.NewRequest(http.MethodGet, "/provisioning/backing-services?"+query, nil)
		req.Header.Set("Authorization", signedAs(t, callerTestSecret, jwt.MapClaims{"sub": "x", "role": "superadmin"}))
		rec := httptest.NewRecorder()
		Serve(h.Routes(), []byte(callerTestSecret), nil).ServeHTTP(rec, req)
		if rec.Code != want {
			t.Errorf("?%s: answered %d %s, want %d", query, rec.Code, strings.TrimSpace(rec.Body.String()), want)
		}
	}
}

// The backing services of an Organization, through the handler main.go mounts:
// a member reads those of his own Organization's slug, everybody else is
// refused before any call to the cluster.
func TestBackingServices_OnlyForAMember(t *testing.T) {
	tenant := tenantFake(t)
	clearK8sEnv(t)
	const own = "tenant_id=org-a&slug=acme"
	owner := bearerOf(t, "u-owner")
	admin := jwt.MapClaims{"sub": "x", "role": "superadmin"}
	for _, c := range []struct {
		name, bearer, query, tenantURL string
		status                         int
	}{
		{"the owner", owner, own, tenant.URL, http.StatusOK},
		{"a viewer", bearerOf(t, "u-viewer"), own, tenant.URL, http.StatusOK},
		{"the superadmin role", signedAs(t, callerTestSecret, admin), "slug=acme", tenant.URL, http.StatusOK},
		{"no token", "", own, tenant.URL, http.StatusUnauthorized},
		{"a superadmin of another signer", signedAs(t, "another-secret", admin), own, tenant.URL, http.StatusUnauthorized},
		{"a signed-in stranger", bearerOf(t, "u-stranger"), own, tenant.URL, http.StatusForbidden},
		{"the owner, another Organization's slug", owner, "tenant_id=org-a&slug=other", tenant.URL, http.StatusForbidden},
		{"the owner, another Organization", owner, "tenant_id=org-b&slug=acme", tenant.URL, http.StatusForbidden},
		{"the owner, no Organization named", owner, "slug=acme", tenant.URL, http.StatusBadRequest},
		{"the owner, the tenant service is not reached", owner, own, "http://127.0.0.1:1", http.StatusBadGateway},
	} {
		h := &Handler{TenantURL: c.tenantURL}
		req := httptest.NewRequest(http.MethodGet, "/provisioning/backing-services?services=postgres&"+c.query, nil)
		if c.bearer != "" {
			req.Header.Set("Authorization", c.bearer)
		}
		rec := httptest.NewRecorder()
		Serve(h.Routes(), []byte(callerTestSecret), nil).ServeHTTP(rec, req)
		body := rec.Body.String()
		if rec.Code != c.status || strings.Contains(body, `"services"`) != (c.status == http.StatusOK) {
			t.Errorf("%s: answered %d %s, want %d", c.name, rec.Code, strings.TrimSpace(body), c.status)
		}
	}
}
