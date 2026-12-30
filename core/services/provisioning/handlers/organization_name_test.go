package handlers

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestCheckOrganizationName — through the handler main.go mounts (Serve):
// only a signed-in caller is answered, catalyst-api is asked with this
// service's own token, and an answer that does not say clearly whether the
// Organization exists is 503, never "not taken".
func TestCheckOrganizationName(t *testing.T) {
	const path = organizationNamePath + "acme"
	for name, c := range map[string]struct {
		status int
		answer string
		want   int
		body   string
	}{
		"held":                   {200, `{"organization":"acme","exists":true}`, 200, `"taken":true`},
		"free":                   {200, `{"organization":"acme","exists":false}`, 200, `"taken":false`},
		"commit path not ready":  {503, `{"error":"not-ready"}`, 503, "cannot be read"},
		"an older catalyst-api":  {405, ``, 503, "cannot be read"},
		"200 without the answer": {200, `{}`, 503, "cannot be read"},
	} {
		t.Run(name, func(t *testing.T) {
			h, api, _ := apiHarness(t, c.status, c.answer)
			rec := askName(h, path, bearerOf(t, "user-1"))
			if rec.Code != c.want || !strings.Contains(rec.Body.String(), c.body) {
				t.Errorf("answer %d %s; want %d with %s", rec.Code, rec.Body, c.want, c.body)
			}
			calls := api.calls()
			if len(calls) != 1 || calls[0].method != http.MethodGet || calls[0].path != internalOrganizationsPath+"/acme" ||
				calls[0].auth != "Bearer provisioning-sa-token" {
				t.Errorf("catalyst-api was asked %+v", calls)
			}
		})
	}

	h, api, _ := apiHarness(t, 200, `{"exists":false}`)
	if rec := askName(h, path, ""); rec.Code != http.StatusUnauthorized {
		t.Errorf("without a token: %d; want 401", rec.Code)
	}
	if rec := askName(h, organizationNamePath+"Not_A_Name", bearerOf(t, "user-1")); rec.Code != http.StatusBadRequest {
		t.Errorf("no name of an Organization: %d; want 400", rec.Code)
	}
	if n := len(api.calls()); n != 0 {
		t.Errorf("a refused question asked catalyst-api %d times", n)
	}
	h.OrganizationAPI.URL = "http://127.0.0.1:1"
	if rec := askName(h, path, bearerOf(t, "user-1")); rec.Code != http.StatusServiceUnavailable {
		t.Errorf("catalyst-api unreachable: %d; want 503", rec.Code)
	}
	h.OrganizationAPI = nil
	if rec := askName(h, path, bearerOf(t, "user-1")); rec.Code != http.StatusServiceUnavailable {
		t.Errorf("catalyst-api not configured: %d; want 503", rec.Code)
	}
}

func askName(h *Handler, path, authorization string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, path, nil)
	if authorization != "" {
		req.Header.Set("Authorization", authorization)
	}
	rec := httptest.NewRecorder()
	Serve(h.Routes(), []byte(callerTestSecret), nil).ServeHTTP(rec, req)
	return rec
}
