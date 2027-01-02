package intent

import (
	"context"
	"errors"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"github.com/openova-io/openova/core/services/shared/orgmembers"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/orgroster"
)

const invited = "dev@acme.test"

// lastDayOf is the last day the committed record gives the invited person, and
// whether the record names the person at all.
func lastDayOf(t *testing.T, d Deps) (string, bool) {
	t.Helper()
	people, err := OrganizationPeople(context.Background(), d, "acme", "t-acme")
	if err != nil {
		t.Fatal(err)
	}
	p, found := orgroster.Find(people, invited)
	return p.InvitedUntil, found
}

// withLastDay writes the invited person's last day into the committed record.
func withLastDay(t *testing.T, f *flux, day string) {
	t.Helper()
	obj, _ := orgFileOf(t, f, "acme")
	owners, _, _ := unstructured.NestedSlice(obj.Object, "spec", "owners")
	for _, o := range owners {
		if ownerEntryIs(o, invited) {
			o.(map[string]interface{})[orgroster.InvitedUntilField] = day
		}
	}
	if err := unstructured.SetNestedSlice(obj.Object, owners, "spec", "owners"); err != nil {
		t.Fatal(err)
	}
	putOrgFile(t, f, obj)
}

func day(offset int) string { return time.Now().UTC().AddDate(0, 0, offset).Format(time.DateOnly) }

// An invitation has a last day and gives no grant. Accepting it, on the last
// day too, takes the day away, once, and only then the person has a grant.
func TestAnInvitationGivesNoGrantUntilItIsAccepted(t *testing.T) {
	f, _, d := newTest(t)
	ctx := context.Background()
	putOrgFile(t, f, organization("acme"))
	if out, err := InviteOrganizationMember(ctx, d, "acme", "t-acme", "Dev@Acme.test", "developer", nil, testUser, gitwrite.ViaAPI); err != nil || out.Noop {
		t.Fatalf("invite: %+v, %v", out, err)
	}
	if got, found := lastDayOf(t, d); !found || got != orgmembers.LastDay(time.Now()) {
		t.Fatalf("the last day is %q, %v", got, found)
	}
	grants := func() int {
		obj, _ := orgFileOf(t, f, "acme")
		n := 0
		for _, g := range OwnerGrants(obj) {
			if grantSubject(g) == invited {
				n++
			}
		}
		return n
	}
	if grants() != 0 {
		t.Fatal("an invitation nobody has accepted gives a grant")
	}
	withLastDay(t, f, day(0))
	if out, err := AcceptOrganizationInvitation(ctx, d, "acme", "t-acme", "DEV@acme.test", testUser, gitwrite.ViaAPI); err != nil || out.Noop {
		t.Fatalf("accept on the last day: %+v, %v", out, err)
	}
	wantRoster(t, f, "acme", "owner@acme.test owner", invited+" developer")
	if got, found := lastDayOf(t, d); !found || got != "" || grants() != 1 {
		t.Fatalf("after the acceptance: last day %q, %d grants; want none and one", got, grants())
	}
	n := len(f.Commits())
	if out, err := AcceptOrganizationInvitation(ctx, d, "acme", "t-acme", invited, testUser, gitwrite.ViaAPI); err != nil || !out.Noop || len(f.Commits()) != n {
		t.Fatalf("accept twice: %+v, %v, %d commits more", out, err, len(f.Commits())-n)
	}
	// The Team page's "invite" for a person who is in changes the role alone.
	if _, err := InviteOrganizationMember(ctx, d, "acme", "t-acme", invited, "admin", nil, testUser, gitwrite.ViaAPI); err != nil {
		t.Fatal(err)
	}
	if got, _ := lastDayOf(t, d); got != "" {
		t.Fatalf("a person who is in was invited again, until %q", got)
	}
}

// After its last day an invitation is refused and nothing is written; sent
// again it has a new last day and is accepted.
func TestAnEndedInvitationIsRefusedAndCanBeSentAgain(t *testing.T) {
	f, _, d := newTest(t)
	ctx := context.Background()
	putOrgFile(t, f, organization("acme"))
	invite := func() {
		t.Helper()
		if _, err := InviteOrganizationMember(ctx, d, "acme", "t-acme", invited, "viewer", nil, testUser, gitwrite.ViaAPI); err != nil {
			t.Fatal(err)
		}
	}
	invite()
	for _, until := range []string{day(-1), "", "soon"} {
		withLastDay(t, f, until)
		n := len(f.Commits())
		if _, err := AcceptOrganizationInvitation(ctx, d, "acme", "t-acme", invited, testUser, gitwrite.ViaAPI); !errors.Is(err, ErrInvitationEnded) || len(f.Commits()) != n {
			t.Fatalf("until %q: %v, want ErrInvitationEnded and no commit", until, err)
		}
	}
	withLastDay(t, f, day(-1))
	invite()
	if got, _ := lastDayOf(t, d); got != orgmembers.LastDay(time.Now()) {
		t.Fatalf("sent again, the last day is %q", got)
	}
	if _, err := AcceptOrganizationInvitation(ctx, d, "acme", "t-acme", invited, testUser, gitwrite.ViaAPI); err != nil {
		t.Fatal(err)
	}
}

// An acceptance adds nobody to the record and touches no record but the one of
// the Organization it is for.
func TestAnAcceptanceRefusesWhoeverIsNotInvited(t *testing.T) {
	f, _, d := newTest(t)
	ctx := context.Background()
	putOrgFile(t, f, organization("acme"))
	accept := func(slug, tenantID, email string) error {
		_, err := AcceptOrganizationInvitation(ctx, d, slug, tenantID, email, testUser, gitwrite.ViaAPI)
		return err
	}
	_, people := OrganizationPeople(ctx, d, "acme", "t-other")
	_, nobody := OrganizationPeople(ctx, d, "nobody", "t-nobody")
	for name, c := range map[string]struct{ got, want error }{
		"a stranger":               {accept("acme", "t-acme", "stranger@acme.test"), ErrNotInvited},
		"another Organization":     {accept("acme", "t-other", "owner@acme.test"), ErrNotTheOrganization},
		"an unknown one":           {accept("nobody", "t-nobody", invited), gitwrite.ErrNotFound},
		"no address":               {accept("acme", "t-acme", " "), ErrInvalid},
		"the people of another":    {people, ErrNotTheOrganization},
		"the people of an unknown": {nobody, gitwrite.ErrNotFound},
	} {
		if !errors.Is(c.got, c.want) {
			t.Errorf("%s: %v, want %v", name, c.got, c.want)
		}
	}
	if len(f.Commits()) != 0 {
		t.Fatalf("a refusal committed: %v", commitSummaries(f))
	}
}
