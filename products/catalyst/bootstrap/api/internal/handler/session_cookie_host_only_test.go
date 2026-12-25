// session_cookie_host_only_test.go: every path that starts or ends a console
// session keeps the session cookie on the console host, and expires the
// domain-wide one an earlier release set.
package handler

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// findLiveCookie returns the cookie the browser holds after the response: the
// LAST one of that name with a value. Responses also carry clears of the same
// name.
func findLiveCookie(cookies []*http.Cookie, name string) *http.Cookie {
	var live *http.Cookie
	for _, c := range cookies {
		if c.Name == name && c.Value != "" && c.MaxAge >= 0 {
			live = c
		}
	}
	return live
}

// hasClear reports whether the response expires name at exactly this Domain. A
// leading dot has no meaning in a Domain attribute (RFC 6265 section 5.2.3).
func hasClear(cookies []*http.Cookie, name, domain string) bool {
	for _, c := range cookies {
		if c.Name == name && strings.TrimPrefix(c.Domain, ".") == domain && c.Value == "" && c.MaxAge < 0 {
			return true
		}
	}
	return false
}

// assertHostOnlySession checks a sign-in response: the session has no Domain,
// no cookie but the hint holds a value for the wide domain, the wide session
// cookies are expired, and the hint keeps the wide domain.
func assertHostOnlySession(t *testing.T, cookies []*http.Cookie, wide string) {
	t.Helper()
	session := findLiveCookie(cookies, "catalyst_session")
	if session == nil {
		t.Fatal("catalyst_session cookie not set")
	}
	if session.Domain != "" {
		t.Errorf("catalyst_session Domain: got %q want none", session.Domain)
	}
	if !session.HttpOnly {
		t.Error("catalyst_session must be HttpOnly")
	}
	for _, c := range cookies {
		if c.Domain != "" && c.Value != "" && c.Name != SessionHintCookieName {
			t.Errorf("cookie %s holds a value for the whole domain %q", c.Name, c.Domain)
		}
	}
	assertWideSessionExpired(t, cookies, wide)
	hint := findLiveCookie(cookies, SessionHintCookieName)
	if hint == nil {
		t.Fatalf("%s not set", SessionHintCookieName)
	}
	if hint.Domain != wide {
		t.Errorf("hint Domain: got %q want %q", hint.Domain, wide)
	}
}

func assertWideSessionExpired(t *testing.T, cookies []*http.Cookie, wide string) {
	t.Helper()
	for _, name := range []string{"catalyst_session", "catalyst_refresh"} {
		if !hasClear(cookies, name, wide) {
			t.Errorf("the domain-wide %s of an earlier release is not expired at %q", name, wide)
		}
	}
}

func TestSessionCookieDomain_OnlyTheConfiguredValue(t *testing.T) {
	t.Setenv("SOVEREIGN_FQDN", "omantel.biz")
	t.Setenv("CATALYST_SESSION_COOKIE_DOMAIN", "")
	if got := sessionCookieDomain(); got != "" {
		t.Errorf("without a configured domain: got %q want none", got)
	}
	t.Setenv("CATALYST_SESSION_COOKIE_DOMAIN", " console.example.test ")
	if got := sessionCookieDomain(); got != "console.example.test" {
		t.Errorf("configured domain: got %q", got)
	}
}

func TestAuthHandover_SovereignSessionIsHostOnly(t *testing.T) {
	t.Setenv("SOVEREIGN_FQDN", "sov.test")
	t.Setenv("CATALYST_SESSION_COOKIE_DOMAIN", "")
	h, privKey, _ := testHandoverSetup(t)
	req := httptest.NewRequest(http.MethodGet, "/auth/handover?token="+mintValidToken(t, privKey), nil)
	req.Header.Set("X-Forwarded-Host", "console.sov.test")
	w := httptest.NewRecorder()
	h.AuthHandover(w, req)
	assertHostOnlySession(t, w.Result().Cookies(), "sov.test")
}

func TestAuthOrgHandover_SessionIsHostOnly(t *testing.T) {
	h, secret := orgHandoverTestSetup(t)
	t.Setenv("CATALYST_SESSION_COOKIE_DOMAIN", "")
	token := mintMemberToken(t, secret, "demo@openova.io", time.Now().Add(15*time.Minute))
	w := httptest.NewRecorder()
	h.AuthOrgHandover(w, orgHandoverRequest(token))
	assertHostOnlySession(t, w.Result().Cookies(), "demo.omani.homes")
}

func TestAuthTestSession_SessionIsHostOnly(t *testing.T) {
	t.Setenv(testSessionEnvVar, "true")
	t.Setenv("SOVEREIGN_FQDN", "omantel.biz")
	t.Setenv("CATALYST_SESSION_COOKIE_DOMAIN", "")
	h := testPinSetup(t)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/test-session?tier=owner", nil)
	req.Header.Set("X-Forwarded-Host", "console.omantel.biz")
	req.Header.Set("X-Forwarded-Proto", "https")
	w := httptest.NewRecorder()
	h.HandleAuthTestSession(w, req)
	assertHostOnlySession(t, w.Result().Cookies(), "omantel.biz")
}

// TestSignOut_ClearsHostAndWideCookies covers both sign-out routes.
func TestSignOut_ClearsHostAndWideCookies(t *testing.T) {
	t.Setenv("SOVEREIGN_FQDN", "omantel.biz")
	t.Setenv("CATALYST_SESSION_COOKIE_DOMAIN", "")
	h := &Handler{log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	for method, handle := range map[string]http.HandlerFunc{
		http.MethodDelete: h.HandleAuthLogout,
		http.MethodPost:   h.HandleAuthSessionLogout,
	} {
		t.Run(method, func(t *testing.T) {
			req := httptest.NewRequest(method, "/api/v1/auth/session", nil)
			req.Header.Set("X-Forwarded-Host", "console.omantel.biz")
			req.Header.Set("X-Forwarded-Proto", "https")
			w := httptest.NewRecorder()
			handle(w, req)
			cookies := w.Result().Cookies()
			for _, name := range []string{"catalyst_session", "catalyst_refresh"} {
				if !hasClear(cookies, name, "") {
					t.Errorf("%s of the console host is not expired", name)
				}
			}
			assertWideSessionExpired(t, cookies, "omantel.biz")
			if !hasClear(cookies, SessionHintCookieName, "omantel.biz") {
				t.Errorf("%s is not expired at the domain it was set for", SessionHintCookieName)
			}
		})
	}
}

// TestSignOut_ConfiguredDomainClearsOnce: with a configured domain there is
// one cookie of each name, so one clear of each.
func TestSignOut_ConfiguredDomainClearsOnce(t *testing.T) {
	t.Setenv("SOVEREIGN_FQDN", "omantel.biz")
	t.Setenv("CATALYST_SESSION_COOKIE_DOMAIN", "console.example.test")
	h := &Handler{log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	w := httptest.NewRecorder()
	h.HandleAuthLogout(w, httptest.NewRequest(http.MethodDelete, "/api/v1/auth/session", nil))
	if got := len(w.Result().Cookies()); got != 3 {
		t.Errorf("Set-Cookie lines: got %d want 3 (session, refresh, hint)", got)
	}
}
