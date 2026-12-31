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
// on no Organization's realm could be made, kept or removed.
func TestIntegrationManyOrganizations(t *testing.T) {
	e := newOrgRealmITOf(t, orgRealmSetup{masterClient: chartMasterClient(t), limit: 8 * time.Minute})
	const slug, owner, many = "it-one-more", "owner@acme.example", 140
	e.person(owner, itPassword)
	e.drop(slug)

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
		if err := each(func(realm string) error { return call(context.Background(), http.MethodDelete, realm, nil) }); err != nil {
			t.Logf("the realms of this test are not all removed: %v", err)
		}
	})
	began := time.Now()
	if err := each(func(realm string) error {
		return call(e.ctx, http.MethodPost, "", map[string]any{"realm": realm, "enabled": true})
	}); err != nil {
		t.Fatalf("a realm could not be made: %v", err)
	}
	tok, err := m.serviceAccountToken(e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("%d realms, made in %s: a token of %d bytes", many, time.Since(began).Round(time.Second), len(tok))

	want := OrganizationRealm{Slug: slug, Members: []RealmMember{{Email: owner, Group: realmGroupAdmins}}}
	e.ensure(want)
	e.settled(want)
	e.blog(t, slug)
	if groups, in := e.signsIn(t, slug, owner, itPassword); !in || fmt.Sprint(groups) != "["+realmGroupAdmins+"]" {
		t.Errorf("the owner of one Organization more: signed in %v with %v", in, groups)
	}
	if err := e.realms.DeleteRealm(e.ctx, slug); err != nil {
		t.Fatalf("the realm could not be removed: %v", err)
	}
	if code, _ := itCall(e.ctx, t, http.MethodGet, e.addr+"/realms/"+slug, "", nil); code != http.StatusNotFound {
		t.Errorf("the removed realm answers %d", code)
	}
}
