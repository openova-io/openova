package controller

import (
	"fmt"
	"maps"
	"net/http"
	"slices"
	"testing"
)

// TestIntegrationRealmCreatorRights: what Keycloak holds for the client that
// makes the Organizations' realms. The one right given to it is create-realm,
// whatever it has made. Beside it stands the administration of the realms it
// made itself, which Keycloak adds with each one and which ends with the realm;
// a realm that somebody else made is never among them, and the client can
// neither widen nor pass on what it holds.
func TestIntegrationRealmCreatorRights(t *testing.T) {
	e := newOrgRealmITOf(t, orgRealmSetup{masterClient: chartMasterClient(t)})
	const first, second, foreign = "it-first", "it-second", "it-foreign"
	itRealm(e.ctx, t, e.admin, foreign)
	own := e.accountOf("master", e.realms.master.saID)
	master := e.in("master")
	holds := func() (given, administers []string) {
		t.Helper()
		var held struct {
			Realm []struct {
				Name string `json:"name"`
			} `json:"realmMappings"`
			Clients map[string]any `json:"clientMappings"`
		}
		master.get("users/"+own+"/role-mappings", &held)
		for _, r := range held.Realm {
			given = append(given, r.Name)
		}
		slices.Sort(given)
		return given, slices.Sorted(maps.Keys(held.Clients))
	}
	check := func(when string, want ...string) {
		t.Helper()
		given, administers := holds()
		t.Logf("%s: given %v, administers %v", when, given, administers)
		if fmt.Sprint(given) != "[create-realm default-roles-master]" {
			t.Errorf("%s: the client is given %v, want create-realm beside Keycloak's default", when, given)
		}
		if !slices.Equal(administers, want) {
			t.Errorf("%s: the client administers %v, want %v", when, administers, want)
		}
	}

	check("no Organization")
	members := []RealmMember{{Email: itOwner, Group: realmGroupAdmins}}
	for _, slug := range []string{first, second} {
		e.drop(slug)
		e.ensure(OrganizationRealm{Slug: slug, Members: members})
	}
	check("two Organizations", first+"-realm", second+"-realm")

	var admin map[string]any
	master.get("roles/admin", &admin)
	foreignAdmin := master.id("clients?clientId=" + foreign + "-realm")
	madeAdmin := master.id("clients?clientId=" + first + "-realm")
	var manageForeign, manageMade map[string]any
	master.get("clients/"+foreignAdmin+"/roles/manage-realm", &manageForeign)
	master.get("clients/"+madeAdmin+"/roles/manage-realm", &manageMade)
	tok, err := e.realms.master.serviceAccountToken(e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		method, path string
		in           any
	}{
		{http.MethodGet, "master/users/" + own + "/role-mappings", nil},
		{http.MethodPost, "master/users/" + own + "/role-mappings/realm", []any{admin}},
		{http.MethodPost, "master/users/" + own + "/role-mappings/clients/" + foreignAdmin, []any{manageForeign}},
		{http.MethodDelete, "master/users/" + own + "/role-mappings/clients/" + madeAdmin, []any{manageMade}},
		{http.MethodGet, foreign + "/users", nil},
		{http.MethodGet, foreign + "/clients", nil},
		{http.MethodPut, foreign, map[string]any{"enabled": false}},
		{http.MethodDelete, foreign, nil},
	} {
		if _, err := e.realms.master.adminDo(e.ctx, tok, c.method, c.path, c.in); !hasStatus(err, http.StatusForbidden) {
			t.Errorf("%s %s: want 403, got %v", c.method, c.path, err)
		}
	}

	if err := e.realms.DeleteRealm(e.ctx, first); err != nil {
		t.Fatal(err)
	}
	check("the first Organization is gone", second+"-realm")
}
