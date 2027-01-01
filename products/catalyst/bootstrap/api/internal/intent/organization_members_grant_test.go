package intent

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
)

// acmeWith is Organization acme with its owner and one more entry for each
// "email role".
func acmeWith(t *testing.T, entries ...string) *unstructured.Unstructured {
	t.Helper()
	obj := organization("acme")
	owners, _, err := unstructured.NestedSlice(obj.Object, "spec", "owners")
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		email, role, _ := strings.Cut(e, " ")
		owners = append(owners, map[string]interface{}{"email": email, "role": role})
	}
	if err := unstructured.SetNestedSlice(obj.Object, owners, "spec", "owners"); err != nil {
		t.Fatal(err)
	}
	return obj
}

// grantsPass is one pass of the controller over Organization acme.
func grantsPass(t *testing.T, f *flux, d Deps) {
	t.Helper()
	org, _ := orgFileOf(t, f, "acme")
	if _, err := CommitOwnerGrants(context.Background(), d, org); err != nil {
		t.Fatalf("the grants of the list: %v", err)
	}
}

// wantGrant asserts whom the grant file with this name lets in, and as what.
func wantGrant(t *testing.T, f *flux, d Deps, name, email, role string) {
	t.Helper()
	obj := scheduleFileAt(t, f, AccessPath(d.FQDN, name))
	if obj == nil {
		t.Fatalf("there is no grant %s: %v", name, commitSummaries(f))
	}
	subject, _, _ := unstructured.NestedString(obj.Object, "spec", "user", "keycloakSubject")
	apps, _, _ := unstructured.NestedSlice(obj.Object, "spec", "applications")
	if len(apps) != 1 || subject != email || apps[0].(map[string]interface{})["role"] != role {
		t.Fatalf("grant %s is of %s with %v, want %s as %s", name, subject, apps, email, role)
	}
}

// Addresses that look alike and addresses with signs a name cannot hold are
// people like any other: each gets a grant of their own, and a removal takes
// the grant of the one who leaves and no other.
func TestMembersWithAlikeOrUnusualAddressesHaveOneGrantEach(t *testing.T) {
	f, _, d := newTest(t)
	ctx := context.Background()
	putOrgFile(t, f, organization("acme"))
	people := []string{"jane.doe@acme.test", "jane_doe@acme.test", "o'brien@acme.test", "owner@acme_test", "m\u00fcller@acme.test"}
	for _, email := range people {
		if _, err := SetOrganizationMember(ctx, d, "acme", "t-acme", email, "viewer", testUser, gitwrite.ViaAPI); err != nil {
			t.Fatalf("%s: %v", email, err)
		}
	}
	grantsPass(t, f, d)
	for _, email := range people {
		wantGrant(t, f, d, ownerGrantName("acme", email), email, "viewer")
	}
	if _, err := RemoveOrganizationMember(ctx, d, "acme", "t-acme", "jane_doe@acme.test", testUser, gitwrite.ViaAPI); err != nil {
		t.Fatal(err)
	}
	grantsPass(t, f, d)
	for _, email := range people {
		if email != "jane_doe@acme.test" {
			wantGrant(t, f, d, ownerGrantName("acme", email), email, "viewer")
		} else if scheduleFileAt(t, f, AccessPath(d.FQDN, ownerGrantName("acme", email))) != nil {
			t.Error("the grant of the removed person stays")
		}
	}
	wantGrant(t, f, d, "acme-owner-at-acme-test", "owner@acme.test", "admin")
}

// No invitation takes over a grant that is not of this owner list.
func TestSetOrganizationMemberRefusesToReplaceAForeignGrant(t *testing.T) {
	other := grant("acme-dev-at-acme-test", "dev@acme.test", "admin")
	other.SetLabels(map[string]string{OrganizationLabel: "acme-dev", OwnerGrantLabel: OwnerGrantValue})
	for by, taken := range map[string]*unstructured.Unstructured{
		"by another Organization": other,
		"by a grant of a person":  grant("acme-dev-at-acme-test", "dev@acme.test", "admin"),
	} {
		t.Run(by, func(t *testing.T) {
			f, _, d := newTest(t)
			putOrgFile(t, f, organization("acme"))
			putGrant(t, f, d, taken)
			_, err := SetOrganizationMember(context.Background(), d, "acme", "t-acme", "dev@acme.test", "viewer", testUser, gitwrite.ViaAPI)
			var refused *MemberGrantError
			if !errors.As(err, &refused) || !strings.Contains(refused.Detail, "dev@acme.test") {
				t.Fatalf("%v, want a refusal that names the address", err)
			}
			if len(f.Commits()) != 0 {
				t.Fatalf("a refusal committed: %v", commitSummaries(f))
			}
		})
	}
}

func putGrant(t *testing.T, f *flux, d Deps, g *unstructured.Unstructured) {
	t.Helper()
	b, err := Serialize(g)
	if err != nil {
		t.Fatal(err)
	}
	f.Put(OfferRepo, AccessPath(d.FQDN, g.GetName()), b)
}

// A grant written under an earlier rule of the names goes with the removal too.
func TestRemoveOrganizationMemberDeletesAGrantUnderAnEarlierName(t *testing.T) {
	f, _, d := newTest(t)
	putOrgFile(t, f, acmeWith(t, "jane_doe@acme.test viewer"))
	old := grant("acme-jane-doe-at-acme-test", "Jane_Doe@acme.test", "viewer")
	old.SetLabels(map[string]string{OrganizationLabel: "acme", OwnerGrantLabel: OwnerGrantValue})
	putGrant(t, f, d, old)
	if _, err := RemoveOrganizationMember(context.Background(), d, "acme", "t-acme", "jane_doe@acme.test", testUser, gitwrite.ViaAPI); err != nil {
		t.Fatal(err)
	}
	if scheduleFileAt(t, f, AccessPath(d.FQDN, old.GetName())) != nil {
		t.Fatalf("the grant under the earlier name stays: %v", commitSummaries(f))
	}
}

// A removal and another role end the sessions of the person, after the commit;
// an invitation, a repetition and a refusal end none.
func TestAMemberChangeEndsThePersonsSessions(t *testing.T) {
	f, _, d := newTest(t)
	ctx := context.Background()
	putOrgFile(t, f, organization("acme"))
	ended, commits := recordEnded(&d, f)
	set := func(email, role string) error {
		_, err := SetOrganizationMember(ctx, d, "acme", "t-acme", email, role, testUser, gitwrite.ViaAPI)
		return err
	}
	remove := func(id string) error {
		_, err := RemoveOrganizationMember(ctx, d, "acme", id, "dev@acme.test", testUser, gitwrite.ViaAPI)
		return err
	}
	if err := errors.Join(set("Dev@acme.test", "admin"), set("dev@acme.test", "admin")); err != nil {
		t.Fatal(err)
	}
	if set("owner@acme.test", "viewer") == nil || remove("t-beta") == nil || len(*ended) != 0 {
		t.Fatalf("ended %q before any right was taken", *ended)
	}
	n := len(f.Commits())
	if err := errors.Join(set("dev@acme.test", "viewer"), remove("t-acme"), remove("t-acme")); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(*ended, []string{"dev@acme.test", "dev@acme.test"}) || !reflect.DeepEqual(*commits, []int{n + 1, n + 2}) {
		t.Errorf("ended %q at commits %v; want the person once for the role and once for the removal", *ended, *commits)
	}
}

// A person whose sessions cannot be ended now keeps the place and the role:
// nothing is committed, and asking again is what helps.
func TestAMemberChangeIsNotMadeWhenTheSessionsCannotBeEnded(t *testing.T) {
	f, _, d := newTest(t)
	ctx := context.Background()
	putOrgFile(t, f, acmeWith(t, "dev@acme.test admin"))
	d.EndSessions = func(context.Context, string) (func(context.Context, bool), error) {
		return nil, errors.New("the record is away")
	}
	n := len(f.Commits())
	_, lower := SetOrganizationMember(ctx, d, "acme", "t-acme", "dev@acme.test", "viewer", testUser, gitwrite.ViaAPI)
	_, remove := RemoveOrganizationMember(ctx, d, "acme", "t-acme", "dev@acme.test", testUser, gitwrite.ViaAPI)
	if !errors.Is(lower, ErrNotReady) || !errors.Is(remove, ErrNotReady) || len(f.Commits()) != n {
		t.Errorf("another role: %v, removal: %v, %d commits; want ErrNotReady twice and none", lower, remove, len(f.Commits())-n)
	}
}

// The controller may commit the person's grant between the removal's read and
// its commit. The removal finds it afterwards and deletes it.
func TestRemoveOrganizationMemberDeletesAGrantWrittenAtTheSameMoment(t *testing.T) {
	f, _, d := newTest(t)
	putOrgFile(t, f, acmeWith(t, "dev@acme.test admin"))
	plain := d
	d.Git = &onceRacer{flux: f, race: func() { grantsPass(t, f, plain) }}
	if _, err := RemoveOrganizationMember(context.Background(), d, "acme", "t-acme", "dev@acme.test", testUser, gitwrite.ViaAPI); err != nil {
		t.Fatal(err)
	}
	wantRoster(t, f, "acme", "owner@acme.test owner")
	if scheduleFileAt(t, f, AccessPath(d.FQDN, "acme-dev-at-acme-test")) != nil {
		t.Fatalf("the grant written at the same moment stays: %v", commitSummaries(f))
	}
}
