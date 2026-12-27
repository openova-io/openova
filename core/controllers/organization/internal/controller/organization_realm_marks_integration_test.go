package controller

import (
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net/http"
	"net/url"
	"strings"
	"testing"
)

const (
	itOwner    = "owner@marks.example"
	itDev      = "dev@marks.example"
	itLeaver   = "leaver@marks.example"
	itCustomer = "customer@bank.example"
)

// edit reads one object of the realm, changes it and writes the whole back.
func (a itAdmin) edit(path string, change func(map[string]any)) {
	a.t.Helper()
	var object map[string]any
	a.get(path, &object)
	change(object)
	a.raw(http.MethodPut, path, object)
}

// account is the one account of the realm with the address, with its
// attributes as an administrator sees them.
func (e *orgRealmIT) account(t *testing.T, realm, email string) kcUser {
	t.Helper()
	u, found := e.userOf(realm, email)
	if !found {
		t.Fatalf("realm %s has no account of %s", realm, email)
	}
	var full kcUser
	e.in(realm).get("users/"+u.ID, &full)
	return full
}

// joinsGroup puts an account into a member group, as somebody with the realm's
// administration can.
func (e *orgRealmIT) joinsGroup(realm, userID, group string) {
	e.t.Helper()
	var groups []kcGroup
	e.in(realm).get("groups", &groups)
	for _, g := range groups {
		if g.Name == group {
			e.in(realm).raw(http.MethodPut, "users/"+userID+"/groups/"+g.ID, nil)
			return
		}
	}
	e.t.Fatalf("realm %s has no group %s", realm, group)
}

// ownAccount is what the person of the account sees and may change of it: the
// account page's own read and write, with the person's own token.
func (e *orgRealmIT) ownAccount(t *testing.T, realm, email string) (read string, write func(attributes map[string]any) int) {
	t.Helper()
	at := e.addr + "/realms/" + url.PathEscape(realm)
	resp, err := http.PostForm(at+"/protocol/openid-connect/token", url.Values{
		"grant_type": {"password"}, "client_id": {itSelfClient}, "scope": {"openid"},
		"username": {email}, "password": {itPassword},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	var token struct {
		AccessToken string `json:"access_token"`
		Error       string `json:"error_description"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&token); err != nil || token.AccessToken == "" {
		t.Fatalf("%s got no token: %d %s %v", email, resp.StatusCode, token.Error, err)
	}
	req, err := http.NewRequestWithContext(e.ctx, http.MethodGet, at+"/account", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+token.AccessToken)
	req.Header.Set("Accept", "application/json") // without it Keycloak answers the page
	own, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = own.Body.Close() }()
	body, err := io.ReadAll(own.Body)
	if err != nil || own.StatusCode != http.StatusOK || !strings.Contains(string(body), email) {
		t.Fatalf("%s cannot read the own account: %d %s %v", email, own.StatusCode, body, err)
	}
	return string(body), func(attributes map[string]any) int {
		code, _ := itCall(e.ctx, t, http.MethodPost, at+"/account", token.AccessToken, map[string]any{
			"username": email, "email": email, "firstName": "Example", "lastName": "Person", "attributes": attributes,
		})
		return code
	}
}

func hasMark(u kcUser, slug string) bool {
	return len(u.Attributes[organizationAttribute]) == 1 && u.Attributes[organizationAttribute][0] == slug
}

// TestIntegrationCustomersOfTheRealm: the customers of an Organization's own
// applications have their accounts in its realm. The roster is not about them:
// no pass removes one, none becomes a member, and nobody can give the own
// account the mark of a member or take it off.
func TestIntegrationCustomersOfTheRealm(t *testing.T) {
	e := newOrgRealmIT(t)
	const slug, second = "it-customers", "second@bank.example"
	e.drop(slug)
	want := OrganizationRealm{Slug: slug, Members: []RealmMember{
		{Email: itOwner, Group: realmGroupAdmins}, {Email: itLeaver, Group: realmGroupOps},
	}}
	e.ensure(want)
	e.personIn(slug, itCustomer, itPassword)
	e.personIn(slug, second, itPassword)
	customer, inGroup := e.account(t, slug, itCustomer), e.account(t, slug, second)
	e.joinsGroup(slug, inGroup.ID, realmGroupAdmins)

	e.ensure(want)
	if got := e.account(t, slug, itCustomer); got.ID != customer.ID {
		t.Errorf("the customer has another account: %s, was %s", got.ID, customer.ID)
	}
	if got := e.account(t, slug, second); got.ID != inGroup.ID {
		t.Errorf("the customer in a member group has another account: %s, was %s", got.ID, inGroup.ID)
	}
	if got, members := e.groupsOf(slug), map[string]string{itOwner: realmGroupAdmins, itLeaver: realmGroupOps}; !maps.Equal(got, members) {
		t.Errorf("the member groups hold %v, want %v", got, members)
	}
	e.settled(want)

	e.in(slug).raw(http.MethodPost, "clients", map[string]any{"clientId": itSelfClient, "publicClient": true, "directAccessGrantsEnabled": true})
	// Keycloak may refuse the write or drop the attribute; what counts is what
	// an administrator reads afterwards.
	_, write := e.ownAccount(t, slug, itCustomer)
	t.Logf("a customer writes the mark: %d", write(map[string]any{organizationAttribute: []string{slug}}))
	if got := e.account(t, slug, itCustomer); len(got.Attributes[organizationAttribute]) > 0 {
		t.Errorf("a customer gave the own account the mark of a member: %+v", got)
	}
	owner := e.account(t, slug, itOwner)
	e.in(slug).edit("users/"+owner.ID, func(u map[string]any) {
		u["firstName"], u["lastName"] = "Example", "Person"
		u["credentials"] = []any{map[string]any{"type": "password", "value": itPassword, "temporary": false}}
	})
	read, write := e.ownAccount(t, slug, itOwner)
	if strings.Contains(read, organizationAttribute) {
		t.Errorf("a member reads the mark on the own account: %s", read)
	}
	t.Logf("a member takes the mark off: %d and %d", write(map[string]any{organizationAttribute: []string{}}), write(map[string]any{}))
	if got := e.account(t, slug, itOwner); !hasMark(got, slug) {
		t.Errorf("a member took the mark off the own account: %+v", got)
	}

	// A customer's address becomes an owner's: the account is not adopted, and
	// everybody else is served.
	want.Members = []RealmMember{
		{Email: itOwner, Group: realmGroupAdmins}, {Email: itCustomer, Group: realmGroupAdmins}, {Email: itDev, Group: realmGroupOps},
	}
	if _, err := e.realms.EnsureRealm(e.ctx, want); !errors.Is(err, errAddressTaken) || !strings.Contains(err.Error(), itCustomer) {
		t.Errorf("a customer's account was taken for the owner's: %v", err)
	}
	if got, members := e.groupsOf(slug), map[string]string{itOwner: realmGroupAdmins, itDev: realmGroupOps}; !maps.Equal(got, members) {
		t.Errorf("the member groups hold %v, want %v", got, members)
	}
	if u, found := e.userOf(slug, itLeaver); found {
		t.Errorf("the account of a person who left is still there: %+v", u)
	}
	if got := e.account(t, slug, itCustomer); got.ID != customer.ID {
		t.Errorf("the customer has another account: %s, was %s", got.ID, customer.ID)
	}
}

// TestIntegrationRealmFromBeforeTheMark: a realm made before the mark existed
// carries it nowhere. There the member groups say once who was made a member;
// from then on the mark does.
func TestIntegrationRealmFromBeforeTheMark(t *testing.T) {
	e := newOrgRealmIT(t)
	const slug = "it-beforemark"
	e.drop(slug)
	all := []RealmMember{{Email: itOwner, Group: realmGroupAdmins}, {Email: itDev, Group: realmGroupOps}, {Email: itLeaver, Group: realmGroupOps}}
	e.ensure(OrganizationRealm{Slug: slug, Members: all})

	a := e.in(slug)
	before := map[string]string{}
	for _, m := range all {
		u := e.account(t, slug, m.Email)
		before[m.Email] = u.ID
		a.edit("users/"+u.ID, func(u map[string]any) { u["attributes"] = map[string]any{} })
	}
	a.edit("users/profile", func(profile map[string]any) {
		attributes, _ := profile["attributes"].([]any)
		var others []any
		for _, one := range attributes {
			if attribute, _ := one.(map[string]any); attribute["name"] != organizationAttribute {
				others = append(others, one)
			}
		}
		profile["attributes"] = append(others, map[string]any{"name": "loyalty", "permissions": map[string]any{"view": []string{"admin"}, "edit": []string{"admin"}}})
	})
	a.edit("", func(realm map[string]any) { delete(realm["attributes"].(map[string]any), organizationAttribute) })
	realmMark := func() any {
		var realm struct {
			Attributes map[string]any `json:"attributes"`
		}
		a.get("", &realm)
		return realm.Attributes[organizationAttribute]
	}
	if u := e.account(t, slug, itOwner); realmMark() != nil || len(u.Attributes) > 0 {
		t.Fatalf("precondition: the realm still carries the mark: %v %+v", realmMark(), u)
	}
	e.personIn(slug, itCustomer, itPassword)
	customer := e.account(t, slug, itCustomer)
	a.edit("users/"+customer.ID, func(u map[string]any) { u["attributes"] = map[string]any{"loyalty": []string{"gold"}} })

	want := OrganizationRealm{Slug: slug, Members: all[:2]}
	e.ensure(want)
	for _, m := range want.Members {
		if u := e.account(t, slug, m.Email); u.ID != before[m.Email] || !hasMark(u, slug) {
			t.Errorf("%s: account %s with %v, want the earlier account %s with the mark", m.Email, u.ID, u.Attributes, before[m.Email])
		}
	}
	if u, found := e.userOf(slug, itLeaver); found {
		t.Errorf("the account of a person who left is still there: %+v", u)
	}
	if u := e.account(t, slug, itCustomer); u.ID != customer.ID || len(u.Attributes["loyalty"]) != 1 || len(u.Attributes[organizationAttribute]) > 0 {
		t.Errorf("the customer's account was changed: %+v", u)
	}
	if got := realmMark(); got != slug {
		t.Errorf("the realm carries the mark %v, want %s", got, slug)
	}
	e.settled(want)

	// The member groups say nothing more now.
	e.joinsGroup(slug, customer.ID, realmGroupViewers)
	e.ensure(want)
	if u := e.account(t, slug, itCustomer); u.ID != customer.ID {
		t.Errorf("the customer has another account: %s, was %s", u.ID, customer.ID)
	}
	if got, members := e.groupsOf(slug), map[string]string{itOwner: realmGroupAdmins, itDev: realmGroupOps}; !maps.Equal(got, members) {
		t.Errorf("the member groups hold %v, want %v", got, members)
	}
}

// TestIntegrationRefusedOwnerHoldsNoRemoval: one owner's address is not proven
// in the Sovereign's realm. Whoever left the roster is out of the applications
// all the same, and an owner named after the refused one gets in.
func TestIntegrationRefusedOwnerHoldsNoRemoval(t *testing.T) {
	e := newOrgRealmIT(t)
	const slug, later = "it-refusedowner", "zoe@marks.example"
	e.drop(slug)
	sov := e.in(e.sovereign)
	for _, email := range []string{itOwner, itLeaver, later} {
		e.person(email, itPassword)
	}
	sov.raw(http.MethodPost, "groups", map[string]any{"name": slug})
	var groups []kcGroup
	sov.get("groups?exact=true&search="+slug, &groups)
	// pass does what the reconciler does with the two realms, in its order.
	pass := func(emails ...string) error {
		members := make([]RealmMember, 0, len(emails))
		for _, email := range emails {
			members = append(members, RealmMember{Email: email, Group: realmGroupAdmins})
		}
		err := e.realms.sovereign.EnsureGroupMembers(e.ctx, groups[0].ID, emails)
		e.ensure(OrganizationRealm{Slug: slug, Members: rosterAfter(members, err)})
		return err
	}
	if err := pass(itOwner, itLeaver); err != nil {
		t.Fatal(err)
	}
	e.blog(t, slug)
	if _, in := e.signsIn(t, slug, itLeaver, itPassword); !in {
		t.Fatal("precondition: the owner who will leave cannot sign in")
	}

	proves := func(proven bool) {
		sov.edit("users/"+e.account(t, e.sovereign, itOwner).ID, func(u map[string]any) { u["emailVerified"] = proven })
	}
	proves(false)
	if err := pass(itOwner, later); !errors.Is(err, errAddressNotProven) || !strings.Contains(err.Error(), itOwner) {
		t.Fatalf("the unproven address was not refused: %v", err)
	}
	if groups, in := e.signsIn(t, slug, itLeaver, itPassword); in {
		t.Errorf("a person who left the roster still signs in with %v", groups)
	}
	if groups, in := e.signsIn(t, slug, itOwner, itPassword); in {
		t.Errorf("the refused owner signs in with %v", groups)
	}
	if _, in := e.signsIn(t, slug, later, itPassword); !in {
		t.Error("the owner named after the refused one cannot sign in")
	}

	proves(true)
	if err := pass(itOwner, later); err != nil {
		t.Fatal(err)
	}
	if _, in := e.signsIn(t, slug, itOwner, itPassword); !in {
		t.Error("the owner cannot sign in after the address was proven")
	}
}

// TestIntegrationPlatformRealmsAreNoOrganizations: an Organization with the
// name of a realm of the platform gets no realm, and its deletion takes none.
func TestIntegrationPlatformRealmsAreNoOrganizations(t *testing.T) {
	e := newOrgRealmIT(t)
	e.person(itOwner, itPassword)
	for _, name := range []string{"master", e.sovereign} {
		if _, err := e.realms.EnsureRealm(e.ctx, OrganizationRealm{Slug: name}); !errors.Is(err, errReservedRealm) {
			t.Errorf("EnsureRealm(%s): %v", name, err)
		}
		if err := e.realms.DeleteRealm(e.ctx, name); err != nil {
			t.Errorf("DeleteRealm(%s): %v", name, err)
		}
		var realm map[string]any
		e.in(name).get("", &realm)
		if realm["realm"] != name {
			t.Errorf("realm %s is gone: %v", name, realm["realm"])
		}
	}
	e.account(t, e.sovereign, itOwner)

	// A realm that somebody else made is neither taken over nor deleted.
	foreign := e.sovereign + "-foreign"
	itRealm(e.ctx, t, e.admin, foreign)
	if _, err := e.realms.EnsureRealm(e.ctx, OrganizationRealm{Slug: foreign}); err == nil {
		t.Error("a realm of another administrator was taken over")
	}
	if err := e.realms.DeleteRealm(e.ctx, foreign); err == nil {
		t.Error("the deletion of a realm of another administrator was reported as done")
	}
	e.in(foreign).get("users/count", new(int))
}
