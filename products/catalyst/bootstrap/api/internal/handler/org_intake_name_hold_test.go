package handler

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// A name that an order of the storefront holds is not given to an
// Organization created here, and neither is one nobody can tell about. Every
// other answer of the storefront's check leaves the create to its own rules.
func TestCreateOrganization_ANameAnOrderHolds(t *testing.T) {
	for name, c := range map[string]struct {
		status int
		answer string
		want   int
	}{
		"held by an order":    {200, `{"available":false,"reason":"held"}`, http.StatusConflict},
		"free":                {200, `{"available":true}`, http.StatusAccepted},
		"reserved there only": {200, `{"available":false,"reason":"reserved"}`, http.StatusAccepted},
		"an Organization's":   {200, `{"available":false,"reason":"taken"}`, http.StatusAccepted},
		"nobody can tell":     {503, `{"error":"the name cannot be checked right now"}`, http.StatusServiceUnavailable},
		"no answer in it":     {200, `{}`, http.StatusServiceUnavailable},
		"not JSON":            {200, `<html>`, http.StatusServiceUnavailable},
	} {
		t.Run(name, func(t *testing.T) {
			var asked string
			gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				asked = r.Method + " " + r.URL.Path
				w.WriteHeader(c.status)
				_, _ = io.WriteString(w, c.answer)
			}))
			defer gateway.Close()
			t.Setenv(orgGatewayURLEnv, gateway.URL)
			h, _, _, _, _ := newTestHandlerWithOrganizationDeps(t)
			h.SetOrgJWTSecret([]byte("the storefront's services are installed"))

			if got := createAcmeOrganization(h); got != c.want {
				t.Errorf("answer %d; want %d", got, c.want)
			}
			if asked != "GET /api/tenant/check-slug/acme" {
				t.Errorf("asked %q", asked)
			}
			kept := 0
			if c.want == http.StatusAccepted {
				kept = 1
			}
			if got := len(h.orgTenantDeps.Store.List()); got != kept {
				t.Errorf("%d records kept; want %d", got, kept)
			}
		})
	}
	t.Run("a Sovereign without the storefront", func(t *testing.T) {
		t.Setenv(orgGatewayURLEnv, "http://127.0.0.1:1")
		h, _, _, _, _ := newTestHandlerWithOrganizationDeps(t)
		if got := createAcmeOrganization(h); got != http.StatusAccepted {
			t.Errorf("answer %d; want 202", got)
		}
	})
}

func createAcmeOrganization(h *Handler) int {
	req := httptest.NewRequest(http.MethodPost, "/api/v1/organizations",
		strings.NewReader(`{"subdomain":"acme","admin_email":"admin@acme.test","domain_mode":"free-subdomain"}`))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.HandleCreateOrganization(rec, req)
	return rec.Code
}
