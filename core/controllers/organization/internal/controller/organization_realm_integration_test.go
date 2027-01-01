package controller

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

// itRealm makes a realm with nothing but Keycloak's defaults, gone when the
// test ends.
func itRealm(ctx context.Context, t *testing.T, k *LiveKeycloak, realm string) {
	t.Helper()
	tok, err := k.serviceAccountToken(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := k.adminDo(ctx, tok, http.MethodPost, "", map[string]any{"realm": realm, "enabled": true}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		tok, err := k.serviceAccountToken(context.Background())
		if err != nil {
			t.Errorf("remove realm %s: %v", realm, err)
			return
		}
		_, err = k.adminDo(context.Background(), tok, http.MethodDelete, url.PathEscape(realm), nil)
		if err != nil && !hasStatus(err, http.StatusNotFound) {
			t.Errorf("remove realm %s: %v", realm, err)
		}
	})
}

// memorySecrets is a RegistrarSecrets that also counts its writes.
type memorySecrets struct {
	secret  map[string]string
	version map[string]string
	puts    int
}

func newMemorySecrets() *memorySecrets {
	return &memorySecrets{secret: map[string]string{}, version: map[string]string{}}
}

func (m *memorySecrets) Version(_ context.Context, _, slug string) (string, error) {
	return m.version[slug], nil
}

func (m *memorySecrets) Put(_ context.Context, _, slug, _, secret string) (string, error) {
	m.puts++
	m.secret[slug], m.version[slug] = secret, fmt.Sprint(m.puts)
	return m.version[slug], nil
}

func (m *memorySecrets) Delete(_ context.Context, _, slug string) error {
	delete(m.secret, slug)
	delete(m.version, slug)
	return nil
}

// orgRealmIT is a Sovereign's Keycloak: the Sovereign's realm with the
// controller's client of today, and realm master with the client that may
// create realms and nothing else.
type orgRealmIT struct {
	t         *testing.T
	ctx       context.Context
	addr      string
	admin     *LiveKeycloak
	sovereign string
	secrets   *memorySecrets
	realms    *LiveOrganizationRealms
	// signInRealm holds the sign-in form a person ends at.
	signInRealm string
	// mailed waits for the link of the last mail Keycloak sent.
	mailed func() string
}

// orgRealmSetup is what a test gives instead of the plain Keycloak. The zero
// value is a Sovereign's realm with Keycloak's defaults.
type orgRealmSetup struct {
	sovereign    string         // a Sovereign's realm that is there already
	masterClient map[string]any // the representation of the client that may create realms
	limit        time.Duration
}

func newOrgRealmIT(t *testing.T) *orgRealmIT {
	t.Helper()
	return newOrgRealmITOf(t, orgRealmSetup{})
}

func newOrgRealmITOf(t *testing.T, setup orgRealmSetup) *orgRealmIT {
	t.Helper()
	addr := os.Getenv("KEYCLOAK_IT_URL")
	if addr == "" {
		if os.Getenv("KEYCLOAK_IT_REQUIRED") != "" {
			t.Fatal("KEYCLOAK_IT_REQUIRED is set and KEYCLOAK_IT_URL is not: the integration test against the pinned Keycloak must run")
		}
		t.Skip("KEYCLOAK_IT_URL is unset: no Keycloak to run the integration test against")
	}
	if setup.limit == 0 {
		setup.limit = 4 * time.Minute
	}
	ctx, cancel := context.WithTimeout(context.Background(), setup.limit)
	t.Cleanup(cancel)
	stamp := fmt.Sprint(time.Now().UnixNano())
	e := &orgRealmIT{
		t: t, ctx: ctx, addr: strings.TrimRight(addr, "/"),
		admin:     NewLiveKeycloak(addr, "master", os.Getenv("KEYCLOAK_IT_CLIENT_ID"), os.Getenv("KEYCLOAK_IT_CLIENT_SECRET")),
		sovereign: "sov-" + stamp,
		secrets:   newMemorySecrets(),
	}
	if setup.sovereign != "" {
		e.sovereign = setup.sovereign
	}
	e.signInRealm = e.sovereign
	if setup.sovereign == "" {
		itRealm(ctx, t, e.admin, e.sovereign)
	}

	const sovereignClient, sovereignSecret = "sovereign-api", "sovereign-api-test"
	e.serviceClient(e.sovereign, sovereignClient, sovereignSecret)
	e.grantClientRoles(e.sovereign, sovereignClient, "realm-management", "manage-users", "view-users", "query-users", "view-clients", "manage-clients", "view-realm", "manage-realm")

	masterClient, masterSecret := "organization-realms-"+stamp, "organization-realms-test"
	if setup.masterClient == nil {
		// As the Keycloak chart makes it: with a token that does not name every
		// realm the client administers (TestIntegrationManyOrganizations).
		setup.masterClient = serviceClientOf("", "")
		setup.masterClient["attributes"] = map[string]any{"client.use.lightweight.access.token.enabled": "true"}
	}
	setup.masterClient["clientId"], setup.masterClient["secret"] = masterClient, masterSecret
	e.in("master").raw(http.MethodPost, "clients", setup.masterClient)
	master := e.in("master")
	id := master.id("clients?clientId=" + masterClient)
	t.Cleanup(func() {
		tok, err := e.admin.serviceAccountToken(context.Background())
		if err == nil {
			_, _ = e.admin.adminDo(context.Background(), tok, http.MethodDelete, "master/clients/"+id, nil)
		}
	})
	var role map[string]any
	master.get("roles/create-realm", &role)
	master.raw(http.MethodPost, "users/"+e.accountOf("master", masterClient)+"/role-mappings/realm", []any{role})

	secretFile := filepath.Join(t.TempDir(), "secret")
	if err := os.WriteFile(secretFile, []byte(masterSecret+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	e.realms = NewLiveOrganizationRealms(NewLiveKeycloak(addr, e.sovereign, sovereignClient, sovereignSecret), masterClient, secretFile, e.addr, e.secrets, "", nil)
	return e
}

func (e *orgRealmIT) in(realm string) itAdmin {
	return itAdmin{t: e.t, k: e.admin, ctx: e.ctx, realm: realm}
}

func (e *orgRealmIT) serviceClient(realm, id, secret string) {
	e.in(realm).raw(http.MethodPost, "clients", serviceClientOf(id, secret))
}

func serviceClientOf(id, secret string) map[string]any {
	return map[string]any{
		"clientId": id, "secret": secret, "publicClient": false,
		"serviceAccountsEnabled": true, "standardFlowEnabled": false,
	}
}

func (e *orgRealmIT) accountOf(realm, clientID string) string {
	a := e.in(realm)
	var account kcUser
	a.get("clients/"+a.id("clients?clientId="+clientID)+"/service-account-user", &account)
	return account.ID
}

func (e *orgRealmIT) grantClientRoles(realm, clientID, holder string, names ...string) {
	a := e.in(realm)
	holderID := a.id("clients?clientId=" + holder)
	roles := make([]any, 0, len(names))
	for _, name := range names {
		var role map[string]any
		a.get("clients/"+holderID+"/roles/"+name, &role)
		roles = append(roles, role)
	}
	a.raw(http.MethodPost, "users/"+e.accountOf(realm, clientID)+"/role-mappings/clients/"+holderID, roles)
}

// person makes an account with a password in the Sovereign's realm.
func (e *orgRealmIT) person(email, password string) {
	e.personIn(e.sovereign, email, password)
}

func (e *orgRealmIT) personIn(realm, email, password string) {
	e.in(realm).raw(http.MethodPost, "users", map[string]any{
		"username": email, "email": email, "emailVerified": true, "enabled": true,
		"firstName": "Example", "lastName": "Person",
		"credentials": []any{map[string]any{"type": "password", "value": password, "temporary": false}},
	})
}

func (e *orgRealmIT) ensure(want OrganizationRealm) {
	e.t.Helper()
	name, err := e.realms.EnsureRealm(e.ctx, want)
	if err != nil {
		e.t.Fatalf("EnsureRealm: %v", err)
	}
	if name != want.Slug {
		e.t.Fatalf("EnsureRealm returned realm %q, want %q", name, want.Slug)
	}
}

// settled holds that a pass over the realm finds nothing to write.
func (e *orgRealmIT) settled(want OrganizationRealm) {
	e.t.Helper()
	puts := e.secrets.puts
	wrote, err := e.realms.pass(e.ctx, want)
	if err != nil {
		e.t.Fatalf("pass: %v", err)
	}
	if len(wrote) > 0 {
		e.t.Fatalf("a settled realm was written again: %v", wrote)
	}
	if e.secrets.puts != puts {
		e.t.Fatal("a settled realm's registrar secret was stored again")
	}
}

func (e *orgRealmIT) drop(slug string) {
	e.t.Cleanup(func() { _ = e.realms.DeleteRealm(context.Background(), slug) })
}

// groupsOf maps the address of each person in the realm's groups to the group.
func (e *orgRealmIT) groupsOf(realm string) map[string]string {
	e.t.Helper()
	a := e.in(realm)
	var groups []kcGroup
	a.get("groups", &groups)
	out := map[string]string{}
	for _, g := range groups {
		var users []kcUser
		a.get("groups/"+g.ID+"/members", &users)
		for _, u := range users {
			out[u.Email] += g.Name
		}
	}
	return out
}

const itCallback = "http://127.0.0.1:1/callback"

// loopbackJar sends a Secure cookie back over http, as a browser does to its own
// machine: Keycloak marks its cookies Secure there.
type loopbackJar struct{ http.CookieJar }

func (j loopbackJar) SetCookies(u *url.URL, cookies []*http.Cookie) {
	for _, c := range cookies {
		c.Secure = false
	}
	j.CookieJar.SetCookies(u, cookies)
}

var formAction = regexp.MustCompile(`<form[^>]*action="([^"]+)"`)

// signIn walks a browser from an application of the realm to the Sovereign's
// sign-in and back; forms are what the person sends on the pages after the
// sign-in form. It returns the claims of the person's token, or the page the
// walk ended on.
func (e *orgRealmIT) signIn(t *testing.T, realm, clientID, secret, email, password string, forms ...url.Values) (claims map[string]any, page string) {
	t.Helper()
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	browser := &http.Client{Jar: loopbackJar{jar}, CheckRedirect: func(r *http.Request, _ []*http.Request) error {
		if strings.HasPrefix(r.URL.String(), itCallback) {
			return http.ErrUseLastResponse
		}
		return nil
	}}
	do := func(method, u string, form url.Values) (*http.Response, string) {
		var body io.Reader
		if form != nil {
			body = strings.NewReader(form.Encode())
		}
		req, err := http.NewRequestWithContext(e.ctx, method, u, body)
		if err != nil {
			t.Fatal(err)
		}
		if form != nil {
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		}
		resp, err := browser.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		b, _ := io.ReadAll(resp.Body)
		return resp, string(b)
	}
	oidc := e.addr + "/realms/" + url.PathEscape(realm) + "/protocol/openid-connect"
	resp, body := do(http.MethodGet, oidc+"/auth?"+url.Values{
		"client_id": {clientID}, "redirect_uri": {itCallback}, "response_type": {"code"},
		"scope": {"openid email profile"}, "state": {"s"},
	}.Encode(), nil)
	if !strings.Contains(resp.Request.URL.Path, "/realms/"+e.signInRealm+"/") {
		t.Fatalf("the application's sign-in did not reach the Sovereign's: %d at %s", resp.StatusCode, resp.Request.URL.Path)
	}
	action := formAction.FindStringSubmatch(body)
	if action == nil {
		t.Fatalf("no sign-in form at %s (%d)", resp.Request.URL.Path, resp.StatusCode)
	}
	resp, body = do(http.MethodPost, html.UnescapeString(action[1]), url.Values{"username": {email}, "password": {password}})
	for _, form := range forms {
		if form == nil {
			resp, body = do(http.MethodGet, e.mailed(), nil)
			continue
		}
		next := formAction.FindStringSubmatch(body)
		if next == nil {
			t.Fatalf("no form for %v at %s (%d)", form, resp.Request.URL.Path, resp.StatusCode)
		}
		resp, body = do(http.MethodPost, html.UnescapeString(next[1]), form)
	}
	back, err := resp.Location()
	if err != nil {
		return nil, body
	}
	code := back.Query().Get("code")
	if code == "" {
		return nil, back.String()
	}
	resp, body = do(http.MethodPost, oidc+"/token", url.Values{
		"grant_type": {"authorization_code"}, "code": {code}, "redirect_uri": {itCallback},
		"client_id": {clientID}, "client_secret": {secret},
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("token: %d %s", resp.StatusCode, body)
	}
	var token struct {
		IDToken string `json:"id_token"`
	}
	if err := json.Unmarshal([]byte(body), &token); err != nil {
		t.Fatal(err)
	}
	parts := strings.Split(token.IDToken, ".")
	if len(parts) != 3 {
		t.Fatal("the answer holds no identity token")
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(payload, &claims); err != nil {
		t.Fatal(err)
	}
	return claims, ""
}

// blog is an application with a sign-in of its own, as the SSO bridge registers
// one in the realm slug.
func (e *orgRealmIT) blog(t *testing.T, slug string) {
	t.Helper()
	app := map[string]any{
		"clientId": "blog", "secret": "blog-test", "publicClient": false,
		"redirectUris": []string{itCallback}, "defaultClientScopes": []string{"web-origins", "profile", "email", "groups", "org"},
		"optionalClientScopes": []string{"roles"},
	}
	if code, body := e.registrarCall(slug, http.MethodPost, slug+"/clients", app); code != http.StatusCreated {
		t.Fatalf("the registrar could not register an application: %d %s", code, body)
	}
}

// signsIn tells whether the person reaches the application of the realm slug,
// and with which groups.
func (e *orgRealmIT) signsIn(t *testing.T, slug, email, password string) (groups any, in bool) {
	t.Helper()
	claims, _ := e.signIn(t, slug, "blog", "blog-test", email, password)
	return claims["groups"], claims != nil
}

// registrarCall sends one request to the Admin API with the token the SSO
// bridge would mint from the stored secret of the realm slug.
func (e *orgRealmIT) registrarCall(slug, method, path string, in any) (int, []byte) {
	e.t.Helper()
	k := NewLiveKeycloak(e.addr, slug, registrarClientID, e.secrets.secret[slug])
	tok, err := k.serviceAccountToken(e.ctx)
	if err != nil {
		e.t.Fatalf("the stored registrar secret does not sign in: %v", err)
	}
	return itCall(e.ctx, e.t, method, e.addr+"/admin/realms/"+path, tok, in)
}

// TestIntegrationOrganizationRealm holds, against the pinned Keycloak, that a
// member of an Organization signs in to an application registered in the
// Organization's realm with the account of the Sovereign, and that nobody else
// does; and that the realm is made, corrected and removed whole by an account
// that may create realms and nothing else.
func TestIntegrationOrganizationRealm(t *testing.T) {
	e := newOrgRealmIT(t)
	const slug, other = "it-acme", "it-globex"
	e.drop(slug)
	e.drop(other)
	const password = "Example-Pass-1"
	for _, email := range []string{"owner@acme.example", "dev@acme.example", "stranger@elsewhere.example"} {
		e.person(email, password)
	}
	want := OrganizationRealm{Slug: slug, DisplayName: "Acme", Members: []RealmMember{
		{Email: "owner@acme.example", Group: realmGroupAdmins},
		{Email: "dev@acme.example", Group: realmGroupOps},
	}}
	e.ensure(want)
	e.settled(want)
	a := e.in(slug)

	// The bridge registers the application with the stored secret.
	e.blog(t, slug)

	t.Run("a member signs in", func(t *testing.T) {
		for email, group := range map[string]string{"owner@acme.example": realmGroupAdmins, "dev@acme.example": realmGroupOps} {
			// The second time the account is linked already.
			for range 2 {
				claims, page := e.signIn(t, slug, "blog", "blog-test", email, password)
				if claims == nil {
					t.Fatalf("%s was not signed in: %.1500s", email, page)
				}
				if claims["email"] != email || claims["org_slug"] != slug || fmt.Sprint(claims["groups"]) != "["+group+"]" {
					t.Errorf("%s: email %v, org_slug %v, groups %v", email, claims["email"], claims["org_slug"], claims["groups"])
				}
			}
		}
	})
	t.Run("a person of the Sovereign who is no member does not", func(t *testing.T) {
		if claims, _ := e.signIn(t, slug, "blog", "blog-test", "stranger@elsewhere.example", password); claims != nil {
			t.Fatalf("a stranger was signed in: %v", claims["email"])
		}
		if got := string(a.raw(http.MethodGet, "users?email=stranger@elsewhere.example", nil)); got != "[]" {
			t.Errorf("the refused sign-in left an account: %s", got)
		}
	})
	t.Run("a sign-in and an application are no drift", func(*testing.T) { e.settled(want) })
	t.Run("a sign-out at the Sovereign ends the sessions here", func(t *testing.T) {
		sessions := func(email string) (n int) {
			var list []map[string]any
			a.get("users/"+e.account(t, slug, email).ID+"/sessions", &list)
			return len(list)
		}
		if sessions("owner@acme.example") == 0 || sessions("dev@acme.example") == 0 {
			t.Fatal("the sign-ins above left no session")
		}
		s := e.in(e.sovereign)
		s.raw(http.MethodPost, "users/"+s.id("users?exact=true&email=dev@acme.example")+"/logout", nil)
		if n := sessions("dev@acme.example"); n != 0 {
			t.Errorf("the person signed out at the Sovereign and holds %d sessions in the Organization's realm", n)
		}
		if sessions("owner@acme.example") == 0 {
			t.Error("another person was signed out")
		}
	})

	otherMembers := []RealmMember{{Email: itOwner, Group: realmGroupAdmins}}
	t.Run("the registrar reaches its own realm's clients only", func(t *testing.T) {
		second := OrganizationRealm{Slug: other, Members: otherMembers}
		e.ensure(second)
		for _, c := range []struct{ method, path string }{
			{http.MethodGet, other + "/clients"},
			{http.MethodGet, e.sovereign + "/clients"},
			{http.MethodGet, "master/clients"},
			{http.MethodGet, slug + "/users"},
			{http.MethodDelete, slug},
		} {
			if code, _ := e.registrarCall(slug, c.method, c.path, nil); code != http.StatusForbidden {
				t.Errorf("%s %s answered %d, want 403", c.method, c.path, code)
			}
		}
		if code, _ := e.registrarCall(slug, http.MethodPost, slug+"/users", map[string]any{"username": "x"}); code != http.StatusForbidden {
			t.Errorf("the registrar may make users: %d", code)
		}
	})

	t.Run("what is changed by hand comes back", func(t *testing.T) {
		tests := map[string]func(){
			"settings": func() { a.raw(http.MethodPut, "", map[string]any{"registrationAllowed": true}) },
			"identity provider": func() {
				a.raw(http.MethodDelete, "identity-provider/instances/"+brokerAlias, nil)
			},
			"groups": func() {
				var groups []kcGroup
				a.get("groups?search="+realmGroupViewers, &groups)
				a.raw(http.MethodDelete, "groups/"+groups[0].ID, nil)
			},
			"client scopes": func() {
				var scopes []map[string]any
				a.get("client-scopes", &scopes)
				a.raw(http.MethodDelete, "client-scopes/"+text(byName(scopes, "org")["id"]), nil)
			},
			"sign-in flow": func() { a.raw(http.MethodPut, "", map[string]any{"browserFlow": "browser"}) },
			"broker client": func() {
				s := e.in(e.sovereign)
				s.raw(http.MethodDelete, "clients/"+s.id("clients?clientId="+slug+"-broker"), nil)
			},
			"registrar client": func() {
				a.raw(http.MethodDelete, "clients/"+a.id("clients?clientId="+registrarClientID), nil)
			},
			"registrar secret": func() {
				a.raw(http.MethodPost, "clients/"+a.id("clients?clientId="+registrarClientID)+"/client-secret", nil)
			},
			"registrar roles": func() {
				e.grantClientRoles(slug, registrarClientID, "realm-management", "manage-users")
			},
			"stored registrar secret":        func() { delete(e.secrets.version, slug) },
			"address editable by its holder": func() { setEmailEditors(a, "admin", "user") },
			"marked account that is not on the roster": func() {
				e.personIn(slug, "stranger@evil.example", password)
				a.edit("users/"+e.account(t, slug, "stranger@evil.example").ID, func(user map[string]any) {
					user["attributes"] = map[string]any{organizationAttribute: []string{slug}}
				})
			},
			"customer in a member group": func() {
				e.personIn(slug, "customer@evil.example", password)
				e.joinsGroup(slug, e.account(t, slug, "customer@evil.example").ID, realmGroupOps)
			},
			"account whose address is not verified": func() {
				a.raw(http.MethodPut, "users/"+a.id("users?exact=true&email=dev@acme.example"), map[string]any{"emailVerified": false})
			},
			"account in no group": func() {
				var groups []kcGroup
				a.get("groups?search="+realmGroupOps, &groups)
				a.raw(http.MethodDelete, "users/"+a.id("users?exact=true&email=dev@acme.example")+"/groups/"+groups[0].ID, nil)
			},
		}
		for name, change := range tests {
			change()
			wrote, err := e.realms.pass(e.ctx, want)
			if err != nil {
				t.Errorf("%s: %v", name, err)
				continue
			}
			if len(wrote) == 0 {
				t.Errorf("%s: the change was not seen", name)
			}
			e.ensure(want)
			e.settled(want)
		}
		if code, body := e.registrarCall(slug, http.MethodGet, slug+"/clients?clientId=blog", nil); code != http.StatusOK || !strings.Contains(string(body), `"blog"`) {
			t.Errorf("the application's client is not there after the corrections: %d", code)
		}
		if code, _ := e.registrarCall(slug, http.MethodGet, slug+"/users", nil); code != http.StatusForbidden {
			t.Errorf("the added role stayed: %d", code)
		}
	})
	if claims, page := e.signIn(t, slug, "blog", "blog-test", "owner@acme.example", password); claims == nil {
		t.Fatalf("no sign-in after the corrections: %.1500s", page)
	}

	t.Run("the roster decides who may sign in", func(t *testing.T) {
		want.Members = []RealmMember{{Email: "owner@acme.example", Group: realmGroupViewers}}
		e.ensure(want)
		if got := e.groupsOf(slug); len(got) != 1 || got["owner@acme.example"] != realmGroupViewers {
			t.Errorf("the realm's groups hold %v", got)
		}
		if claims, _ := e.signIn(t, slug, "blog", "blog-test", "dev@acme.example", password); claims != nil {
			t.Error("a person who left the Organization still signs in")
		}
		claims, page := e.signIn(t, slug, "blog", "blog-test", "owner@acme.example", password)
		if claims == nil {
			t.Fatalf("the owner no longer signs in: %.1500s", page)
		}
		if got := fmt.Sprint(claims["groups"]); got != "["+realmGroupViewers+"]" {
			t.Errorf("groups %s after the role changed", got)
		}
	})

	t.Run("what another administrator made is left alone", func(t *testing.T) {
		foreign := "it-foreign"
		itRealm(e.ctx, t, e.admin, foreign)
		if _, err := e.realms.EnsureRealm(e.ctx, OrganizationRealm{Slug: foreign}); !errors.Is(err, errRealmNotOurs) {
			t.Errorf("EnsureRealm over a foreign realm: %v", err)
		}
		if err := e.realms.DeleteRealm(e.ctx, foreign); !errors.Is(err, errRealmNotOurs) {
			t.Errorf("DeleteRealm of a foreign realm: %v", err)
		}
		e.in(foreign).raw(http.MethodGet, "", nil)

		const squatted = "it-squat"
		e.drop(squatted)
		e.serviceClient(e.sovereign, squatted+"-broker", "squat-test")
		if _, err := e.realms.EnsureRealm(e.ctx, OrganizationRealm{Slug: squatted}); err == nil || !strings.Contains(err.Error(), "not this Organization's") {
			t.Errorf("EnsureRealm over a foreign broker client: %v", err)
		}
		if err := e.realms.DeleteRealm(e.ctx, squatted); err != nil {
			t.Errorf("DeleteRealm beside a foreign broker client: %v", err)
		}
		e.in(e.sovereign).id("clients?clientId=" + squatted + "-broker")
	})

	t.Run("the removal takes everything of the Organization", func(t *testing.T) {
		// The second call finds it gone.
		for range 2 {
			if err := e.realms.DeleteRealm(e.ctx, slug); err != nil {
				t.Fatal(err)
			}
		}
		tok, err := e.admin.serviceAccountToken(e.ctx)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := e.admin.adminDo(e.ctx, tok, http.MethodGet, slug, nil); !hasStatus(err, http.StatusNotFound) {
			t.Errorf("the realm after the removal: %v, want 404", err)
		}
		if got := string(e.in(e.sovereign).raw(http.MethodGet, "clients?clientId="+slug+"-broker", nil)); got != "[]" {
			t.Errorf("the broker client is still there: %s", got)
		}
		if len(e.secrets.secret) != 1 {
			t.Errorf("%d registrar secrets are stored, want the other Organization's only", len(e.secrets.secret))
		}
		e.settled(OrganizationRealm{Slug: other, Members: otherMembers})
	})
}
