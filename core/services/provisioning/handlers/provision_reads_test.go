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
// member and to the superadmin role, everybody else reads what the waiting
// page shows, and nobody is turned away for the token he holds or lacks.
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
	const short = `{"status":"failed","steps":[{"name":"Create the Organization","status":"completed"},` +
		`{"name":"Install","status":"failed"}]}`

	for _, path := range []string{"/provisioning/status/p1", "/provisioning/tenant/org-a"} {
		for _, c := range []struct {
			name, bearer, tenantURL string
			status                  int
			full                    bool
		}{
			{"no token", "", tenant.URL, http.StatusOK, false},
			{"no bearer form", "Basic x", tenant.URL, http.StatusOK, false},
			{"a token of another signer", signedAs(t, "another-secret", jwt.MapClaims{"sub": "u-owner"}), tenant.URL, http.StatusOK, false},
			{"a superadmin of another signer", signedAs(t, "another-secret", jwt.MapClaims{"sub": "x", "role": "superadmin"}), tenant.URL, http.StatusOK, false},
			{"a signed-in stranger", bearerOf(t, "u-stranger"), tenant.URL, http.StatusOK, false},
			{"the owner", bearerOf(t, "u-owner"), tenant.URL, http.StatusOK, true},
			{"a viewer", bearerOf(t, "u-viewer"), tenant.URL, http.StatusOK, true},
			{"the superadmin role", signedAs(t, callerTestSecret, jwt.MapClaims{"sub": "x", "role": "superadmin"}), tenant.URL, http.StatusOK, true},
			{"the owner, the tenant service is down", bearerOf(t, "u-owner"), down.URL, http.StatusBadGateway, false},
			{"no token, the tenant service is down", "", down.URL, http.StatusOK, false},
		} {
			h := &Handler{Provisions: oneProvision{p: p}, TenantURL: c.tenantURL}
			req := httptest.NewRequest(http.MethodGet, path, nil)
			if c.bearer != "" {
				req.Header.Set("Authorization", c.bearer)
			}
			rec := httptest.NewRecorder()
			Serve(h.Routes(), []byte(callerTestSecret)).ServeHTTP(rec, req)
			body := strings.TrimSpace(rec.Body.String())
			if rec.Code != c.status {
				t.Errorf("%s, %s: answered %d %s, want %d", path, c.name, rec.Code, body, c.status)
				continue
			}
			switch {
			case c.full:
				var got store.Provision
				if err := json.Unmarshal([]byte(body), &got); err != nil || got.OrderID != p.OrderID || got.Subdomain != p.Subdomain || len(got.Steps) != 2 || got.Steps[1].Message != "why it failed" {
					t.Errorf("%s, %s: answered %s, want the record", path, c.name, body)
				}
			case c.status == http.StatusOK && body != short:
				t.Errorf("%s, %s: answered %s, want only %s", path, c.name, body, short)
			case strings.Contains(body, "org-a"):
				t.Errorf("%s, %s: answered %s, want nothing of the record", path, c.name, body)
			}
		}
	}
}

// The waiting page and the gate test read the steps as a list, also before the
// first one is written; an unknown provision is a 404.
func TestProvisionReads_NoStepsAndNoProvision(t *testing.T) {
	h := &Handler{Provisions: oneProvision{p: &store.Provision{ID: "p1", TenantID: "org-a", Status: "pending"}}}
	for path, want := range map[string]string{
		"/provisioning/tenant/org-a": `{"status":"pending","steps":[]}`,
		"/provisioning/tenant/org-b": `{"error":"provision not found for tenant"}`,
		"/provisioning/status/p2":    `{"error":"provision not found"}`,
	} {
		rec := httptest.NewRecorder()
		Serve(h.Routes(), []byte(callerTestSecret)).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if got := strings.TrimSpace(rec.Body.String()); got != want {
			t.Errorf("%s: answered %d %s, want %s", path, rec.Code, got, want)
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
		rec := httptest.NewRecorder()
		h.Routes().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/provisioning/backing-services?"+query, nil))
		if rec.Code != want {
			t.Errorf("?%s: answered %d %s, want %d", query, rec.Code, strings.TrimSpace(rec.Body.String()), want)
		}
	}
}
