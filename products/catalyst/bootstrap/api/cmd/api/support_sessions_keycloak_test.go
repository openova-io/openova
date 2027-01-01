package main

import (
	"bytes"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"github.com/openova-io/openova/core/services/shared/endedsessions"
	"github.com/openova-io/openova/core/services/shared/endedsessions/endedsessionstest"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/auth"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/store/supportsessions"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/userstanding"
)

// TestIntegrationARemovedAdministratorLeavesNoSupportSession removes
// administrators at a real Keycloak and reads there what is left of the
// support sessions they opened. The realm and the service account's roles are
// those of the Sovereign realm the keycloak chart imports.
//
// KEYCLOAK_IT_URL names the Keycloak and KEYCLOAK_IT_CLIENT_ID and
// KEYCLOAK_IT_CLIENT_SECRET an administrator client of its master realm. The
// test fails when KEYCLOAK_IT_REQUIRED is set and no Keycloak is named: the job
// of test-bootstrap-api.yaml, which starts one, sets it. Elsewhere it skips.
func TestIntegrationARemovedAdministratorLeavesNoSupportSession(t *testing.T) {
	addr := os.Getenv("KEYCLOAK_IT_URL")
	if addr == "" {
		if os.Getenv("KEYCLOAK_IT_REQUIRED") != "" {
			t.Fatal("KEYCLOAK_IT_REQUIRED is set and KEYCLOAK_IT_URL is not: the test against the pinned Keycloak must run")
		}
		t.Skip("KEYCLOAK_IT_URL is unset: no Keycloak to run the test against")
	}
	k := &liveRealm{t: t, addr: addr, realm: fmt.Sprintf("it-%d", time.Now().UnixNano()), secret: "it-" + rand.Text()}
	k.create("deleted", "disabled", "without-role", "without-grant", "staying")

	t.Setenv("CATALYST_KC_ADDR", addr)
	t.Setenv("CATALYST_KC_REALM", k.realm)
	t.Setenv("CATALYST_KC_SA_CLIENT_ID", "catalyst-api-server")
	t.Setenv("SOVEREIGN_FQDN", "site.example")
	writeServerSecret(t, k.secret)

	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	dir := registerFolder(t)
	start := func() *auth.Standing {
		return auth.NewStanding(userstanding.FromEnvironment().Refusal, endSupportSessions, realmUsers{}, supportsessions.Directory(dir))
	}
	standing := start()
	record := endedsessions.New(endedsessionstest.NewMemory())
	request := func(admin string) error {
		now := time.Now()
		raw, err := jwt.NewWithClaims(jwt.SigningMethodRS256, jwt.MapClaims{"iss": "https://console.site.example", "typ": "session",
			"tier": "owner", "email": supportOf(admin), "keycloak_uid": k.userID(supportOf(admin)), "support_session": true,
			"initiated_by": admin + "@site.example", "jti": "jti-" + admin, "iat": now.Unix(),
			"exp": now.Add(endedsessions.Lifetime).Unix()}).SignedString(key)
		if err != nil {
			t.Fatal(err)
		}
		return auth.CheckStanding(t.Context(), standing, record, raw)
	}

	for _, admin := range []string{"deleted", "disabled", "without-role", "without-grant", "staying"} {
		k.signIn(supportOf(admin))
		if err := request(admin); err != nil {
			t.Fatalf("%s, before the removal: %v", admin, err)
		}
		if n := k.sessions(supportOf(admin)); n != 1 {
			t.Fatalf("%s, before the removal: %d sessions at Keycloak; want 1", admin, n)
		}
	}

	k.admin(http.MethodDelete, "/users/"+k.userID("deleted@site.example"), nil, nil)
	k.admin(http.MethodPut, "/users/"+k.userID("disabled@site.example"), map[string]any{"enabled": false}, nil)
	var groups []struct{ ID string }
	id := k.userID("without-role@site.example")
	k.admin(http.MethodGet, "/users/"+id+"/groups", nil, &groups)
	if len(groups) != 1 {
		t.Fatalf("%d groups; want 1", len(groups))
	}
	k.admin(http.MethodDelete, "/users/"+id+"/groups/"+groups[0].ID, nil, nil)

	// A grant of the members list names the user by id. The user keeps the group,
	// so only the register ends these support sessions.
	settle, err := standing.EndPerson(t.Context(), record, k.userID("without-grant@site.example"))
	if err != nil {
		t.Fatal(err)
	}
	settle(t.Context(), true)

	// No request comes with these support sessions any more: their browsers may
	// use other applications only. Another person works on in the console.
	deadline := time.Now().Add(90 * time.Second)
	for _, admin := range []string{"deleted", "disabled", "without-role", "without-grant"} {
		n := k.sessions(supportOf(admin))
		for ; n > 0 && time.Now().Before(deadline); n = k.sessions(supportOf(admin)) {
			if err := request("staying"); err != nil {
				t.Fatalf("the session of an administrator who stays: %v", err)
			}
			time.Sleep(time.Second)
		}
		if n != 0 {
			t.Errorf("%s: %d sessions of the support user left at Keycloak; want none", admin, n)
		}
	}
	for time.Now().Before(deadline) && request("deleted") == nil {
		time.Sleep(time.Second)
	}
	for _, admin := range []string{"deleted", "disabled", "without-role", "without-grant"} {
		if err := request(admin); !errors.Is(err, auth.ErrNoStanding) {
			t.Errorf("%s: the console session: %v; want ErrNoStanding", admin, err)
		}
		if n := k.sessions(supportOf(admin)); n != 0 {
			t.Errorf("%s: %d sessions left after the refusal; want none", admin, n)
		}
	}
	if err := request("staying"); err != nil {
		t.Errorf("the session of an administrator who stays: %v", err)
	}
	standing, record = start(), endedsessions.New(endedsessionstest.NewMemory())
	for _, admin := range []string{"deleted", "disabled", "without-role", "without-grant"} {
		if err := request(admin); !errors.Is(err, auth.ErrNoStanding) {
			t.Errorf("%s, after a start: %v; want ErrNoStanding", admin, err)
		}
	}
	if err := request("staying"); err != nil {
		t.Errorf("an administrator who stays, after a start: %v", err)
	}
	if n := k.sessions(supportOf("staying")); n != 1 {
		t.Errorf("the support user of an administrator who stays has %d sessions; want 1", n)
	}
}

func supportOf(admin string) string { return "support+" + admin + "@org.example" }

// liveRealm is one throwaway realm of a real Keycloak.
type liveRealm struct {
	t                   *testing.T
	addr, realm, secret string
}

// create makes the realm: each administrator is in the group that gives the
// console admin, and so is the support user of each.
func (k *liveRealm) create(admins ...string) {
	users := []map[string]any{{"username": "service-account-catalyst-api-server", "enabled": true, "serviceAccountClientId": "catalyst-api-server",
		"clientRoles": map[string]any{"realm-management": []string{"impersonation", "manage-users", "view-users", "query-users",
			"manage-realm", "view-realm", "view-clients", "manage-clients"}}}}
	for _, admin := range admins {
		for _, email := range []string{admin + "@site.example", supportOf(admin)} {
			users = append(users, map[string]any{"username": email, "email": email, "emailVerified": true, "enabled": true,
				"firstName": "It", "lastName": "Test", "groups": []string{"/sovereign-admins"},
				"credentials": []map[string]any{{"type": "password", "value": k.secret, "temporary": false}}})
		}
	}
	k.t.Cleanup(func() { k.call(http.MethodDelete, "/admin/realms/"+k.realm, nil, nil) })
	k.call(http.MethodPost, "/admin/realms", map[string]any{"realm": k.realm, "enabled": true, "groups": []map[string]any{{"name": "sovereign-admins"}},
		"clients": []map[string]any{
			{"clientId": "catalyst-api-server", "secret": k.secret, "serviceAccountsEnabled": true, "standardFlowEnabled": false},
			{"clientId": "another-application", "publicClient": true, "directAccessGrantsEnabled": true},
		}, "users": users}, nil)
}

// signIn opens a session at Keycloak, as another application does.
func (k *liveRealm) signIn(email string) {
	k.t.Helper()
	k.token(k.realm, url.Values{"grant_type": {"password"}, "client_id": {"another-application"}, "username": {email}, "password": {k.secret}})
}

func (k *liveRealm) sessions(email string) int {
	k.t.Helper()
	var found []json.RawMessage
	k.admin(http.MethodGet, "/users/"+k.userID(email)+"/sessions", nil, &found)
	return len(found)
}

func (k *liveRealm) userID(email string) string {
	k.t.Helper()
	var found []struct{ ID string }
	k.admin(http.MethodGet, "/users?exact=true&email="+url.QueryEscape(email), nil, &found)
	if len(found) != 1 {
		k.t.Fatalf("%d users with the address %s; want 1", len(found), email)
	}
	return found[0].ID
}

func (k *liveRealm) admin(method, path string, in, out any) {
	k.t.Helper()
	k.call(method, "/admin/realms/"+k.realm+path, in, out)
}

func (k *liveRealm) call(method, path string, in, out any) {
	k.t.Helper()
	body, err := json.Marshal(in)
	if err != nil {
		k.t.Fatal(err)
	}
	req, err := http.NewRequest(method, k.addr+path, bytes.NewReader(body))
	if err != nil {
		k.t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+k.token("master", url.Values{"grant_type": {"client_credentials"},
		"client_id": {os.Getenv("KEYCLOAK_IT_CLIENT_ID")}, "client_secret": {os.Getenv("KEYCLOAK_IT_CLIENT_SECRET")}}))
	k.do(req, out)
}

func (k *liveRealm) token(realm string, form url.Values) string {
	k.t.Helper()
	req, err := http.NewRequest(http.MethodPost, k.addr+"/realms/"+realm+"/protocol/openid-connect/token", bytes.NewBufferString(form.Encode()))
	if err != nil {
		k.t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	var got struct {
		AccessToken string `json:"access_token"`
	}
	k.do(req, &got)
	return got.AccessToken
}

func (k *liveRealm) do(req *http.Request, out any) {
	k.t.Helper()
	resp, err := (&http.Client{Timeout: 30 * time.Second}).Do(req)
	if err != nil {
		k.t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil || resp.StatusCode/100 != 2 {
		k.t.Fatalf("%s %s: %d %s %v", req.Method, req.URL.Path, resp.StatusCode, body, err)
	}
	if out != nil {
		if err := json.Unmarshal(body, out); err != nil {
			k.t.Fatalf("%s %s: %v", req.Method, req.URL.Path, err)
		}
	}
}
