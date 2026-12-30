package main

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/auth"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/handoverjwt"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/orgconsole"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/store"
)

// TestMakeSessionValidator_AcceptsOnlyASession: the OpenID provider signs a
// person in from a session of this API. Another token of the same key is not
// one.
func TestMakeSessionValidator_AcceptsOnlyASession(t *testing.T) {
	const issuer = "https://console.site.example"
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := handoverjwt.New(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}), "", 0)
	if err != nil {
		t.Fatal(err)
	}
	validate := makeSessionValidator(signer, issuer, nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
	exp := time.Now().Add(time.Hour).Unix()
	for _, c := range []struct {
		name   string
		claims jwt.MapClaims
		ok     bool
	}{
		{"session", jwt.MapClaims{"iss": issuer, "typ": "session", "email": "a@b.example", "exp": exp}, true},
		{"support session", jwt.MapClaims{"iss": issuer, "typ": "session", "email": "support+a@b.example", "support_session": true, "exp": exp}, false},
		{"agent token", jwt.MapClaims{"iss": issuer, "typ": "agent", "aud": "catalyst-api", "sub": "agent:x", "exp": exp}, false},
		{"another kind", jwt.MapClaims{"iss": issuer, "email": "a@b.example", "role": "sovereign-admin", "exp": exp}, false},
		{"another issuer", jwt.MapClaims{"iss": "https://x.example", "typ": "session", "email": "a@b.example", "exp": exp}, false},
		{"no expiry", jwt.MapClaims{"iss": issuer, "typ": "session", "email": "a@b.example"}, false},
	} {
		tok, err := jwt.NewWithClaims(jwt.SigningMethodRS256, c.claims).SignedString(key)
		if err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest(http.MethodGet, "/oidc/auth", nil)
		req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: tok})
		email, _, err := validate(req)
		if (err == nil) != c.ok || (c.ok && email != "a@b.example") {
			t.Errorf("%s: %q, %v; want accepted=%v", c.name, email, err, c.ok)
		}
	}
}

// The provider the binary runs accepts the address the realm import gives
// Keycloak's broker, and asks the index it is handed for the consoles.
func TestNewOIDCProvider_IsWiredToTheRealmsBroker(t *testing.T) {
	t.Setenv("SOVEREIGN_FQDN", "sovereign.example")
	t.Setenv("CATALYST_KC_PUBLIC_ADDR", "")
	t.Setenv("CATALYST_KC_REALM", "acme")
	t.Setenv("CATALYST_PIN_BROKER_CLIENT_ID", "")
	p := newOIDCProvider("https://api.sovereign.example", "test-only", nil, nil, func(host string) bool { return host == "console.a.example" }, slog.Default())
	if want := "https://auth.sovereign.example/realms/acme/broker/catalyst-pin/endpoint"; p.RedirectURI != want {
		t.Errorf("RedirectURI %q, want %q", p.RedirectURI, want)
	}
	if p.ExpectedClientID != "catalyst-pin" || !p.OrganizationConsole("console.a.example") || p.OrganizationConsole("console.b.example") {
		t.Errorf("client %q, or the index of consoles is not asked", p.ExpectedClientID)
	}
}

// Without the cache of the regions' routes no Organization's console is asked.
func TestSignInStep_WithoutTheCacheNoConsoleIsAsked(t *testing.T) {
	x := orgconsole.New()
	x.Replace([]store.TenantRegistration{{
		Host: "console.acme.pool.test", TenantID: "tnt-acme", TenantKind: store.TenantKindOrg, OrganizationNamespace: "acme", ServesSignInStep: true,
	}})
	if !x.ServesSignInStep("console.acme.pool.test") || signInStep(x, nil)("console.acme.pool.test") {
		t.Error("the console is asked although nobody knows which route answers there")
	}
}
