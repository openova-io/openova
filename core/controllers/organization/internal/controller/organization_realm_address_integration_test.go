package controller

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"net/http"
	"net/url"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

const (
	itSelfClient = "it-self"
	itPassword   = "Example-Pass-1"
	itAttacker   = "attacker@evil.example"
	itVictim     = "victim@victimorg.example"
)

// setEmailEditors says who may change the address of an account of the realm.
func setEmailEditors(a itAdmin, editors ...string) {
	var profile map[string]any
	a.get("users/profile", &profile)
	attributes, _ := profile["attributes"].([]any)
	for _, one := range attributes {
		if attribute, _ := one.(map[string]any); attribute["name"] == "email" {
			attribute["permissions"] = map[string]any{"view": []string{"admin", "user"}, "edit": editors}
		}
	}
	a.raw(http.MethodPut, "users/profile", profile)
}

// userOf is the one account of the realm with the address, or none.
func (e *orgRealmIT) userOf(realm, email string) (user kcUser, found bool) {
	e.t.Helper()
	var users []kcUser
	e.in(realm).get("users?exact=true&email="+url.QueryEscape(email), &users)
	if len(users) == 0 {
		return kcUser{}, false
	}
	return users[0], true
}

// changesOwnAddress sends what the account page sends when a person of the
// Sovereign's realm changes the address of the own account.
func (e *orgRealmIT) changesOwnAddress(t *testing.T, username, to string) (code int, answer string) {
	t.Helper()
	at := e.addr + "/realms/" + url.PathEscape(e.sovereign)
	req, err := http.NewRequestWithContext(e.ctx, http.MethodPost, at+"/protocol/openid-connect/token", strings.NewReader(url.Values{
		"grant_type": {"password"}, "client_id": {itSelfClient}, "scope": {"openid"},
		"username": {username}, "password": {itPassword},
	}.Encode()))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	var token struct {
		AccessToken string `json:"access_token"`
		Error       string `json:"error_description"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&token); err != nil || token.AccessToken == "" {
		t.Fatalf("%s got no token: %d %s %v", username, resp.StatusCode, token.Error, err)
	}
	code, body := itCall(e.ctx, t, http.MethodPost, at+"/account", token.AccessToken, map[string]any{
		"username": username, "email": to, "firstName": "Example", "lastName": "Person",
	})
	return code, string(body)
}

// ownerJoins does what a pass over an Organization does, in its order: the
// owner gets an account and the membership in the Sovereign's realm, and only
// then the Organization's realm knows the owner.
func (e *orgRealmIT) ownerJoins(slug, email string) error {
	e.t.Helper()
	var groups []kcGroup
	e.in(e.sovereign).get("groups?exact=true&search="+slug, &groups)
	if len(groups) == 0 {
		e.in(e.sovereign).raw(http.MethodPost, "groups", map[string]any{"name": slug})
		e.in(e.sovereign).get("groups?exact=true&search="+slug, &groups)
	}
	if err := e.realms.sovereign.EnsureGroupMembers(e.ctx, groups[0].ID, []string{email}); err != nil {
		return err
	}
	e.ensure(OrganizationRealm{Slug: slug, Members: []RealmMember{{Email: email, Group: realmGroupAdmins}}})
	return nil
}

// refusesTheTakenAddress holds the second lock: an account that gave itself the
// address of a later owner is not taken for that owner, and the owner gets in
// once the account is gone.
func (e *orgRealmIT) refusesTheTakenAddress(t *testing.T, slug string) {
	t.Helper()
	if code, answer := e.changesOwnAddress(t, itAttacker, itVictim); code != http.StatusNoContent {
		t.Fatalf("precondition: a person who may change the own address could not: %d %s", code, answer)
	}
	taken, found := e.userOf(e.sovereign, itVictim)
	if !found || taken.EmailVerified {
		t.Fatalf("precondition: the changed address should be there and not verified: %v %+v", found, taken)
	}
	if err := e.ownerJoins(slug, itVictim); !errors.Is(err, errAddressNotProven) || !strings.Contains(err.Error(), itVictim) {
		t.Fatalf("an address its holder never proved was taken for the owner: %v", err)
	}
	// A sovereign-admin removes the account, and the next pass goes through.
	e.in(e.sovereign).raw(http.MethodDelete, "users/"+taken.ID, nil)
	if err := e.ownerJoins(slug, itVictim); err != nil {
		t.Fatalf("the owner has no account after the other one was removed: %v", err)
	}
	owner, found := e.userOf(e.sovereign, itVictim)
	if !found || !owner.EmailVerified || owner.ID == taken.ID {
		t.Errorf("the owner's account: %v %+v", found, owner)
	}
}

// TestIntegrationUnprovenAddress: an Organization's owner is known by an
// address. A person of the Sovereign who gives the own account that address
// gets nothing of the Organization.
func TestIntegrationUnprovenAddress(t *testing.T) {
	e := newOrgRealmIT(t)
	const slug = "it-victimorg"
	e.drop(slug)
	e.in(e.sovereign).raw(http.MethodPost, "clients", map[string]any{"clientId": itSelfClient, "publicClient": true, "directAccessGrantsEnabled": true})
	e.person(itAttacker, itPassword)

	e.refusesTheTakenAddress(t, slug)
	e.blog(t, slug)
	e.person("other@evil.example", itPassword)
	if groups, in := e.signsIn(t, slug, "other@evil.example", itPassword); in {
		t.Errorf("a stranger signed in with %v", groups)
	}
}

// chartMasterClient is the client that makes the Organizations' realms as
// platform/keycloak/chart renders it, or nil when the test was given no chart:
// KEYCLOAK_IT_CHART_REALMS names the folder with the files of the chart's import.
func chartMasterClient(t *testing.T) map[string]any {
	t.Helper()
	folder := os.Getenv("KEYCLOAK_IT_CHART_REALMS")
	if folder == "" {
		return nil
	}
	b, err := fs.ReadFile(os.DirFS(folder), "master-realm.json")
	if err != nil {
		t.Fatal(err)
	}
	var realm struct {
		Clients []map[string]any `json:"clients"`
	}
	if err := json.Unmarshal(b, &realm); err != nil || len(realm.Clients) != 1 {
		t.Fatalf("the chart's client of realm master: %d clients, %v", len(realm.Clients), err)
	}
	return realm.Clients[0]
}

// TestIntegrationChartRealmAddress runs the same against realm `sovereign` of a
// Keycloak that the chart's own import has filled. A second realm stands in for
// the sign-in with a code by mail, which the chart's realm takes every person
// from.
func TestIntegrationChartRealmAddress(t *testing.T) {
	masterClient := chartMasterClient(t)
	if masterClient == nil {
		t.Skip("KEYCLOAK_IT_CHART_REALMS is unset: no realm of the chart to run against")
	}
	e := newOrgRealmITOf(t, orgRealmSetup{sovereign: "sovereign", masterClient: masterClient})
	s := e.in(e.sovereign)
	mailbox := fmt.Sprintf("pin-%d", time.Now().UnixNano())
	var providers []map[string]any
	s.get("identity-provider/instances", &providers)
	if len(providers) != 1 {
		t.Fatalf("the chart's realm takes people from %d places, want the sign-in by mail alone", len(providers))
	}
	config := providers[0]["config"].(map[string]any)
	at := e.addr + "/realms/" + mailbox
	for key, value := range map[string]string{
		"issuer": at, "authorizationUrl": at + "/protocol/openid-connect/auth", "tokenUrl": at + "/protocol/openid-connect/token",
		"jwksUrl": at + "/protocol/openid-connect/certs", "userInfoUrl": at + "/protocol/openid-connect/userinfo",
		"clientSecret": "mailbox-test",
	} {
		config[key] = value
	}
	s.raw(http.MethodPut, "identity-provider/instances/"+text(providers[0]["alias"]), providers[0])
	itRealm(e.ctx, t, e.admin, mailbox)
	e.signInRealm = mailbox
	// The chart's provider asks for the scope `groups`, which a new realm lacks.
	e.in(mailbox).raw(http.MethodPost, "client-scopes", map[string]any{"name": "groups", "protocol": "openid-connect"})
	e.in(mailbox).raw(http.MethodPost, "clients", map[string]any{
		"clientId": config["clientId"], "secret": config["clientSecret"], "publicClient": false,
		"redirectUris":         []string{e.addr + "/realms/" + e.sovereign + "/broker/*"},
		"defaultClientScopes":  []string{"basic", "profile", "email"},
		"optionalClientScopes": []string{"groups"},
	})
	for _, email := range []string{itAttacker, itVictim} {
		e.personIn(mailbox, email, itPassword)
	}

	const slug, second = "it-victimorg", "it-secondorg"
	e.drop(slug)
	e.drop(second)
	if err := e.ownerJoins(slug, itVictim); err != nil {
		t.Fatal(err)
	}
	e.blog(t, slug)
	if groups, in := e.signsIn(t, slug, itAttacker, itPassword); in {
		t.Fatalf("a stranger signed in with %v", groups)
	}
	if groups, in := e.signsIn(t, slug, itVictim, itPassword); !in || fmt.Sprint(groups) != "["+realmGroupAdmins+"]" {
		t.Fatalf("the owner's way in through mail, Sovereign and Organization: signed in %v with %v", in, groups)
	}

	// The attacker is a person of the Sovereign now, made at the first sign-in.
	account, found := e.userOf(e.sovereign, itAttacker)
	if !found {
		t.Fatal("the first sign-in with a proven mailbox made no account")
	}
	s.raw(http.MethodPut, "users/"+account.ID+"/reset-password", map[string]any{"type": "password", "value": itPassword, "temporary": false})
	s.raw(http.MethodPost, "clients", map[string]any{"clientId": itSelfClient, "publicClient": true, "directAccessGrantsEnabled": true})

	const later = "later-owner@secondorg.example"
	code, answer := e.changesOwnAddress(t, itAttacker, later)
	t.Logf("the change of the own address answered %d %s", code, answer)
	if _, changed := e.userOf(e.sovereign, later); changed {
		t.Error("a person gave the own account another address")
	}

	t.Run("an address a company's sign-in service states", func(t *testing.T) {
		e.companyBesideTheMail(t, slug, text(providers[0]["alias"]), mailbox)
	})

	// Only the profile holds that: opened by hand, the change goes through, and
	// the pass over the Organization refuses the account.
	s.raw(http.MethodDelete, "users/"+mustUser(t, e, itVictim).ID, nil)
	setEmailEditors(s, "admin", "user")
	e.refusesTheTakenAddress(t, second)
}

// companyBesideTheMail: the chart's realm links a person who proved a mailbox to
// the account that has the address already. So a company's sign-in service makes
// no account there: its person needs one first and links it with a proof.
func (e *orgRealmIT) companyBesideTheMail(t *testing.T, slug, mail, mailbox string) {
	t.Helper()
	sov := e.in(e.sovereign)
	e.personIn(slug, itCustomer, itPassword)
	customer := e.account(t, slug, itCustomer)
	company := e.company(t, knownAccountFlow)
	e.takesMail(t, e.sovereign)
	linkAccount := url.Values{"submitAction": {"linkAccount"}}
	e.in(company).raw(http.MethodPost, "users", e.personOf("stranger", itCustomer, true))
	nobody := func(when string, forms ...url.Values) {
		t.Helper()
		if claims, _ := e.signIn(t, slug, "blog", "blog-test", "stranger", itPassword, forms...); claims != nil {
			t.Errorf("%s: the company's person signed in as %v, the customer is %s", when, claims["sub"], customer.ID)
		}
	}
	e.signInThrough(t, itCompany, company)
	nobody("before the mailbox's holder")
	if at, found := e.userOf(e.sovereign, itCustomer); found {
		t.Errorf("the company's sign-in service made an account at the Sovereign: %+v", at)
	}

	e.personIn(mailbox, itCustomer, itPassword)
	for range 2 {
		e.signInThrough(t, mail, mailbox)
		if claims, page := e.signIn(t, slug, "blog", "blog-test", itCustomer, itPassword); claims["sub"] != customer.ID {
			t.Errorf("the holder of the mailbox signed in as %v, want %s: %.300s", claims["sub"], customer.ID, page)
		}
		e.signInThrough(t, itCompany, company)
		nobody("after the mailbox's holder", linkAccount)
		e.mailed() // the mail went to the mailbox's holder, who opens nothing
		at := mustUser(t, e, itCustomer)
		if links := e.linksOf(e.sovereign, at.ID); !at.EmailVerified || strings.Contains(links, itCompany) {
			t.Errorf("the account of the mailbox's holder: verified %v, links %s", at.EmailVerified, links)
		}
	}

	// A person of the company who has an account at the Sovereign links it once,
	// by the mail that goes to the account's address (nil opens it), and comes in with the company's sign-in alone from then on.
	const colleague = "colleague@example.com"
	e.personIn(e.sovereign, colleague, itPassword)
	e.personIn(slug, colleague, itPassword)
	e.in(company).raw(http.MethodPost, "users", e.personOf("colleague", colleague, true))
	for _, forms := range [][]url.Values{{linkAccount, nil}, {}} {
		claims, page := e.signIn(t, slug, "blog", "blog-test", "colleague", itPassword, forms...)
		if text(claims["email"]) != colleague {
			t.Errorf("the company's person with an account at the Sovereign is not signed in: %v %.600s", claims, page)
		}
	}
	e.signInThrough(t, mail, mailbox)
	sov.raw(http.MethodDelete, "identity-provider/instances/"+itCompany, nil)
}

func mustUser(t *testing.T, e *orgRealmIT, email string) kcUser {
	t.Helper()
	user, found := e.userOf(e.sovereign, email)
	if !found {
		t.Fatalf("no account with the address %s", email)
	}
	return user
}

// passwordAnswer is the status Keycloak answers to the password of an account
// of the realm.
func (e *orgRealmIT) passwordAnswer(t *testing.T, realm, username string) int {
	t.Helper()
	req, err := http.NewRequestWithContext(e.ctx, http.MethodPost, e.addr+"/realms/"+url.PathEscape(realm)+"/protocol/openid-connect/token",
		strings.NewReader(url.Values{
			"grant_type": {"password"}, "client_id": {"admin-cli"}, "username": {username}, "password": {itPassword},
		}.Encode()))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	return resp.StatusCode
}

// TestIntegrationACustomerHoldsALaterOwnersAddress: an application made an
// account with an address nobody proved, and later the person of that address
// becomes an owner. The account is switched off: the owner's sign-in neither
// lands in it nor proves its address, and its password opens nothing. Both get
// in once the Organization has given the account another address.
func TestIntegrationACustomerHoldsALaterOwnersAddress(t *testing.T) {
	e := newOrgRealmIT(t)
	const slug = "it-heldaddress"
	e.drop(slug)
	dev := RealmMember{Email: itDev, Group: realmGroupOps}
	e.ensure(OrganizationRealm{Slug: slug, Members: []RealmMember{dev}})
	e.blog(t, slug)
	e.in(slug).raw(http.MethodPost, "users", e.personOf("customer", itOwner, false))
	customer := e.account(t, slug, itOwner)
	if code := e.passwordAnswer(t, slug, "customer"); code != http.StatusOK {
		t.Fatalf("precondition: the customer's password answers %d", code)
	}
	e.person(itOwner, itPassword)
	want := OrganizationRealm{Slug: slug, Members: []RealmMember{dev, {Email: itOwner, Group: realmGroupAdmins}}}

	for _, pass := range []string{"first", "second"} {
		if _, err := e.realms.EnsureRealm(e.ctx, want); !errors.Is(err, errAddressTaken) || !strings.Contains(err.Error(), itOwner) {
			t.Fatalf("the %s pass with an owner whose address a customer's account holds: %v", pass, err)
		}
		if claims, _ := e.signIn(t, slug, "blog", "blog-test", itOwner, itPassword); claims != nil {
			t.Errorf("after the %s pass the owner signed in as %v, the customer's account is %s", pass, claims["sub"], customer.ID)
		}
		if code := e.passwordAnswer(t, slug, "customer"); code != http.StatusBadRequest {
			t.Errorf("after the %s pass the customer's password answers %d", pass, code)
		}
		if now := e.account(t, slug, itOwner); now.ID != customer.ID || now.EmailVerified || hasMark(now, slug) {
			t.Errorf("after the %s pass the customer's account is %+v, was %+v", pass, now, customer)
		}
		if links := e.linksOf(slug, customer.ID); links != "[]" {
			t.Errorf("after the %s pass the customer's account is linked: %s", pass, links)
		}
	}
	if now := e.account(t, slug, itDev); !hasMark(now, slug) {
		t.Errorf("the other member's account: %+v", now)
	}

	// The Organization does what the sentence says.
	e.in(slug).edit("users/"+customer.ID, func(u map[string]any) { u["email"], u["enabled"] = itCustomer, true })
	e.ensure(want)
	if groups, in := e.signsIn(t, slug, itOwner, itPassword); !in || !sameGroups(groups, realmGroupAdmins) {
		t.Errorf("the owner signed in %v with %v", in, groups)
	}
	if now := e.account(t, slug, itCustomer); now.ID != customer.ID {
		t.Errorf("the customer's account: %+v, was %+v", now, customer)
	}
	if code := e.passwordAnswer(t, slug, "customer"); code != http.StatusOK {
		t.Errorf("the customer's password answers %d after the address was settled", code)
	}
	e.settled(want)
}

// tokenAnswer asks for tokens of an account of the realm.
func (e *orgRealmIT) tokenAnswer(t *testing.T, realm string, form url.Values) (int, map[string]any) {
	t.Helper()
	form.Set("client_id", "admin-cli")
	resp, err := http.PostForm(e.addr+"/realms/"+url.PathEscape(realm)+"/protocol/openid-connect/token", form)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	var out map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, out
}

// TestIntegrationACustomerWhoSignedInBecomesAnOwner: the person signed in
// through the Sovereign before anybody made them an owner, so the customer's
// account is linked to them. The pass takes the link and the sessions with it,
// from an account somebody else switched off too: the owner never lands in the
// customer's account again, and what was open stays closed once it is on.
func TestIntegrationACustomerWhoSignedInBecomesAnOwner(t *testing.T) {
	for name, offAlready := range map[string]bool{"on": false, "off already": true} {
		t.Run(name, func(t *testing.T) {
			e := newOrgRealmIT(t)
			const slug = "it-linkedbefore"
			e.drop(slug)
			dev := RealmMember{Email: itDev, Group: realmGroupOps}
			e.ensure(OrganizationRealm{Slug: slug, Members: []RealmMember{dev}})
			e.blog(t, slug)
			a := e.in(slug)
			a.raw(http.MethodPost, "users", e.personOf("customer", itOwner, false))
			customer := e.account(t, slug, itOwner)
			e.person(itOwner, itPassword)
			if claims, _ := e.signIn(t, slug, "blog", "blog-test", itOwner, itPassword); claims["sub"] != customer.ID {
				t.Fatalf("precondition: the person signed in as %v, the customer's account is %s", claims["sub"], customer.ID)
			}
			if links := e.linksOf(slug, customer.ID); !strings.Contains(links, brokerAlias) {
				t.Fatalf("precondition: the customer's account is not linked: %s", links)
			}
			refresh := map[string]string{}
			for _, scope := range []string{"openid", "openid offline_access"} {
				code, got := e.tokenAnswer(t, slug, url.Values{
					"grant_type": {"password"}, "scope": {scope}, "username": {"customer"}, "password": {itPassword},
				})
				if refresh[scope] = text(got["refresh_token"]); code != http.StatusOK || refresh[scope] == "" {
					t.Fatalf("precondition: a session with %q answers %d", scope, code)
				}
			}
			if offAlready {
				a.edit("users/"+customer.ID, func(u map[string]any) { u["enabled"] = false })
			}

			want := OrganizationRealm{Slug: slug, Members: []RealmMember{dev, {Email: itOwner, Group: realmGroupAdmins}}}
			if _, err := e.realms.EnsureRealm(e.ctx, want); !errors.Is(err, errAddressTaken) {
				t.Fatalf("the pass with an owner whose address a customer's account holds: %v", err)
			}
			if now := e.account(t, slug, itOwner); now.ID != customer.ID || now.Enabled {
				t.Errorf("the customer's account after the pass: %+v", now)
			}
			if links := e.linksOf(slug, customer.ID); links != "[]" {
				t.Errorf("the customer's account is linked still: %s", links)
			}

			// The Organization does what the sentence says, and the owner is
			// faster than the next pass.
			a.edit("users/"+customer.ID, func(u map[string]any) {
				u["email"], u["emailVerified"], u["enabled"] = itCustomer, false, true
			})
			claims, _ := e.signIn(t, slug, "blog", "blog-test", itOwner, itPassword)
			t.Logf("the owner before the next pass: %v", claims)
			if claims["sub"] == customer.ID {
				t.Error("the owner landed in the customer's account")
			}
			for scope, token := range refresh {
				if code, _ := e.tokenAnswer(t, slug, url.Values{"grant_type": {"refresh_token"}, "refresh_token": {token}}); code != http.StatusBadRequest {
					t.Errorf("a session with %q from before the switch-off answers %d", scope, code)
				}
			}
			e.ensure(want)
			owner := e.account(t, slug, itOwner)
			if claims, page := e.signIn(t, slug, "blog", "blog-test", itOwner, itPassword); claims["sub"] != owner.ID || owner.ID == customer.ID {
				t.Errorf("the owner signed in as %v, the owner's account is %s and the customer's %s: %.300s", claims["sub"], owner.ID, customer.ID, page)
			}
			if groups, in := e.signsIn(t, slug, itOwner, itPassword); !in || !sameGroups(groups, realmGroupAdmins) {
				t.Errorf("the owner signed in %v with %v", in, groups)
			}
			if now := e.account(t, slug, itCustomer); now.ID != customer.ID || !now.Enabled || now.EmailVerified {
				t.Errorf("the customer's account: %+v, was %+v", now, customer)
			}
			if code := e.passwordAnswer(t, slug, "customer"); code != http.StatusOK {
				t.Errorf("the customer's password answers %d after the address was settled", code)
			}
			e.settled(want)
		})
	}
}

// TestIntegrationACustomersAccountThatCannotBeSwitchedOff: Keycloak writes no
// account that breaks the realm's user profile. Every pass says that it is on
// still, and none says that it is off; once its attributes are right it goes off.
func TestIntegrationACustomersAccountThatCannotBeSwitchedOff(t *testing.T) {
	e := newOrgRealmIT(t)
	const slug = "it-profile"
	e.drop(slug)
	dev := RealmMember{Email: itDev, Group: realmGroupOps}
	e.ensure(OrganizationRealm{Slug: slug, Members: []RealmMember{dev}})
	a := e.in(slug)
	tier := func(options ...string) {
		a.edit("users/profile", func(p map[string]any) {
			others, _ := p["attributes"].([]any)
			others = slices.DeleteFunc(others, func(x any) bool { return text(x.(map[string]any)["name"]) == "tier" })
			p["attributes"] = append(others, map[string]any{
				"name":        "tier",
				"permissions": map[string]any{"view": []string{"admin"}, "edit": []string{"admin"}},
				"validations": map[string]any{"options": map[string]any{"options": options}},
			})
		})
	}
	tier("silver", "gold")
	person := e.personOf("customer", itOwner, false)
	person["attributes"] = map[string]any{"tier": []string{"silver"}}
	a.raw(http.MethodPost, "users", person)
	tier("gold")
	want := OrganizationRealm{Slug: slug, Members: []RealmMember{dev, {Email: itOwner, Group: realmGroupAdmins}}}
	pass := func(says, never string, on bool) {
		t.Helper()
		_, err := e.realms.EnsureRealm(e.ctx, want)
		if !errors.Is(err, errAddressTaken) || !strings.Contains(err.Error(), says) || strings.Contains(err.Error(), never) {
			t.Errorf("the pass says %v, want %q and not %q", err, says, never)
		}
		if now := e.account(t, slug, itOwner); now.Enabled != on {
			t.Errorf("the customer's account: %+v, want it on = %v", now, on)
		}
	}
	pass("on still", "is switched off", true)
	pass("on still", "is switched off", true)
	a.edit("users/"+e.account(t, slug, itOwner).ID, func(u map[string]any) { u["attributes"] = map[string]any{"tier": []string{"gold"}} })
	pass("is switched off", "on still", false)
}

// TestIntegrationACustomerNamedByTheAddress: the customer's account has the
// owner's address as user name too. Another address is not enough, only its
// removal lets the owner in, and the pass says so at each step.
func TestIntegrationACustomerNamedByTheAddress(t *testing.T) {
	e := newOrgRealmIT(t)
	const slug = "it-namedso"
	e.drop(slug)
	dev := RealmMember{Email: itDev, Group: realmGroupOps}
	e.ensure(OrganizationRealm{Slug: slug, Members: []RealmMember{dev}})
	e.blog(t, slug)
	a := e.in(slug)
	a.raw(http.MethodPost, "users", e.personOf(itOwner, itOwner, false))
	customer := e.account(t, slug, itOwner)
	e.person(itOwner, itPassword)
	want := OrganizationRealm{Slug: slug, Members: []RealmMember{dev, {Email: itOwner, Group: realmGroupAdmins}}}
	if _, err := e.realms.EnsureRealm(e.ctx, want); !errors.Is(err, errAddressTaken) || !strings.Contains(err.Error(), "user name") {
		t.Errorf("the pass does not say that such an account has to be removed: %v", err)
	}
	a.edit("users/"+customer.ID, func(u map[string]any) { u["email"], u["enabled"] = itCustomer, true })
	if _, err := e.realms.EnsureRealm(e.ctx, want); !errors.Is(err, errNameTaken) {
		t.Errorf("the pass after another address alone: %v", err)
	}
	a.raw(http.MethodDelete, "users/"+customer.ID, nil)
	e.ensure(want)
	if groups, in := e.signsIn(t, slug, itOwner, itPassword); !in || !sameGroups(groups, realmGroupAdmins) {
		t.Errorf("the owner signed in %v with %v", in, groups)
	}
	e.settled(want)
}

// TestIntegrationAnotherPersonsUserName: a customer of an application of the
// Organization has the address of a later owner as user name. It is that
// customer's account: the owner is told what to do and never gets into it.
func TestIntegrationAnotherPersonsUserName(t *testing.T) {
	e := newOrgRealmIT(t)
	const slug = "it-username"
	e.drop(slug)
	dev := RealmMember{Email: itDev, Group: realmGroupOps}
	e.ensure(OrganizationRealm{Slug: slug, Members: []RealmMember{dev}})
	e.blog(t, slug)
	e.in(slug).raw(http.MethodPost, "users", e.personOf(itOwner, itCustomer, true))
	customer := e.account(t, slug, itCustomer)
	want := OrganizationRealm{Slug: slug, Members: []RealmMember{dev, {Email: itOwner, Group: realmGroupAdmins}}}

	refused := func() {
		t.Helper()
		_, err := e.realms.EnsureRealm(e.ctx, want)
		if !errors.Is(err, errNameTaken) || !strings.Contains(err.Error(), itOwner) {
			t.Fatalf("EnsureRealm with an owner whose address is a customer's user name: %v", err)
		}
	}
	refused()
	e.person(itOwner, itPassword)
	if claims, _ := e.signIn(t, slug, "blog", "blog-test", itOwner, itPassword); claims != nil {
		t.Errorf("the owner signed in as %v, the customer's account is %s", claims["sub"], customer.ID)
	}
	refused()
	if links := e.linksOf(slug, customer.ID); links != "[]" {
		t.Errorf("the customer's account is linked: %s", links)
	}
	if now := e.account(t, slug, itCustomer); !reflect.DeepEqual(now, customer) {
		t.Errorf("the customer's account changed: %+v, was %+v", now, customer)
	}

	// The Organization does what the sentence says.
	e.in(slug).raw(http.MethodDelete, "users/"+customer.ID, nil)
	e.ensure(want)
	again := e.personOf("customer", itCustomer, true)
	e.in(slug).raw(http.MethodPost, "users", again)
	customer = e.account(t, slug, itCustomer)
	if groups, in := e.signsIn(t, slug, itOwner, itPassword); !in || !sameGroups(groups, realmGroupAdmins) {
		t.Errorf("the owner signed in %v with %v", in, groups)
	}
	if links := e.linksOf(slug, customer.ID); links != "[]" {
		t.Errorf("the customer's account is linked: %s", links)
	}
	var named struct {
		Username string `json:"username"`
	}
	if e.in(slug).get("users/"+e.account(t, slug, itOwner).ID, &named); named.Username != itOwner {
		t.Errorf("the owner's account is named %q after the sign-in, want the address", named.Username)
	}
	e.settled(want)
}

// TestIntegrationAMemberWhoseAddressChanged: the only owner's account got another
// address in the Organization's realm and still has the owner's as user name. The
// next pass makes the owner's account anew.
func TestIntegrationAMemberWhoseAddressChanged(t *testing.T) {
	e := newOrgRealmIT(t)
	const slug = "it-moved"
	e.drop(slug)
	want := OrganizationRealm{Slug: slug, Members: []RealmMember{{Email: itOwner, Group: realmGroupAdmins}}}
	e.ensure(want)
	before := e.account(t, slug, itOwner)
	e.in(slug).edit("users/"+before.ID, func(u map[string]any) { u["email"] = "moved@marks.example" })
	e.ensure(want)
	if now := e.account(t, slug, itOwner); now.ID == before.ID || !hasMark(now, slug) {
		t.Errorf("the owner's account: %+v, was %+v", now, before)
	}
	if u, found := e.userOf(slug, "moved@marks.example"); found {
		t.Errorf("the account with the other address stands: %+v", u)
	}
	e.settled(want)
}

// TestIntegrationALinkUnderAnotherAddress: the person signed in once through the
// Sovereign and became an owner later. Between the two an address moved, so the
// account Keycloak leads the person to is not the one with the owner's address.
// The pass parts them all the same: the owner gets the own account and the
// customer keeps theirs, with its address and switched on.
func TestIntegrationALinkUnderAnotherAddress(t *testing.T) {
	const moved = "moved@marks.example"
	for name, tc := range map[string]struct {
		username string // of the customer's account
		owner    string // the address the roster names
		customer string // the address the customer's account has by then
	}{
		"the customer's account has another address": {username: "customer", owner: itOwner, customer: itCustomer},
		"the person has another address":             {username: "customer", owner: moved, customer: itOwner},
		"the customer is named by the address":       {username: itOwner, owner: itOwner, customer: itCustomer},
	} {
		t.Run(name, func(t *testing.T) {
			e := newOrgRealmIT(t)
			const slug = "it-linkmoved"
			e.drop(slug)
			dev := RealmMember{Email: itDev, Group: realmGroupOps}
			e.ensure(OrganizationRealm{Slug: slug, Members: []RealmMember{dev}})
			e.blog(t, slug)
			a := e.in(slug)
			a.raw(http.MethodPost, "users", e.personOf(tc.username, itOwner, false))
			customer := e.account(t, slug, itOwner)
			e.person(itOwner, itPassword)
			if claims, _ := e.signIn(t, slug, "blog", "blog-test", itOwner, itPassword); claims["sub"] != customer.ID {
				t.Fatalf("precondition: the person signed in as %v, the customer's account is %s", claims["sub"], customer.ID)
			}
			_, got := e.tokenAnswer(t, slug, url.Values{
				"grant_type": {"password"}, "scope": {"openid offline_access"}, "username": {tc.username}, "password": {itPassword},
			})
			session := url.Values{"grant_type": {"refresh_token"}, "refresh_token": {text(got["refresh_token"])}}
			if code, _ := e.tokenAnswer(t, slug, session); code != http.StatusOK {
				t.Fatalf("precondition: an offline session of the customer's account answers %d", code)
			}
			if tc.owner != itOwner {
				e.in(e.sovereign).edit("users/"+mustUser(t, e, itOwner).ID, func(u map[string]any) { u["email"] = tc.owner })
			}
			a.edit("users/"+customer.ID, func(u map[string]any) { u["email"], u["emailVerified"] = tc.customer, false })

			want := OrganizationRealm{Slug: slug, Members: []RealmMember{dev, {Email: tc.owner, Group: realmGroupAdmins}}}
			_, err := e.realms.EnsureRealm(e.ctx, want)
			if named := tc.username == itOwner; named != errors.Is(err, errNameTaken) || !named && err != nil {
				t.Errorf("the pass: %v", err)
			}
			if links := e.linksOf(slug, customer.ID); links != "[]" {
				t.Errorf("the customer's account is linked still: %s", links)
			}
			if code, _ := e.tokenAnswer(t, slug, session); code != http.StatusBadRequest {
				t.Errorf("an offline session from before the pass answers %d", code)
			}
			// The person's user name at the Sovereign is the first address.
			claims, _ := e.signIn(t, slug, "blog", "blog-test", itOwner, itPassword)
			if claims["sub"] == customer.ID {
				t.Error("the owner landed in the customer's account")
			}
			if now := e.account(t, slug, tc.customer); now.ID != customer.ID || !now.Enabled || now.EmailVerified {
				t.Errorf("the customer's account: %+v, was %+v", now, customer)
			}
			if code := e.passwordAnswer(t, slug, tc.username); code != http.StatusOK {
				t.Errorf("the customer's password answers %d", code)
			}
			if tc.username == itOwner {
				// The Organization does what the sentence says.
				a.raw(http.MethodDelete, "users/"+customer.ID, nil)
				e.ensure(want)
			}
			if groups, in := e.signsIn(t, slug, itOwner, itPassword); !in || !sameGroups(groups, realmGroupAdmins) {
				t.Errorf("the owner signed in %v with %v", in, groups)
			}
			e.settled(want)
		})
	}
}

// TestIntegrationAnOwnersAddressGoesToAnotherPerson: a sovereign-admin gives an
// owner's address to another person. The Organization's roster names the address
// as before, and the owner's account is the first person's. The pass sets it
// aside: the first person has no way in, the second has an account of their own.
// Once the roster names the first person's new address, their account goes on.
func TestIntegrationAnOwnersAddressGoesToAnotherPerson(t *testing.T) {
	e := newOrgRealmIT(t)
	const slug = "it-handedon"
	e.drop(slug)
	want := OrganizationRealm{Slug: slug, Members: []RealmMember{{Email: itDev, Group: realmGroupOps}, {Email: itOwner, Group: realmGroupAdmins}}}
	e.ensure(want)
	e.blog(t, slug)
	// Not named by the address: Keycloak would refuse the address to another person.
	e.in(e.sovereign).raw(http.MethodPost, "users", e.personOf("first", itOwner, true))
	account := e.account(t, slug, itOwner)
	if claims, _ := e.signIn(t, slug, "blog", "blog-test", "first", itPassword); claims["sub"] != account.ID {
		t.Fatalf("precondition: the owner signed in as %v, the account is %s", claims["sub"], account.ID)
	}
	e.settled(want)
	e.in(e.sovereign).edit("users/"+mustUser(t, e, itOwner).ID, func(u map[string]any) { u["email"] = "moved@marks.example" })
	e.in(e.sovereign).raw(http.MethodPost, "users", e.personOf("successor", itOwner, true))

	waits := func() {
		t.Helper()
		var open *RealmOpenError
		if _, err := e.realms.EnsureRealm(e.ctx, want); !errors.As(err, &open) || !strings.Contains(err.Error(), "1 of the members' accounts") || strings.Contains(err.Error(), "@") {
			t.Errorf("the pass says %v, want one account that waits", err)
		}
	}
	waits()
	if claims, _ := e.signIn(t, slug, "blog", "blog-test", "first", itPassword); claims != nil {
		t.Errorf("the first person signed in as %v with %v", claims["sub"], claims["groups"])
	}
	claims, page := e.signIn(t, slug, "blog", "blog-test", "successor", itPassword)
	if claims["email"] != itOwner || !sameGroups(claims["groups"], realmGroupAdmins) {
		t.Errorf("the second person signed in as %v with %v: %.300s", claims["email"], claims["groups"], page)
	}
	if claims["sub"] == account.ID {
		t.Error("the second person landed in the first person's account")
	}
	waits()
	if wrote, _ := e.realms.pass(e.ctx, want); len(wrote) > 0 {
		t.Errorf("a pass over an account that waits wrote %v", wrote)
	}
	want.Members = append(want.Members, RealmMember{Email: "moved@marks.example", Group: realmGroupOps})
	e.ensure(want)
	for person, email := range map[string]string{"first": "moved@marks.example", "successor": itOwner} {
		claims, page := e.signIn(t, slug, "blog", "blog-test", person, itPassword)
		if claims["email"] != email || (claims["sub"] == account.ID) != (person == "first") {
			t.Errorf("%s signed in as %v %v: %.300s", person, claims["sub"], claims["email"], page)
		}
	}
	e.settled(want)
}

// TestIntegrationTheOnlyOwnersNewAddressIsTaken: the one owner's address changes
// at the Sovereign and on the roster, and a customer's account has the new one as
// its user name, so the owner's new account cannot be made. The owner goes on
// signing in to the account from before, at every pass.
func TestIntegrationTheOnlyOwnersNewAddressIsTaken(t *testing.T) {
	const moved = "moved@marks.example"
	e := newOrgRealmIT(t)
	const slug = "it-onlyowner"
	e.drop(slug)
	e.ensure(OrganizationRealm{Slug: slug, Members: []RealmMember{{Email: itOwner, Group: realmGroupAdmins}}})
	e.blog(t, slug)
	e.in(e.sovereign).raw(http.MethodPost, "users", e.personOf("first", itOwner, true))
	own := e.account(t, slug, itOwner)
	in := func(when string) {
		t.Helper()
		claims, _ := e.signIn(t, slug, "blog", "blog-test", "first", itPassword)
		if claims["sub"] != own.ID || !sameGroups(claims["groups"], realmGroupAdmins) {
			t.Errorf("%s: the only owner signed in as %v with %v, the account is %s", when, claims["sub"], claims["groups"], own.ID)
		}
	}
	in("at first")
	e.in(slug).raw(http.MethodPost, "users", e.personOf(moved, itCustomer, true))
	customer := e.account(t, slug, itCustomer)
	e.in(e.sovereign).edit("users/"+mustUser(t, e, itOwner).ID, func(u map[string]any) { u["email"] = moved })

	want := OrganizationRealm{Slug: slug, Members: []RealmMember{{Email: moved, Group: realmGroupAdmins}}}
	for range 2 {
		if _, err := e.realms.EnsureRealm(e.ctx, want); !errors.Is(err, errNameTaken) {
			t.Errorf("the pass: %v, want %v", err, errNameTaken)
		}
	}
	// The sign-in writes the new address into the owner's account, which is then
	// the one the roster names.
	in("after two passes")
	e.settled(want)
	in("after the next pass")
	if now := e.account(t, slug, itCustomer); now.ID != customer.ID || !now.Enabled {
		t.Errorf("the customer's account: %+v, was %+v", now, customer)
	}
}

// TestIntegrationAProgramWithAnOwnersAddress: the client "Robot" signs in by
// itself, and its account carries an owner's address, in the Organization's realm
// or in the Sovereign's. The program goes on, the owner does not land in its
// account, and the owner gets in once the address is off it.
func TestIntegrationAProgramWithAnOwnersAddress(t *testing.T) {
	e := newOrgRealmIT(t)
	const slug = "it-program"
	e.drop(slug)
	dev := RealmMember{Email: itDev, Group: realmGroupOps}
	e.ensure(OrganizationRealm{Slug: slug, Members: []RealmMember{dev}})
	e.blog(t, slug)
	want := OrganizationRealm{Slug: slug, Members: []RealmMember{dev, {Email: itOwner, Group: realmGroupAdmins}}}
	signsIn := func(realm string) {
		t.Helper()
		if _, err := NewLiveKeycloak(e.addr, realm, "Robot", "robot-test").serviceAccountToken(e.ctx); err != nil {
			t.Errorf("the program does not sign in to %s any more: %v", realm, err)
		}
	}
	programWithTheAddress := func(realm string) string {
		e.serviceClient(realm, "Robot", "robot-test")
		id := e.accountOf(realm, "Robot")
		e.in(realm).edit("users/"+id, func(u map[string]any) { u["email"], u["emailVerified"] = itOwner, true })
		return id
	}
	account := func(realm, id string) (read string) {
		var u map[string]any
		e.in(realm).get("users/"+id, &u)
		return fmt.Sprint(u)
	}

	inRealm := programWithTheAddress(slug)
	e.person(itOwner, itPassword)
	was := account(slug, inRealm)
	for _, pass := range []string{"first", "second"} {
		if _, err := e.realms.EnsureRealm(e.ctx, want); !errors.Is(err, errProgramsAddress) || !strings.Contains(err.Error(), itOwner) {
			t.Fatalf("the %s pass: %v", pass, err)
		}
		if now := account(slug, inRealm); now != was {
			t.Errorf("after the %s pass the program's account is %s, was %s", pass, now, was)
		}
		signsIn(slug)
		if claims, _ := e.signIn(t, slug, "blog", "blog-test", itOwner, itPassword); claims != nil {
			t.Errorf("after the %s pass the owner signed in as %v", pass, claims["sub"])
		}
	}
	e.in(slug).edit("users/"+inRealm, func(u map[string]any) { u["email"] = "" })
	e.ensure(want)
	if groups, in := e.signsIn(t, slug, itOwner, itPassword); !in || !sameGroups(groups, realmGroupAdmins) {
		t.Errorf("the owner signed in %v with %v", in, groups)
	}

	e.in(e.sovereign).raw(http.MethodDelete, "users/"+mustUser(t, e, itOwner).ID, nil)
	inSovereign := programWithTheAddress(e.sovereign)
	was = account(e.sovereign, inSovereign)
	if err := e.ownerJoins(slug, itOwner); !errors.Is(err, errProgramsAddress) {
		t.Errorf("a program of the Sovereign was taken for the owner: %v", err)
	}
	if now := account(e.sovereign, inSovereign); now != was {
		t.Errorf("the program's account at the Sovereign is %s, was %s", now, was)
	}
	if groups := e.groupsOf(e.sovereign); groups[itOwner] != "" {
		t.Errorf("the program is in the group %s", groups[itOwner])
	}
	signsIn(e.sovereign)
}

// TestIntegrationAWronglyEnteredOwner: an owner is entered with a customer's
// address and taken out again. The Organization says that an account waits until
// it is on; its holder can neither see nor change the mark, and an account that
// an application had switched off stays as it was.
func TestIntegrationAWronglyEnteredOwner(t *testing.T) {
	e := newOrgRealmIT(t)
	const slug, blocked = "it-wrongowner", "blocked@mail.example"
	e.drop(slug)
	dev := RealmMember{Email: itDev, Group: realmGroupOps}
	right := OrganizationRealm{Slug: slug, Members: []RealmMember{dev}}
	e.ensure(right)
	a := e.in(slug)
	a.raw(http.MethodPost, "users", e.personOf(itCustomer, itCustomer, true))
	a.raw(http.MethodPost, "users", e.personOf("blocked", blocked, true))
	customer, other := e.account(t, slug, itCustomer), e.account(t, slug, blocked)
	a.edit("users/"+other.ID, func(u map[string]any) { u["enabled"] = false })
	before := e.account(t, slug, blocked)
	status := func(want OrganizationRealm) (string, error) {
		t.Helper()
		name, err := e.realms.EnsureRealm(e.ctx, want)
		var open *RealmOpenError
		if err != nil && (!errors.As(err, &open) || name != slug) {
			return "", err
		}
		return fmt.Sprint(err), nil
	}

	wrong := OrganizationRealm{Slug: slug, Members: []RealmMember{dev, {Email: itCustomer, Group: realmGroupAdmins}, {Email: blocked, Group: realmGroupAdmins}}}
	if _, err := status(wrong); !errors.Is(err, errAddressTaken) {
		t.Fatalf("the wrong owner was not refused: %v", err)
	}
	for _, pass := range []string{"first", "second"} {
		said, err := status(right)
		if err != nil || !strings.Contains(said, "1 of the accounts") || strings.Contains(said, "@") {
			t.Errorf("the %s pass after the owner was taken out says %q, %v", pass, said, err)
		}
		if now := e.account(t, slug, itCustomer); now.ID != customer.ID || now.Enabled || !slices.Equal(now.Attributes[switchedOffAttribute], []string{slug}) {
			t.Errorf("after the %s pass the customer's account is %+v", pass, now)
		}
	}

	a.edit("users/"+customer.ID, func(u map[string]any) { u["enabled"] = true })
	a.raw(http.MethodPost, "clients", map[string]any{"clientId": itSelfClient, "publicClient": true, "directAccessGrantsEnabled": true})
	read, write := e.ownAccount(t, slug, itCustomer)
	if strings.Contains(read, switchedOffAttribute) {
		t.Errorf("the holder sees the mark: %s", read)
	}
	code := write(map[string]any{switchedOffAttribute: []string{"no"}})
	if now := e.account(t, slug, itCustomer); !slices.Equal(now.Attributes[switchedOffAttribute], []string{slug}) {
		t.Errorf("the holder changed the mark (%d): %+v", code, now)
	}
	if said, err := status(right); err != nil || said != "<nil>" {
		t.Errorf("the account is on again and the Organization says %q, %v", said, err)
	}
	if now := e.account(t, slug, itCustomer); now.ID != customer.ID || !now.Enabled || !now.EmailVerified || len(now.Attributes[switchedOffAttribute]) > 0 {
		t.Errorf("the customer's account is %+v, was %+v", now, customer)
	}
	if code := e.passwordAnswer(t, slug, itCustomer); code != http.StatusOK {
		t.Errorf("the customer's password answers %d", code)
	}
	if now := e.account(t, slug, blocked); !reflect.DeepEqual(now, before) {
		t.Errorf("the account an application switched off is %+v, was %+v", now, before)
	}
	e.settled(right)
}

// TestIntegrationAPersonsAddressChanges: a member's address changes at the
// Sovereign and on the roster. The member signs in to the same account with the
// new address and the role of the roster, whatever came between the two changes.
func TestIntegrationAPersonsAddressChanges(t *testing.T) {
	const moved = "moved@marks.example"
	// atSovereign changes the person there; waits is a pass that leaves the
	// account set aside, which the Organization says.
	atSovereign := func(e *orgRealmIT, t *testing.T, from string, change map[string]any) {
		e.in(e.sovereign).edit("users/"+mustUser(t, e, from).ID, func(u map[string]any) { maps.Copy(u, change) })
	}
	waits := func(e *orgRealmIT, t *testing.T, want OrganizationRealm) {
		t.Helper()
		for range 2 {
			var open *RealmOpenError
			if _, err := e.realms.EnsureRealm(e.ctx, want); !errors.As(err, &open) || !strings.Contains(err.Error(), setAsideAttribute) {
				t.Errorf("the pass says %v, want the account set aside", err)
			}
		}
	}
	for name, between := range map[string]func(e *orgRealmIT, t *testing.T, slug string, was OrganizationRealm){
		"nothing": nil,
		"a pass": func(e *orgRealmIT, _ *testing.T, _ string, was OrganizationRealm) {
			_, _ = e.realms.EnsureRealm(e.ctx, was)
			_, _ = e.realms.EnsureRealm(e.ctx, was)
		},
		"a sign-in": func(e *orgRealmIT, t *testing.T, slug string, _ OrganizationRealm) {
			_, _ = e.signIn(t, slug, "blog", "blog-test", "first", itPassword)
		},
		"a sign-in, a pass and a sign-in": func(e *orgRealmIT, t *testing.T, slug string, was OrganizationRealm) {
			_, _ = e.signIn(t, slug, "blog", "blog-test", "first", itPassword)
			_, _ = e.realms.EnsureRealm(e.ctx, was)
			if claims, _ := e.signIn(t, slug, "blog", "blog-test", "first", itPassword); claims != nil {
				t.Errorf("the roster does not name the person, who signed in as %v", claims["email"])
			}
			_, _ = e.realms.EnsureRealm(e.ctx, was)
		},
		"the roster first": func(e *orgRealmIT, t *testing.T, slug string, was OrganizationRealm) {
			atSovereign(e, t, moved, map[string]any{"email": itOwner})
			waits(e, t, OrganizationRealm{Slug: slug, Members: []RealmMember{was.Members[0], {Email: moved, Group: realmGroupAdmins}}})
			if claims, _ := e.signIn(t, slug, "blog", "blog-test", "first", itPassword); claims != nil {
				t.Errorf("the roster does not name the person, who signed in as %v", claims["email"])
			}
			atSovereign(e, t, itOwner, map[string]any{"email": moved})
		},
		"a pass while nobody has proven the address": func(e *orgRealmIT, t *testing.T, _ string, was OrganizationRealm) {
			atSovereign(e, t, moved, map[string]any{"emailVerified": false})
			waits(e, t, was)
			atSovereign(e, t, moved, map[string]any{"emailVerified": true})
		},
		"an account switched off by hand": func(e *orgRealmIT, t *testing.T, slug string, was OrganizationRealm) {
			id := e.account(t, slug, itOwner).ID
			e.in(slug).edit("users/"+id, func(u map[string]any) { u["enabled"] = false })
			waits(e, t, was)
			e.ensure(OrganizationRealm{Slug: slug, Members: []RealmMember{was.Members[0], {Email: moved, Group: realmGroupAdmins}}})
			if back := e.account(t, slug, moved); back.ID != id || back.Enabled || len(back.Attributes[setAsideAttribute])+len(back.Attributes[offBeforeAttribute]) > 0 {
				t.Errorf("the account came back as %+v, want it off still", back)
			}
			e.in(slug).edit("users/"+id, func(u map[string]any) { u["enabled"] = true })
		},
		"an account for the new address": func(e *orgRealmIT, _ *testing.T, slug string, _ OrganizationRealm) {
			account := e.personOf(moved, moved, true)
			account["attributes"] = map[string]any{organizationAttribute: []string{slug}}
			e.in(slug).raw(http.MethodPost, "users", account)
		},
	} {
		t.Run(name, func(t *testing.T) {
			e := newOrgRealmIT(t)
			const slug = "it-newaddress"
			e.drop(slug)
			dev := RealmMember{Email: itDev, Group: realmGroupOps}
			was := OrganizationRealm{Slug: slug, Members: []RealmMember{dev, {Email: itOwner, Group: realmGroupAdmins}}}
			e.ensure(was)
			e.blog(t, slug)
			e.in(e.sovereign).raw(http.MethodPost, "users", e.personOf("first", itOwner, true))
			before, _ := e.signIn(t, slug, "blog", "blog-test", "first", itPassword)
			if before["sub"] == nil {
				t.Fatal("precondition: the owner does not sign in")
			}
			e.in(e.sovereign).edit("users/"+mustUser(t, e, itOwner).ID, func(u map[string]any) { u["email"] = moved })
			if between != nil {
				between(e, t, slug, was)
			}
			now := OrganizationRealm{Slug: slug, Members: []RealmMember{dev, {Email: moved, Group: realmGroupAdmins}}}
			e.ensure(now)
			e.settled(now)
			claims, page := e.signIn(t, slug, "blog", "blog-test", "first", itPassword)
			if claims["sub"] != before["sub"] || claims["email"] != moved || !sameGroups(claims["groups"], realmGroupAdmins) {
				t.Errorf("signed in as %v %v with %v, want the account %v: %.300s", claims["sub"], claims["email"], claims["groups"], before["sub"], page)
			}
			if _, found := e.userOf(slug, itOwner); found {
				t.Error("an account with the old address stands")
			}
			e.settled(now)
		})
	}
}
