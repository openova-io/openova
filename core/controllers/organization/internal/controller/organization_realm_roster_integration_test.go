package controller

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
)

// membershipCut fails the requests of one method that place an account in a
// group or take it out, as a connection that breaks between the two does.
type membershipCut struct {
	method string
	hits   int
}

func (c *membershipCut) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Method == c.method && strings.Contains(r.URL.Path, "/users/") && strings.Contains(r.URL.Path, "/groups/") {
		c.hits++
		return nil, errors.New("the connection broke")
	}
	return http.DefaultTransport.RoundTrip(r)
}

// TestIntegrationRosterAfterACut: a change of role that is cut between the two
// groups leaves nobody without a group, says so, and does not keep the person
// in the realm after leaving the Organization.
func TestIntegrationRosterAfterACut(t *testing.T) {
	e := newOrgRealmIT(t)
	const slug, owner, dev = "it-acme-cut", "owner@acme.example", "dev@acme.example"
	e.drop(slug)
	e.person(owner, itPassword)
	e.person(dev, itPassword)
	roster := func(devGroup string) OrganizationRealm {
		want := OrganizationRealm{Slug: slug, Members: []RealmMember{{Email: owner, Group: realmGroupAdmins}}}
		if devGroup != "" {
			want.Members = append(want.Members, RealmMember{Email: dev, Group: devGroup})
		}
		return want
	}
	e.ensure(roster(realmGroupOps))
	e.blog(t, slug)
	// Everybody who stays has signed in: nobody's new account can be the leaver's,
	// so whoever leaves is deleted and not set aside.
	if _, in := e.signsIn(t, slug, owner, itPassword); !in {
		t.Fatal("precondition: the owner cannot sign in")
	}

	for _, c := range []struct{ method, holds string }{
		{http.MethodPut, realmGroupOps},
		{http.MethodDelete, realmGroupOps + realmGroupViewers},
	} {
		t.Run(c.method, func(t *testing.T) {
			e.ensure(roster(realmGroupOps))
			if groups, in := e.signsIn(t, slug, dev, itPassword); !in || fmt.Sprint(groups) != "["+realmGroupOps+"]" {
				t.Fatalf("precondition: signed in %v with %v", in, groups)
			}
			before, _ := e.userOf(slug, dev)

			cut := &membershipCut{method: c.method}
			e.realms.master.http.Transport = cut
			_, err := e.realms.EnsureRealm(e.ctx, roster(realmGroupViewers))
			e.realms.master.http.Transport = nil
			if cut.hits == 0 {
				t.Fatal("precondition: the change of role was not cut")
			}
			if err == nil {
				t.Error("the realm was reported as kept although a write failed")
			}
			if got := e.groupsOf(slug)[dev]; got != c.holds {
				t.Errorf("after the cut the person is in %q, want %q", got, c.holds)
			}

			// The person leaves the Organization before any pass finished the change.
			e.ensure(roster(""))
			e.settled(roster(""))
			if groups, in := e.signsIn(t, slug, dev, itPassword); in {
				t.Errorf("a person who left the Organization signs in with %v", groups)
			}

			// Back on the roster, the person is a new account of the realm with
			// the role given now.
			e.ensure(roster(realmGroupViewers))
			if groups, in := e.signsIn(t, slug, dev, itPassword); !in || fmt.Sprint(groups) != "["+realmGroupViewers+"]" {
				t.Errorf("a person who came back: signed in %v with %v", in, groups)
			}
			if after, found := e.userOf(slug, dev); !found || after.ID == before.ID {
				t.Errorf("a person who came back has the account of before: %v", found)
			}
		})
	}
}
