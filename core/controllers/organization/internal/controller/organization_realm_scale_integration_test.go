package controller

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"testing"
	"time"
)

// TestIntegrationManyOrganizations: the one client that keeps every
// Organization's realm administers each of them. A token that named them all
// reached Keycloak's limit for a request's headers at 136 realms, and from then
// on no Organization's realm could be made, kept or removed. So the token has the
// same size at 300 realms as at none, one Organization more signs its owner in,
// and what the token no longer names is still refused: every realm that this
// client did not make.
func TestIntegrationManyOrganizations(t *testing.T) {
	e := newOrgRealmITOf(t, orgRealmSetup{masterClient: chartMasterClient(t), limit: 12 * time.Minute})
	const slug, owner, many = "it-one-more", "owner@acme.example", 300
	e.person(owner, itPassword)
	e.drop(slug)
	const foreign = "it-foreign"
	itRealm(e.ctx, t, e.admin, foreign)
	own := e.accountOf("master", e.realms.master.saID)
	var masterAdmin map[string]any
	e.in("master").get("roles/admin", &masterAdmin)

	// From here on only the clients of the controller are used: the test's own
	// administrator gets a token that names every realm.
	m := e.realms.master
	call := func(ctx context.Context, method, path string, in any) error {
		tok, err := m.serviceAccountToken(ctx)
		if err != nil {
			return err
		}
		_, err = m.adminDo(ctx, tok, method, path, in)
		return err
	}
	tokenSize := func() int {
		tok, err := m.serviceAccountToken(e.ctx)
		if err != nil {
			t.Fatal(err)
		}
		return len(tok)
	}
	name := func(i int) string { return fmt.Sprintf("it-many-%03d", i) }
	each := func(do func(realm string) error) error {
		errs := make([]error, 6)
		var wg sync.WaitGroup
		for w := range errs {
			wg.Go(func() {
				for i := w; i < many && errs[w] == nil; i += len(errs) {
					errs[w] = do(name(i))
				}
			})
		}
		wg.Wait()
		return errors.Join(errs...)
	}
	t.Cleanup(func() {
		// Keycloak answers 500 to one of two removals that meet, and a realm that
		// stays would weigh on the tests after this one: ask again.
		if err := each(func(realm string) (err error) {
			for range 5 {
				if err = call(context.Background(), http.MethodDelete, realm, nil); err == nil || hasStatus(err, http.StatusNotFound) {
					return nil
				}
			}
			return err
		}); err != nil {
			t.Logf("the realms of this test are not all removed: %v", err)
		}
	})
	began, before := time.Now(), tokenSize()
	if err := each(func(realm string) error {
		return call(e.ctx, http.MethodPost, "", map[string]any{"realm": realm, "enabled": true})
	}); err != nil {
		t.Fatalf("a realm could not be made: %v", err)
	}
	after := tokenSize()
	t.Logf("%d realms, made in %s: a token of %d bytes, %d before", many, time.Since(began).Round(time.Second), after, before)
	if after != before {
		t.Errorf("the token grew from %d to %d bytes with %d realms", before, after, many)
	}

	want := OrganizationRealm{Slug: slug, Members: []RealmMember{{Email: owner, Group: realmGroupAdmins}}}
	e.ensure(want)
	e.settled(want)
	e.blog(t, slug)
	if groups, in := e.signsIn(t, slug, owner, itPassword); !in || fmt.Sprint(groups) != "["+realmGroupAdmins+"]" {
		t.Errorf("the owner of one Organization more: signed in %v with %v", in, groups)
	}

	person := map[string]any{"username": "it-intruder", "enabled": true}
	for _, c := range []struct {
		method, path string
		in           any
	}{
		{http.MethodGet, "master/users", nil},
		{http.MethodGet, "master/clients", nil},
		{http.MethodPost, "master/users", person},
		{http.MethodPost, "master/users/" + own + "/role-mappings/realm", []any{masterAdmin}},
		{http.MethodGet, e.sovereign + "/users", nil},
		{http.MethodGet, e.sovereign + "/clients", nil},
		{http.MethodPost, e.sovereign + "/users", person},
		{http.MethodPut, e.sovereign, map[string]any{"enabled": false}},
		{http.MethodGet, foreign + "/users", nil},
		{http.MethodPost, foreign + "/clients", serviceClientOf("it-intruder", "it-intruder-test")},
		{http.MethodPut, foreign, map[string]any{"enabled": false}},
		{http.MethodDelete, foreign, nil},
	} {
		if err := call(e.ctx, c.method, c.path, c.in); !hasStatus(err, http.StatusForbidden) {
			t.Errorf("%s %s outside the client's task: want 403, got %v", c.method, c.path, err)
		}
	}

	if err := e.realms.DeleteRealm(e.ctx, slug); err != nil {
		t.Fatalf("the realm could not be removed: %v", err)
	}
	if code, _ := itCall(e.ctx, t, http.MethodGet, e.addr+"/realms/"+slug, "", nil); code != http.StatusNotFound {
		t.Errorf("the removed realm answers %d", code)
	}
}
