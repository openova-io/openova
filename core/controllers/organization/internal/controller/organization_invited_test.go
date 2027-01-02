package controller

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/openova-io/openova/core/controllers/organization/internal/orgapi"
)

// TestAnInvitedPersonHasNoAccountAndNoGroup: the accounts and the groups are
// made of the people who are in.
func TestAnInvitedPersonHasNoAccountAndNoGroup(t *testing.T) {
	org := &orgapi.Organization{Spec: orgapi.OrganizationSpec{Slug: "acme", Owners: []orgapi.OrganizationOwner{
		{Email: "owner@acme.test", Role: "owner"},
		{Email: "invited@acme.test", Role: "admin", InvitedUntil: "2999-12-31"},
		{Email: "in@acme.test", Role: "viewer"},
	}}}
	if got, want := ownerEmails(org), []string{"owner@acme.test", "in@acme.test"}; !reflect.DeepEqual(got, want) {
		t.Errorf("the group is made of %v, want %v", got, want)
	}
	if got, want := realmMembers(org), []RealmMember{{Email: "owner@acme.test", Group: realmGroupAdmins}, {Email: "in@acme.test", Group: realmGroupViewers}}; !reflect.DeepEqual(got, want) {
		t.Errorf("the realm is made of %v, want %v", got, want)
	}
}

// TestEveryProjectionOfTheRosterTakesThePeopleWhoAreIn: no code of this
// controller walks spec.owners itself, which names the invited too.
func TestEveryProjectionOfTheRosterTakesThePeopleWhoAreIn(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil || len(files) == 0 {
		t.Fatal(files, err)
	}
	for _, f := range files {
		raw, err := os.ReadFile(f) //nolint:gosec // G304: a file of this package, found by the glob above.
		if err != nil {
			t.Fatal(err)
		}
		if !strings.HasSuffix(f, "_test.go") && strings.Contains(string(raw), "range org.Spec.Owners") {
			t.Errorf("%s walks org.Spec.Owners; the people who are in are org.Spec.People()", f)
		}
	}
}
