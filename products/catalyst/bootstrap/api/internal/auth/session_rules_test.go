package auth

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"maps"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

const (
	testOwnIssuer   = "https://console.site.example"
	testRealmIssuer = "https://auth.site.example/realms/sovereign"
	testClient      = "catalyst-ui"
)

// payload is a set of claims; with returns a copy with changes, a nil value
// removes the claim.
type payload map[string]any

func (p payload) with(changes payload) payload {
	out := maps.Clone(p)
	for k, v := range changes {
		if v == nil {
			delete(out, k)
			continue
		}
		out[k] = v
	}
	return out
}

func (p payload) json(t *testing.T) string {
	t.Helper()
	b, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// TestValidateToken_WhatIsASession walks every kind of token the two keys
// sign and holds the check to the kinds that are sessions.
func TestValidateToken_WhatIsASession(t *testing.T) {
	own, realm := rsaKey(t), rsaKey(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"keys": []map[string]string{{"kid": "realm-kid", "kty": "RSA", "alg": "RS256", "use": "sig",
			"n": base64.RawURLEncoding.EncodeToString(realm.N.Bytes()),
			"e": base64.RawURLEncoding.EncodeToString(big.NewInt(int64(realm.E)).Bytes())}}})
	}))
	defer srv.Close()
	cfg := &Config{
		LocalPublicKey: &own.PublicKey, LocalKeyID: "own-kid", LocalIssuer: testOwnIssuer,
		RealmIssuers: []string{testRealmIssuer, "http://keycloak.keycloak.svc/realms/sovereign"},
		ClientID:     testClient, JWKSCache: NewJWKSCache(srv.URL, time.Minute),
	}

	now := time.Now().Unix()
	session := payload{"iss": testOwnIssuer, "sub": "a@b.example", "email": "a@b.example", "typ": "session",
		"iat": now, "exp": now + 8*3600, "jti": "j"}
	owner := payload{"iss": testOwnIssuer, "sub": "a@b.example", "email": "a@b.example", "tier": "owner",
		"realm_access": map[string]any{"roles": []string{"catalyst-owner", "sovereign-admins"}}, "iat": now, "exp": now + 7200, "jti": "j"}
	agent := payload{"iss": testOwnIssuer, "sub": "agent:acme/x", "typ": "agent", "agent": "x", "org_id": "acme", "tier": "viewer",
		"aud": []string{"model-gateway", "catalyst-api"}, "iat": now, "exp": now + 600}
	access := payload{"iss": testRealmIssuer, "sub": "u-1", "email": "a@b.example", "typ": "Bearer", "azp": testClient,
		"aud": "account", "iat": now, "exp": now + 300}
	// A token that enters an Organization: signed by the same key, handed
	// to another console, never a session here.
	enter := payload{"iss": testOwnIssuer, "sub": "a@b.example", "email": "a@b.example", "role": "sovereign-admin",
		"sovereign_fqdn": "site.example", "iat": now, "exp": now + 300, "jti": "j", "support_session": true}

	for _, c := range []struct {
		name   string
		realm  bool // signed by the realm's key, else by the API's own
		claims payload
		ok     bool
	}{
		{"own session", false, session, true},
		{"own session, issuer with a slash", false, session.with(payload{"iss": testOwnIssuer + "/"}), true},
		{"own session of three hours from a tool", false, session.with(payload{"exp": now + 10800, "tier": "owner"}), true},
		{"own session of another issuer", false, session.with(payload{"iss": "https://console.other.example"}), false},
		{"own session without an issuer", false, session.with(payload{"iss": nil}), false},
		{"own session without an expiry", false, session.with(payload{"exp": nil}), false},
		{"own session with the expiry zero", false, session.with(payload{"exp": 0}), false},
		{"own session, expired", false, session.with(payload{"exp": now - 1}), false},

		{"operator owner session", false, owner, true},
		{"operator owner session, too long", false, owner.with(payload{"exp": now + 7201}), false},
		{"operator owner session without iat", false, owner.with(payload{"iat": nil}), false},
		{"operator owner session with an audience", false, owner.with(payload{"aud": "x"}), false},
		{"operator owner session with a purpose", false, owner.with(payload{"purpose": "x"}), false},
		{"operator owner session of a lower tier", false, owner.with(payload{"tier": "admin"}), false},
		{"operator owner session without the role", false, owner.with(payload{"realm_access": nil}), false},
		{"operator owner session without an email", false, owner.with(payload{"email": nil}), false},
		{"operator owner session without an issuer", false, owner.with(payload{"iss": nil}), false},

		{"agent token", false, agent, true},
		{"agent token for the model gateway only", false, agent.with(payload{"aud": []string{"model-gateway"}}), false},
		{"agent token without an audience", false, agent.with(payload{"aud": nil}), false},
		{"agent token of another issuer", false, agent.with(payload{"iss": "https://console.other.example"}), false},
		{"agent token without an expiry", false, agent.with(payload{"exp": nil}), false},

		{"token that enters an Organization", false, enter, false},
		{"own ID token", false, session.with(payload{"typ": "ID", "aud": "keycloak"}), false},
		{"own access token of the OpenID provider", false, session.with(payload{"typ": "Bearer"}), false},
		{"own key, claims of a realm token", false, access, false},

		{"realm access token", true, access, true},
		{"realm access token, in-cluster issuer", true, access.with(payload{"iss": "http://keycloak.keycloak.svc/realms/sovereign"}), true},
		{"realm access token of another realm", true, access.with(payload{"iss": "https://auth.site.example/realms/master"}), false},
		{"realm access token of another client", true, access.with(payload{"azp": "grafana"}), false},
		{"realm access token without a client", true, access.with(payload{"azp": nil}), false},
		{"realm ID token", true, access.with(payload{"typ": "ID", "aud": testClient}), false},
		{"realm refresh token", true, access.with(payload{"typ": "Refresh"}), false},
		{"realm token without a kind", true, access.with(payload{"typ": nil}), false},
		{"realm access token without an expiry", true, access.with(payload{"exp": nil}), false},
		{"realm access token, expired", true, access.with(payload{"exp": now - 1}), false},
		{"realm key, claims of an own session", true, session, false},
		{"realm key, claims of an operator owner session", true, owner, false},
		{"realm key, claims of an agent token", true, agent, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			key, header := own, `{"alg":"RS256","typ":"JWT"}`
			if c.realm {
				key, header = realm, `{"alg":"RS256","typ":"JWT","kid":"realm-kid"}`
			}
			_, err := cfg.ValidateToken(context.Background(), signedJWT(t, key, header, c.claims.json(t)))
			if (err == nil) != c.ok {
				t.Fatalf("accepted=%v (%v), want %v", err == nil, err, c.ok)
			}
		})
	}
}

// TestValidateToken_NothingConfiguredIsRefused: an issuer or client that is
// not configured matches no token, also not one that states an empty value.
func TestValidateToken_NothingConfiguredIsRefused(t *testing.T) {
	key := rsaKey(t)
	exp := time.Now().Add(time.Hour).Unix()
	for _, iss := range []string{"", "/", testOwnIssuer} {
		cfg := &Config{LocalPublicKey: &key.PublicKey}
		tok := signedJWT(t, key, `{"alg":"RS256"}`, payload{"iss": iss, "typ": "session", "exp": exp}.json(t))
		if _, err := cfg.ValidateToken(context.Background(), tok); err == nil {
			t.Errorf("issuer %q accepted with no issuer configured", iss)
		}
	}
	s := stamp{Issuer: testRealmIssuer, Kind: "Bearer", Expires: exp}
	if err := s.realmToken([]string{testRealmIssuer}, "", time.Now()); err == nil {
		t.Error("a realm token without a client accepted with no client configured")
	}
	cfg := &Config{LocalPublicKey: &key.PublicKey, LocalKeyID: "k", LocalIssuer: testOwnIssuer}
	tok := signedJWT(t, key, `{"alg":"RS256","kid":"other"}`, `{}`)
	if _, err := cfg.ValidateToken(context.Background(), tok); err == nil || !strings.Contains(err.Error(), "no key verifies") {
		t.Errorf("a token of an unknown key with no key set: %v", err)
	}
}

// TestCheckOwnSession: the OpenID provider of the API signs a person in from
// a session only, never from an agent token.
func TestCheckOwnSession(t *testing.T) {
	now := time.Now().Unix()
	base := payload{"iss": testOwnIssuer, "email": "a@b.example", "typ": "session", "iat": now, "exp": now + 60}
	for name, c := range map[string]struct {
		claims payload
		ok     bool
	}{
		"session":              {base, true},
		"agent token":          {base.with(payload{"typ": "agent", "aud": "catalyst-api"}), false},
		"no kind":              {base.with(payload{"typ": nil}), false},
		"no expiry":            {base.with(payload{"exp": nil}), false},
		"another issuer":       {base.with(payload{"iss": "https://x.example"}), false},
		"operator owner token": {base.with(payload{"typ": nil, "tier": "owner", "realm_access": map[string]any{"roles": []string{"catalyst-owner"}}}), true},
	} {
		if err := CheckOwnSession(makeJWT(t, c.claims.json(t)), testOwnIssuer); (err == nil) != c.ok {
			t.Errorf("%s: %v, want accepted=%v", name, err, c.ok)
		}
	}
}
