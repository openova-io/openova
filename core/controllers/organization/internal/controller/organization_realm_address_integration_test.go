package controller

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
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
	b, err := os.ReadFile(filepath.Join(folder, "master-realm.json"))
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

	// Only the profile holds that: opened by hand, the change goes through, and
	// the pass over the Organization refuses the account.
	s.raw(http.MethodDelete, "users/"+mustUser(t, e, itVictim).ID, nil)
	setEmailEditors(s, "admin", "user")
	e.refusesTheTakenAddress(t, second)
}

func mustUser(t *testing.T, e *orgRealmIT, email string) kcUser {
	t.Helper()
	user, found := e.userOf(e.sovereign, email)
	if !found {
		t.Fatalf("no account with the address %s", email)
	}
	return user
}
