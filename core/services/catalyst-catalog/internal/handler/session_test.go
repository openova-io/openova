package handler

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"github.com/openova-io/openova/core/services/catalyst-catalog/internal/auth"
	"github.com/openova-io/openova/core/services/shared/endedsessions"
	"github.com/openova-io/openova/core/services/shared/endedsessions/endedsessionstest"
	"github.com/openova-io/openova/core/services/shared/sessions"
)

const (
	testIssuer      = "https://console.site.example"
	testRealmIssuer = "https://auth.site.example/realms/sovereign"
	testClient      = "catalyst-ui"
)

// ownKey is the control-plane API's key in these tests.
var ownKey = mustKey()

func mustKey() *rsa.PrivateKey {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		panic(err)
	}
	return key
}

// writeDocument mounts what the control-plane API publishes: its own check.
func writeDocument(t *testing.T, file, realmKeysURL string) {
	t.Helper()
	api := sessions.Verifier{
		Key: &ownKey.PublicKey, KeyID: "own-kid", Issuer: testIssuer,
		RealmKeys: sessions.NewJWKSCache(realmKeysURL, time.Minute), RealmIssuers: []string{testRealmIssuer}, RealmClient: testClient,
	}
	raw, err := json.Marshal(api.Document())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, raw, 0o600); err != nil {
		t.Fatal(err)
	}
}

func newSessionCheck(t *testing.T) *auth.SessionCheck {
	t.Helper()
	file := filepath.Join(t.TempDir(), "session-check.json")
	writeDocument(t, file, "http://127.0.0.1:1/certs")
	return auth.NewSessionCheck(file, endedsessions.New(endedsessionstest.NewMemory()))
}

// TestAnAgentIsAskedForItsPersonAtEveryRequest: the same agent token is good
// until the person's role is taken away, and refused at the next request.
func TestAnAgentIsAskedForItsPersonAtEveryRequest(t *testing.T) {
	fake := newFakeGitea()
	fake.AddFile("acme", "shared-blueprints", "bp-acme/blueprint.yaml", blueprintYAML("bp-acme", "1.0.0", "ACME"))
	h, done := newTestHandler(t, fake, false)
	defer done()
	var log strings.Builder
	h.Logger = slog.New(slog.NewTextHandler(&log, nil))

	status, body, asked, bearer := http.StatusOK, `{"stands":true}`, 0, ""
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != auth.StandingPath {
			t.Errorf("asked %s %s", r.Method, r.URL.Path)
		}
		asked, bearer = asked+1, r.Header.Get("Authorization")
		w.Header().Set("Location", "/elsewhere")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	defer api.Close()
	agent := map[string]interface{}{"typ": "agent", "aud": []string{"catalyst-api"}, "org": "acme", "jti": "token-0001"}
	alone := signJWT(t, ownKey, "own-kid", agent)
	agent["acting_person"] = map[string]string{"email": "ana@acme.example", "tier": "admin"}
	forPerson := signJWT(t, ownKey, "own-kid", agent)
	call := func(what, token string, code int) {
		t.Helper()
		for _, route := range []string{"?org=acme", "/bp-acme", "/bp-acme/versions", "/bp-acme/versions/1.0.0"} {
			if got, answer := doRequest(t, h, http.MethodGet, "/api/v1/catalog"+route, token); got != code {
				t.Errorf("%s, %s: %d %s; want %d", what, route, got, answer, code)
			}
		}
	}

	call("nobody to ask", forPerson, http.StatusServiceUnavailable)
	h.Sessions.Standing = auth.URLStanding(api.Client(), api.URL+"/")
	call("the person has the role", forPerson, http.StatusOK)
	if asked != 4 || bearer != "Bearer "+forPerson {
		t.Errorf("asked %d times with the token itself = %v; want once at each of 4 requests", asked, bearer == "Bearer "+forPerson)
	}
	log.Reset()
	status, body = http.StatusForbidden, `{"error":"acting-person-not-admin"}`
	call("the role was taken away", forPerson, http.StatusForbidden)
	if n := strings.Count(log.String(), "tokenId=token-0001"); n != 4 || strings.Contains(log.String(), forPerson) {
		t.Errorf("4 refusals left %d lines with the token's identifier:\n%s", n, log.String())
	}
	for what, answer := range map[string]struct {
		status int
		body   string
	}{
		"the role cannot be read":   {http.StatusServiceUnavailable, `{"error":"organization-read-failed"}`},
		"a redirect":                {http.StatusFound, `{"stands":true}`},
		"200 without a word":        {http.StatusOK, `{}`},
		"an API without this route": {http.StatusNotFound, ``},
	} {
		status, body = answer.status, answer.body
		call(what, forPerson, http.StatusServiceUnavailable)
	}
	asked = 0
	call("an agent without a person", alone, http.StatusOK)
	if asked != 0 {
		t.Errorf("a token without a person was asked about %d times", asked)
	}
	api.Close()
	call("nobody answers", forPerson, http.StatusServiceUnavailable)
}

// makeJWT is a session of the control-plane API with claims on top.
func makeJWT(t *testing.T, claims map[string]interface{}) string {
	t.Helper()
	return signJWT(t, ownKey, "", claims)
}

func signJWT(t *testing.T, key *rsa.PrivateKey, kid string, claims map[string]interface{}) string {
	t.Helper()
	now := time.Now()
	all := jwt.MapClaims{"iss": testIssuer, "typ": sessions.TypSession, "jti": "j", "iat": now.Unix(), "exp": now.Add(time.Hour).Unix()}
	maps.Copy(all, claims)
	token := jwt.NewWithClaims(jwt.SigningMethodRS256, all)
	if kid != "" {
		token.Header["kid"] = kid
	}
	raw, err := token.SignedString(key)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// Every route asks the check of the control-plane API: what the API takes for
// a session is one here, and nothing else is.
func TestASessionIsWhatTheControlPlaneAPITakesForOne(t *testing.T) {
	realmKey, otherKey := mustKey(), mustKey()
	realmUp := true
	realm := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if !realmUp {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		key := sessions.Verifier{Key: &realmKey.PublicKey, KeyID: "realm-kid"}.Document().Key
		_ = json.NewEncoder(w).Encode(map[string]any{"keys": []*sessions.JWK{key}})
	}))
	defer realm.Close()

	fake := newFakeGitea()
	fake.AddFile("acme", "shared-blueprints", "bp-acme/blueprint.yaml", blueprintYAML("bp-acme", "1.0.0", "ACME"))
	h, done := newTestHandler(t, fake, false)
	defer done()
	store := endedsessionstest.NewMemory()
	record := endedsessions.New(store)
	file := filepath.Join(t.TempDir(), "session-check.json")
	h.Sessions = auth.NewSessionCheck(file, record)

	groups := []string{"/acme/admins"}
	session := makeJWT(t, map[string]interface{}{"groups": groups})
	access := map[string]interface{}{"iss": testRealmIssuer, "typ": "Bearer", "azp": testClient, "groups": groups}
	want := func(what, token string, code int) {
		t.Helper()
		for _, route := range []string{"?org=acme", "/bp-acme", "/bp-acme/versions", "/bp-acme/versions/1.0.0"} {
			if got, body := doRequest(t, h, http.MethodGet, "/api/v1/catalog"+route, token); got != code {
				t.Errorf("%s, %s: %d %s; want %d", what, route, got, body, code)
			}
		}
	}

	want("before the API has published its check", session, http.StatusServiceUnavailable)
	writeDocument(t, file, realm.URL)
	want("a session", session, http.StatusOK)
	want("an agent token", signJWT(t, ownKey, "own-kid", map[string]interface{}{"typ": "agent", "aud": []string{"catalyst-api"}, "org": "acme"}), http.StatusOK)
	want("a realm access token", signJWT(t, realmKey, "realm-kid", access), http.StatusOK)

	want("the key of nobody", signJWT(t, otherKey, "", map[string]interface{}{"groups": groups}), http.StatusUnauthorized)
	want("another issuer", makeJWT(t, map[string]interface{}{"groups": groups, "iss": "https://console.other.example"}), http.StatusUnauthorized)
	want("another kind", makeJWT(t, map[string]interface{}{"groups": groups, "typ": "ID"}), http.StatusUnauthorized)
	want("an agent token for another service", makeJWT(t, map[string]interface{}{"typ": "agent", "aud": "model-gateway", "org": "acme"}), http.StatusUnauthorized)
	want("expired", makeJWT(t, map[string]interface{}{"groups": groups, "exp": time.Now().Add(-time.Minute).Unix()}), http.StatusUnauthorized)
	access["azp"] = "grafana"
	want("a realm token of another client", signJWT(t, realmKey, "realm-kid", access), http.StatusUnauthorized)

	ended := makeJWT(t, map[string]interface{}{"groups": groups, "jti": "ended"})
	want("before the sign-out", ended, http.StatusOK)
	stamp, err := sessions.ReadStamp(ended)
	if err != nil {
		t.Fatal(err)
	}
	if err := record.End(context.Background(), stamp.EndedSession(ended)); err != nil {
		t.Fatal(err)
	}
	want("after the sign-out", ended, http.StatusUnauthorized)
	want("another session after the sign-out", session, http.StatusOK)

	store.SetDown(true)
	want("the record of ended sessions is away", session, http.StatusServiceUnavailable)
	store.SetDown(false)
	want("the record is back", session, http.StatusOK)

	realmUp = false
	h.Sessions = auth.NewSessionCheck(file, record)
	access["azp"] = testClient
	want("the realm's key set is away", signJWT(t, realmKey, "realm-kid", access), http.StatusServiceUnavailable)
	h.Sessions = auth.NewSessionCheck(file, nil)
	want("no record is configured", session, http.StatusServiceUnavailable)
	h.Sessions = nil
	want("no check", session, http.StatusServiceUnavailable)
	if code, _ := doRequest(t, h, http.MethodGet, "/healthz", ""); code != http.StatusOK {
		t.Errorf("healthz without a check = %d; want 200", code)
	}
}

// Reading without a session shows no Organization's private entries.
func TestAnonymousReadsShowNoOrganization(t *testing.T) {
	fake := newFakeGitea()
	fake.AddFile("acme", "shared-blueprints", "bp-acme/blueprint.yaml", blueprintYAML("bp-acme", "1.0.0", "ACME"))
	h, done := newTestHandler(t, fake, true)
	defer done()
	if code, body := doRequest(t, h, http.MethodGet, "/api/v1/catalog?org=acme", ""); code != http.StatusForbidden {
		t.Errorf("anonymous ?org=acme = %d %s; want 403", code, body)
	}
}
