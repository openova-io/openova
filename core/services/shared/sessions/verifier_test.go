package sessions

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"github.com/openova-io/openova/core/services/shared/endedsessions"
	"github.com/openova-io/openova/core/services/shared/endedsessions/endedsessionstest"
)

const (
	ownIssuer   = "https://console.site.example"
	realmIssuer = "https://auth.site.example/realms/sovereign"
	client      = "catalyst-ui"
)

// claims is a set of claims; with returns a copy with changes, a nil value
// removes the claim.
type claims map[string]any

func (c claims) with(changes claims) claims {
	out := maps.Clone(c)
	for k, v := range changes {
		if v == nil {
			delete(out, k)
			continue
		}
		out[k] = v
	}
	return out
}

func newKey(t *testing.T) *rsa.PrivateKey {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	return key
}

// sign signs c with key; kid "" names no key.
func sign(t *testing.T, key *rsa.PrivateKey, kid string, c claims) string {
	t.Helper()
	token := jwt.NewWithClaims(jwt.SigningMethodRS256, jwt.MapClaims(c))
	if kid != "" {
		token.Header["kid"] = kid
	}
	raw, err := token.SignedString(key)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// The check a service reads from the published document answers as the check
// of the API that published it, for each kind of token and each part of the
// check. The full table of kinds is
// products/catalyst/bootstrap/api/internal/auth/session_rules_test.go.
func TestTheDocumentGivesTheSameCheck(t *testing.T) {
	own, realm, stranger := newKey(t), newKey(t), newKey(t)
	realmUp := true
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if !realmUp {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"keys": []*JWK{jwkOf(&realm.PublicKey, "realm-kid")}})
	}))
	defer srv.Close()
	store := endedsessionstest.NewMemory()
	record := endedsessions.New(store)
	api := Verifier{
		Key: &own.PublicKey, KeyID: "own-kid", Issuer: ownIssuer,
		RealmKeys: NewJWKSCache(srv.URL, time.Minute), RealmIssuers: []string{realmIssuer}, RealmClient: client,
		Ended: record,
	}
	document, err := json.Marshal(api.Document())
	if err != nil {
		t.Fatal(err)
	}
	service, err := NewVerifier(document, record)
	if err != nil {
		t.Fatal(err)
	}

	now := time.Now().Unix()
	session := claims{"iss": ownIssuer, "sub": "a@b.example", "email": "a@b.example", "typ": "session", "iat": now, "exp": now + 3600, "jti": "j"}
	access := claims{"iss": realmIssuer, "sub": "u-1", "email": "a@b.example", "typ": "Bearer", "azp": client, "iat": now, "exp": now + 300, "sid": "s"}
	agent := claims{"iss": ownIssuer, "sub": "agent:acme/x", "typ": "agent", "aud": []string{"catalyst-api"}, "iat": now, "exp": now + 600}
	ended := session.with(claims{"jti": "ended"})
	if err := record.End(context.Background(), Stamp{ID: "ended", Expires: now + 3600}.EndedSession("")); err != nil {
		t.Fatal(err)
	}

	for _, c := range []struct {
		name  string
		token string
		ok    bool
	}{
		{"own session", sign(t, own, "", session), true},
		{"agent token", sign(t, own, "own-kid", agent), true},
		{"realm access token", sign(t, realm, "realm-kid", access), true},
		{"own key under another name", sign(t, own, "other", session), true},
		{"signed by a stranger", sign(t, stranger, "", session), false},
		{"signed by a stranger under the own name", sign(t, stranger, "own-kid", session), false},
		{"signed by a stranger under the realm's name", sign(t, stranger, "realm-kid", access), false},
		{"another issuer", sign(t, own, "", session.with(claims{"iss": "https://console.other.example"})), false},
		{"not a session", sign(t, own, "", session.with(claims{"typ": "ID"})), false},
		{"agent token for another service", sign(t, own, "", agent.with(claims{"aud": "model-gateway"})), false},
		{"realm token of another client", sign(t, realm, "realm-kid", access.with(claims{"azp": "grafana"})), false},
		{"expired", sign(t, own, "", session.with(claims{"exp": now - 1})), false},
		{"ended", sign(t, own, "", ended), false},
		{"not a token", "a.b", false},
	} {
		for who, v := range map[string]Verifier{"api": api, "service": service} {
			if err := v.Verify(context.Background(), c.token); (err == nil) != c.ok {
				t.Errorf("%s, %s: %v; want accepted=%v", c.name, who, err, c.ok)
			}
		}
	}

	store.SetDown(true)
	if err := service.Verify(context.Background(), sign(t, own, "", session)); !errors.Is(err, endedsessions.ErrUnavailable) {
		t.Errorf("the record is away: %v; want ErrUnavailable", err)
	}
	store.SetDown(false)
	realmUp = false
	service.RealmKeys = NewJWKSCache(srv.URL, time.Minute)
	if err := service.Verify(context.Background(), sign(t, realm, "realm-kid", access)); !errors.Is(err, ErrKeysUnavailable) {
		t.Errorf("the realm is away: %v; want ErrKeysUnavailable", err)
	}
	if err := service.Verify(context.Background(), sign(t, own, "", session)); err != nil {
		t.Errorf("the realm is away, own session: %v", err)
	}
}

func TestADocumentWithoutAKeyIsNoCheck(t *testing.T) {
	for _, raw := range []string{"", "{", "{}", `{"issuer":"https://console.site.example"}`, `{"key":{"n":"!","e":"AQAB"}}`} {
		if _, err := NewVerifier([]byte(raw), nil); err == nil {
			t.Errorf("%q was taken for a session check", raw)
		}
	}
}
