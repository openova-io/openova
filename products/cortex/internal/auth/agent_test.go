package auth

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"math/big"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"
)

const agentIssuer = "https://console.acme.example"

// agentClaims are the claims catalyst-api writes for agent helper of Organization acme, with
// more applied on top; a nil value removes the claim.
func agentClaims(more map[string]any) map[string]any {
	c := map[string]any{"iss": agentIssuer, "aud": []string{"model-gateway", AgentAudience, "catalyst-api"}, "typ": "agent", "sub": "agent:acme/helper",
		"org": "acme", "org_id": "acme", "agent": "helper", "tier": "viewer", "email": "helper@acme.agents.invalid",
		"email_verified": false, "caller": "agent-runner", "iat": now.Unix(), "exp": now.Add(time.Minute).Unix(), "jti": "j-1"}
	for k, v := range more {
		if v == nil {
			delete(c, k)
		} else {
			c[k] = v
		}
	}
	return c
}

// agentKeySet is keySet with the RSA key also under its RFC 7638 thumbprint, pinned to RS256.
func agentKeySet(t *testing.T) []byte {
	testKeys(t)
	return keySet(t, map[string]string{"kty": "RSA", "kid": KeyID(&rsaKey.PublicKey), "use": "sig", "alg": "RS256",
		"n": b64(rsaKey.N.Bytes()), "e": b64(big.NewInt(int64(rsaKey.E)).Bytes())})
}

// stands is a Standing that lets every token pass.
func stands(context.Context, string) error { return nil }

func agentChecker(t *testing.T) *AgentChecker {
	doc := agentKeySet(t)
	a, err := NewAgent(AgentConfig{Issuer: agentIssuer, Organization: "acme", Now: func() time.Time { return now },
		Keys: func(context.Context) ([]byte, error) { return doc, nil }, Standing: stands})
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func TestAgentToken(t *testing.T) {
	a := agentChecker(t)
	thumb := KeyID(&rsaKey.PublicKey)
	admin := map[string]any{"email": "Boss@Acme.Example", "tier": "admin"}
	for _, tc := range []struct {
		name       string
		alg, kid   string
		more       map[string]any
		want       string // the check that fails; "" accepts
		principals []string
	}{
		{"an agent of its own", "RS256", thumb, nil, "", []string{"agent:acme/helper"}},
		{"an agent acting for an admin", "RS256", thumb, map[string]any{"acting_person": admin}, "", []string{"user:boss@acme.example", "org:members"}},
		{"a not-before in the past", "RS256", thumb, map[string]any{"nbf": now.Add(-time.Minute).Unix()}, "", []string{"agent:acme/helper"}},
		{"PS256", "PS256", thumb, nil, "algorithm", nil},
		{"ES256", "ES256", "e", nil, "algorithm", nil},
		{"a kid that is not the thumbprint", "RS256", "r", nil, "signature", nil},
		{"an unknown kid", "RS256", "nope", nil, "signature", nil},
		{"a realm token", "RS256", thumb, map[string]any{"typ": "Bearer"}, "type", nil},
		{"no typ", "RS256", thumb, map[string]any{"typ": nil}, "type", nil},
		{"another issuer", "RS256", thumb, map[string]any{"iss": issuer}, "issuer", nil},
		{"the cortex audience", "RS256", thumb, map[string]any{"aud": Audience}, "audience", nil},
		{"an expired token", "RS256", thumb, map[string]any{"exp": now.Add(-time.Second).Unix()}, "expiry", nil},
		{"no exp", "RS256", thumb, map[string]any{"exp": nil}, "expiry", nil},
		{"a not-before in the future", "RS256", thumb, map[string]any{"nbf": now.Add(time.Minute).Unix()}, "not-before", nil},
		{"a not-before that is text", "RS256", thumb, map[string]any{"nbf": "soon"}, "not-before", nil},
		{"another Organization", "RS256", thumb, map[string]any{"org_id": "other"}, "organization", nil},
		{"no org_id", "RS256", thumb, map[string]any{"org_id": nil}, "organization", nil},
		{"an agent name in capitals", "RS256", thumb, map[string]any{"agent": "Helper"}, "agent", nil},
		{"an agent name of one letter", "RS256", thumb, map[string]any{"agent": "h"}, "agent", nil},
		{"no agent", "RS256", thumb, map[string]any{"agent": nil}, "agent", nil},
		{"acting for a developer", "RS256", thumb, map[string]any{"acting_person": map[string]any{"email": "dev@acme.example", "tier": "developer"}}, "acting", nil},
		{"acting for no email", "RS256", thumb, map[string]any{"acting_person": map[string]any{"email": "boss", "tier": "admin"}}, "acting", nil},
		{"acting for text", "RS256", thumb, map[string]any{"acting_person": "boss@acme.example"}, "acting", nil},
		// Two checks fail: the first in order names the failure.
		// Each pair of neighbours in the order: the earlier names the failure.
		{"PS256 of an unknown kid", "PS256", "nope", nil, "algorithm", nil},
		{"an unknown kid of a realm token", "RS256", "nope", map[string]any{"typ": "Bearer"}, "signature", nil},
		{"a realm token of another issuer", "RS256", thumb, map[string]any{"typ": "Bearer", "iss": issuer}, "type", nil},
		{"another issuer for the cortex audience", "RS256", thumb, map[string]any{"iss": issuer, "aud": Audience}, "issuer", nil},
		{"the cortex audience, expired", "RS256", thumb, map[string]any{"aud": Audience, "exp": now.Add(-time.Second).Unix()}, "audience", nil},
		{"expired with a future not-before", "RS256", thumb, map[string]any{"exp": now.Add(-time.Second).Unix(), "nbf": now.Add(time.Minute).Unix()}, "expiry", nil},
		{"a future not-before of another Organization", "RS256", thumb, map[string]any{"nbf": now.Add(time.Minute).Unix(), "org_id": "other"}, "not-before", nil},
		{"another Organization's agent in capitals", "RS256", thumb, map[string]any{"org_id": "other", "agent": "Helper"}, "organization", nil},
		{"an agent in capitals acting for a developer", "RS256", thumb,
			map[string]any{"agent": "Helper", "acting_person": map[string]any{"email": "dev@acme.example", "tier": "developer"}}, "agent", nil},
		{"acting for two at signs", "RS256", thumb, map[string]any{"acting_person": map[string]any{"email": "a@b@acme.example", "tier": "admin"}}, "acting", nil},
		{"acting for a space", "RS256", thumb, map[string]any{"acting_person": map[string]any{"email": "boss @acme.example", "tier": "admin"}}, "acting", nil},
		{"an expired token of another Organization", "RS256", thumb, map[string]any{"org_id": "other", "exp": now.Add(-time.Second).Unix()}, "expiry", nil},
		{"a future not-before of another agent name", "RS256", thumb, map[string]any{"agent": "Helper", "nbf": now.Add(time.Minute).Unix()}, "not-before", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := a.Check(context.Background(), mint(t, tc.alg, tc.kid, agentClaims(tc.more)))
			if tc.want == "" {
				if err != nil || got.Subject != "agent:acme/helper" || !reflect.DeepEqual(got.Principals, tc.principals) {
					t.Fatalf("got %+v, %v; want subject agent:acme/helper and principals %v", got, err, tc.principals)
				}
				return
			}
			var e *Error
			if !errors.As(err, &e) || e.Check != tc.want || e.Reason == "" {
				t.Fatalf("want a failure of check %s with a reason, got %v", tc.want, err)
			}
		})
	}
}

// A null acting_person is present and names no one.
func TestAgentTokenNullActingPerson(t *testing.T) {
	a := agentChecker(t)
	c := agentClaims(nil)
	c["acting_person"] = nil // written as "acting_person":null
	_, err := a.Check(context.Background(), mint(t, "RS256", KeyID(&rsaKey.PublicKey), c))
	var e *Error
	if !errors.As(err, &e) || e.Check != "acting" {
		t.Fatalf("want a failure of check acting, got %v", err)
	}
}

// A token signed by a key outside the key set is refused, under its own thumbprint and under
// the thumbprint of the set's key.
func TestAgentTokenOfAKeyOutsideTheSet(t *testing.T) {
	a := agentChecker(t)
	other, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	for _, kid := range []string{KeyID(&other.PublicKey), KeyID(&rsaKey.PublicKey)} {
		h, _ := json.Marshal(map[string]string{"alg": "RS256", "kid": kid, "typ": "JWT"})
		c, _ := json.Marshal(agentClaims(nil))
		signed := b64(h) + "." + b64(c)
		digest := sha256.Sum256([]byte(signed))
		sig, err := rsa.SignPKCS1v15(rand.Reader, other, crypto.SHA256, digest[:])
		if err != nil {
			t.Fatal(err)
		}
		var e *Error
		if _, err := a.Check(context.Background(), signed+"."+b64(sig)); !errors.As(err, &e) || e.Check != "signature" {
			t.Errorf("kid %s: want a failure of check signature, got %v", kid, err)
		}
	}
}

func TestNewAgent(t *testing.T) {
	keys := func(context.Context) ([]byte, error) { return nil, nil }
	for _, tc := range []struct{ name, issuer, org string }{
		{"no Organization", agentIssuer, ""},
		{"an Organization in capitals", agentIssuer, "Acme"},
		{"an Organization with a leading hyphen", agentIssuer, "-acme"},
		{"an http issuer", "http://console.acme.example", "acme"},
	} {
		if _, err := NewAgent(AgentConfig{Issuer: tc.issuer, Organization: tc.org, Keys: keys, Standing: stands}); err == nil {
			t.Errorf("%s: NewAgent accepted it", tc.name)
		}
	}
	if _, err := NewAgent(AgentConfig{Issuer: agentIssuer, Organization: "acme", Keys: keys}); err == nil {
		t.Error("no Standing: NewAgent accepted it")
	}
	if _, err := NewAgent(AgentConfig{Issuer: agentIssuer, Organization: "acme", Keys: keys, Standing: stands}); err != nil {
		t.Fatalf("NewAgent refused a good configuration: %v", err)
	}
}

// The key identifier is the RFC 7638 thumbprint: the example of section 3.1 of RFC 7638 gives
// its published value.
func TestKeyIDIsTheRFC7638Thumbprint(t *testing.T) {
	n, err := base64.RawURLEncoding.DecodeString("0vx7agoebGcQSuuPiLJXZptN9nndrQmbXEps2aiAFbWhM78LhWx4cbbfAAtVT86zwu1RK7aPFFxuhDR1L6tSoc_BJECPebWKRXjBZCiFV4n3oknjhMstn64tZ_2W-5JsGY4Hc5n9yBXArwl93lqt7_RN5w6Cf0h4QyQ5v-65YGjQR0_FDW2QvzqY368QQMicAtaSqzs8KJZgnYb9c7d0zgdAZHzu6qMQvRL5hajrn1n91CbOpbISD08qNLyrdkt-bFTWhAI4vMQFh6WeZu0fM4lFd2NcRwr3XPksINHaQ-G_xBniIqbw0Ls1jF44-csFCur-kEgU8awapJzKnqDKgw")
	if err != nil {
		t.Fatal(err)
	}
	if got, want := KeyID(&rsa.PublicKey{N: new(big.Int).SetBytes(n), E: 65537}), "NzbLsXh8uDCcd-6MNwXF4W_7noWXFZAfHkxZsRGC9Xs"; got != want {
		t.Fatalf("KeyID = %q, want %q", got, want)
	}
}

func TestURLKeySource(t *testing.T) {
	doc := agentKeySet(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/auth/signers.jwks" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(doc)
	}))
	defer srv.Close()
	got, err := URLKeySource(srv.Client(), srv.URL+"/api/v1/auth/signers.jwks")(context.Background())
	if err != nil || string(got) != string(doc) {
		t.Fatalf("got %q, %v; want the key set", got, err)
	}
	if _, err := URLKeySource(srv.Client(), srv.URL+"/elsewhere")(context.Background()); err == nil || !strings.Contains(err.Error(), "404") {
		t.Fatalf("a missing key set gave %v, want an error naming 404", err)
	}
}
