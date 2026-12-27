// auth_pin_cookie_domain_test.go: which host each cookie of a PIN sign-in
// reaches (#4101).
//
// The readable hint is scoped to the domain of the REQUEST HOST, also on a
// pool-domain Organization console: a browser rejects a Set-Cookie whose
// Domain does not cover the current host. The session itself carries no
// Domain, so it stays on the console host.
package handler

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestSessionHintDomain_Table covers the request-host → hint-Domain
// derivation matrix (#4101).
func TestSessionHintDomain_Table(t *testing.T) {
	cases := []struct {
		name       string
		envDomain  string // CATALYST_SESSION_COOKIE_DOMAIN
		sovFQDN    string // SOVEREIGN_FQDN
		fwdHost    string // X-Forwarded-Host
		rawHost    string // r.Host (used when fwdHost empty)
		wantDomain string // expected Set-Cookie Domain seed (with leading dot or "")
	}{
		{
			name:       "explicit env override wins",
			envDomain:  "console.openova.io",
			sovFQDN:    "omantel.biz",
			fwdHost:    "console.demo.omani.homes",
			wantDomain: "console.openova.io",
		},
		{
			name:       "sovereign own console → .<sovereign-fqdn>",
			sovFQDN:    "omantel.biz",
			fwdHost:    "console.omantel.biz",
			wantDomain: ".omantel.biz",
		},
		{
			name:       "sovereign api host → .<sovereign-fqdn>",
			sovFQDN:    "omantel.biz",
			fwdHost:    "api.omantel.biz",
			wantDomain: ".omantel.biz",
		},
		{
			name:       "POOL-domain Org console → .<org>.<pool-zone> (BUG 1)",
			sovFQDN:    "omantel.biz",
			fwdHost:    "console.demo.omani.homes",
			wantDomain: ".demo.omani.homes",
		},
		{
			name:       "POOL-domain Org api host → .<org>.<pool-zone>",
			sovFQDN:    "omantel.biz",
			fwdHost:    "api.demo.omani.homes",
			wantDomain: ".demo.omani.homes",
		},
		{
			name:       "host with port stripped",
			sovFQDN:    "omantel.biz",
			fwdHost:    "console.demo.omani.homes:443",
			wantDomain: ".demo.omani.homes",
		},
		{
			name:       "falls back to r.Host when no X-Forwarded-Host",
			sovFQDN:    "omantel.biz",
			rawHost:    "console.demo.omani.homes",
			wantDomain: ".demo.omani.homes",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("CATALYST_SESSION_COOKIE_DOMAIN", tc.envDomain)
			t.Setenv("SOVEREIGN_FQDN", tc.sovFQDN)

			req := httptest.NewRequest(http.MethodGet, "/x", nil)
			if tc.rawHost != "" {
				req.Host = tc.rawHost
			}
			if tc.fwdHost != "" {
				req.Header.Set("X-Forwarded-Host", tc.fwdHost)
			}
			got := sessionHintDomain(req)
			if got != tc.wantDomain {
				t.Errorf("sessionHintDomain = %q, want %q", got, tc.wantDomain)
			}
		})
	}
}

// TestPinVerify_PoolDomainCookieScopedToOrgHost: a PIN verified on a
// pool-domain Organization console mints a session the browser keeps for that
// console host, and a hint for the Organization's own domain.
func TestPinVerify_PoolDomainCookieScopedToOrgHost(t *testing.T) {
	t.Setenv("SOVEREIGN_FQDN", "omantel.biz")
	t.Setenv("CATALYST_SESSION_COOKIE_DOMAIN", "")

	h := testPinSetup(t)
	h.pinStore.put("demo@openova.io", "123456", "req-1")

	body := `{"email":"demo@openova.io","pin":"123456","requestId":"req-1"}`
	req := httptest.NewRequest(http.MethodPost,
		"http://console.demo.omani.homes/api/v1/auth/pin/verify",
		strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Forwarded-Host", "console.demo.omani.homes")
	req.Header.Set("X-Forwarded-Proto", "https")
	w := httptest.NewRecorder()
	h.HandlePinVerify(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("status: got %d want 200; body=%s", w.Code, w.Body.String())
	}
	sc := findLiveCookie(w.Result().Cookies(), "catalyst_session")
	if sc == nil {
		t.Fatal("catalyst_session cookie not set")
	}
	assertHostOnlySession(t, w.Result().Cookies(), "demo.omani.homes")
	if !sc.Secure {
		t.Error("catalyst_session must be Secure on an https forwarded request")
	}
}

// TestPinVerify_SovereignConsoleSessionIsHostOnly: the same on the Sovereign's
// own console.
func TestPinVerify_SovereignConsoleSessionIsHostOnly(t *testing.T) {
	t.Setenv("SOVEREIGN_FQDN", "omantel.biz")
	t.Setenv("CATALYST_SESSION_COOKIE_DOMAIN", "")

	h := testPinSetup(t)
	h.pinStore.put("ops@omantel.biz", "123456", "req-1")

	body := `{"email":"ops@omantel.biz","pin":"123456","requestId":"req-1"}`
	req := httptest.NewRequest(http.MethodPost,
		"http://console.omantel.biz/api/v1/auth/pin/verify",
		strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Forwarded-Host", "console.omantel.biz")
	req.Header.Set("X-Forwarded-Proto", "https")
	w := httptest.NewRecorder()
	h.HandlePinVerify(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("status: got %d want 200; body=%s", w.Code, w.Body.String())
	}
	assertHostOnlySession(t, w.Result().Cookies(), "omantel.biz")
}
