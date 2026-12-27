package controller

import (
	"net/http"
	"net/url"
	"testing"
)

// TestIntegrationAMemberIsMatchedByTheAddress: at a first sign-in the realm
// matches a person to a member's account by the verified address alone. The user
// name a person has in the Sovereign's realm, which a company's own sign-in
// service may have chosen, says nothing.
func TestIntegrationAMemberIsMatchedByTheAddress(t *testing.T) {
	e := newOrgRealmIT(t)
	const slug, company, companySecret, colleague = "it-byaddress", "it-byaddress-company", "company-test", "colleague@company.example"
	e.drop(slug)
	want := OrganizationRealm{Slug: slug, Members: []RealmMember{{Email: itOwner, Group: realmGroupAdmins}, {Email: itDev, Group: realmGroupOps}}}
	e.ensure(want)
	e.blog(t, slug)
	password := []any{map[string]any{"type": "password", "value": itPassword, "temporary": false}}
	person := func(username, email string) map[string]any {
		return map[string]any{"username": username, "email": email, "emailVerified": email != "", "enabled": true,
			"firstName": "Example", "lastName": "Person", "credentials": password}
	}
	sov := e.in(e.sovereign)
	owner := e.account(t, slug, itOwner)

	t.Run("a member whose user name is not the address gets the member's account", func(t *testing.T) {
		sov.raw(http.MethodPost, "users", person("owner-of-the-shop", itOwner))
		for range 2 {
			if groups, in := e.signsIn(t, slug, itOwner, itPassword); !in || !sameGroups(groups, realmGroupAdmins) {
				t.Fatalf("the owner signs in: %v with %v", in, groups)
			}
			if got := e.account(t, slug, itOwner); got.ID != owner.ID {
				t.Fatalf("the owner has another account: %s, was %s", got.ID, owner.ID)
			}
			e.settled(want)
		}
	})

	t.Run("an account without an address is nobody's", func(t *testing.T) {
		sov.raw(http.MethodPost, "users", person(itDev, ""))
		if claims, _ := e.signIn(t, slug, "blog", "blog-test", itDev, itPassword); claims != nil {
			t.Errorf("signed in with %v", claims)
		}
		if u, found := e.userOf(e.sovereign, itDev); found {
			t.Errorf("precondition: the account has an address: %+v", u)
		}
	})

	t.Run("the rule comes back at the next pass", func(t *testing.T) {
		a := e.in(slug)
		const path = "identity-provider/instances/" + brokerAlias + "/mappers"
		read := func() map[string]any {
			var mappers []map[string]any
			a.get(path, &mappers)
			if len(mappers) != 1 {
				t.Fatalf("the broker has %d mappers, want one", len(mappers))
			}
			return mappers[0]
		}
		first := read()
		a.edit(path+"/"+text(first["id"]), func(m map[string]any) {
			m["config"].(map[string]any)["template"] = "${CLAIM.preferred_username}"
		})
		e.ensure(want)
		if got := read()["config"].(map[string]any)["template"]; got != "${CLAIM.email}" {
			t.Errorf("a changed rule stays: %v", got)
		}
		// The same as a realm from before the rule.
		a.raw(http.MethodDelete, path+"/"+text(first["id"]), nil)
		e.ensure(want)
		if got := read()["config"].(map[string]any)["template"]; got != "${CLAIM.email}" {
			t.Errorf("a removed rule did not come back: %v", got)
		}
		e.settled(want)
	})

	t.Run("a company's person with a member's address as user name gets nothing", func(t *testing.T) {
		// it-byaddress-new has no sign-in yet: every member's account is unlinked.
		const fresh = "it-byaddress-new"
		e.drop(fresh)
		members := OrganizationRealm{Slug: fresh, Members: want.Members}
		e.ensure(members)
		e.blog(t, fresh)
		itRealm(e.ctx, t, e.admin, company)
		c := e.in(company)
		c.raw(http.MethodPost, "users", person(itOwner, colleague))
		c.raw(http.MethodPost, "clients", map[string]any{"clientId": "sovereign", "secret": companySecret, "publicClient": false, "redirectUris": []string{"*"}})
		at := e.addr + "/realms/" + url.PathEscape(company)
		sov.raw(http.MethodPost, "identity-provider/instances", map[string]any{
			"alias": "company", "providerId": "oidc", "enabled": true, "firstBrokerLoginFlowAlias": "first broker login",
			"config": map[string]any{
				"clientId": "sovereign", "clientSecret": companySecret, "clientAuthMethod": "client_secret_post",
				"defaultScope": "openid profile email", "validateSignature": "true", "useJwksUrl": "true", "syncMode": "IMPORT",
				"issuer": at, "authorizationUrl": at + "/protocol/openid-connect/auth",
				"tokenUrl": at + "/protocol/openid-connect/token", "jwksUrl": at + "/protocol/openid-connect/certs",
			},
		})
		var steps []map[string]any
		sov.get("authentication/flows/browser/executions", &steps)
		for _, step := range steps {
			if text(step["providerId"]) == "identity-provider-redirector" {
				sov.raw(http.MethodPost, "authentication/executions/"+text(step["id"])+"/config",
					map[string]any{"alias": "company", "config": map[string]any{"defaultProvider": "company"}})
			}
		}
		e.signInRealm = company
		if claims, _ := e.signIn(t, fresh, "blog", "blog-test", colleague, itPassword); claims != nil {
			t.Errorf("signed in with %v", claims)
		}
		if _, found := e.userOf(e.sovereign, colleague); !found {
			t.Error("precondition: the company's sign-in did not reach the Sovereign's realm")
		}
		for _, m := range members.Members {
			u := e.account(t, fresh, m.Email)
			if links := string(e.in(fresh).raw(http.MethodGet, "users/"+u.ID+"/federated-identity", nil)); links != "[]" {
				t.Errorf("the account of %s is linked: %s", m.Email, links)
			}
		}
		e.settled(members)
	})
}

func sameGroups(claim any, group string) bool {
	groups, _ := claim.([]any)
	return len(groups) == 1 && groups[0] == group
}
