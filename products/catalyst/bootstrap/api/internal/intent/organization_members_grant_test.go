package intent

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"github.com/openova-io/openova/core/services/shared/endedsessions"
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
		if _, err := SetOrganizationMember(ctx, d, "acme", "t-acme", email, "viewer", nil, testUser, gitwrite.ViaAPI); err != nil {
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
			_, err := SetOrganizationMember(context.Background(), d, "acme", "t-acme", "dev@acme.test", "viewer", nil, testUser, gitwrite.ViaAPI)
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

// A team change ends only what the person holds in that Organization: whoever
// the address belongs to, the sessions of the person stay, for they are those
// of the whole Sovereign and of every other Organization.
func TestATeamChangeLeavesSessionsOutsideTheOrganization(t *testing.T) {
	f, _, d := newTest(t)
	ctx := context.Background()
	putOrgFile(t, f, organization("acme"))
	record, asked := endedsessions.New(endedsessions.Directory(t.TempDir())), 0
	d.EndSessions = func(_ context.Context, person string) (func(context.Context, bool), error) {
		asked++
		return func(ctx context.Context, made bool) {
			if made {
				if err := record.EndPerson(ctx, person); err != nil {
					t.Error(err)
				}
			}
		}, nil
	}
	const person = "operator@sovereign.test"
	began := time.Now().Add(-time.Minute)
	sessions := map[string]endedsessions.Session{}
	for _, of := range []string{"of the Sovereign", "of another Organization", "of a support entry"} {
		sessions[of] = endedsessions.Session{ID: of, Persons: []string{person}, IssuedAt: began}
	}
	set := func(role string) func() (Outcome, error) {
		return func() (Outcome, error) {
			return SetOrganizationMember(ctx, d, "acme", "t-acme", person, role, nil, testUser, gitwrite.ViaEvent)
		}
	}
	for _, step := range []struct {
		name   string
		change func() (Outcome, error)
	}{
		{"an invitation", set("viewer")},
		{"another role", set("developer")},
		{"a removal", func() (Outcome, error) {
			return RemoveOrganizationMember(ctx, d, "acme", "t-acme", person, testUser, gitwrite.ViaEvent)
		}},
		{"a second invitation", set("admin")},
	} {
		if out, err := step.change(); err != nil || out.Noop {
			t.Fatalf("%s: %+v, %v", step.name, out, err)
		}
		for of, session := range sessions {
			if err := record.Check(ctx, session); err != nil {
				t.Errorf("after %s the session %s: %v", step.name, of, err)
			}
		}
	}
	if asked != 0 {
		t.Errorf("the sessions of the person were asked to end %d times; want never", asked)
	}
}

// endedBetween deletes the Organization's file once the first commit is made,
// as the end of the Organization does, while its object still stands.
type endedBetween struct {
	*flux
	once sync.Once
	t    *testing.T
}

func (g *endedBetween) Commit(ctx context.Context, c gitwrite.Change) (gitwrite.Result, error) {
	res, err := g.flux.Commit(ctx, c)
	g.once.Do(func() { deleteOrgFile(g.t, g.flux) })
	return res, err
}

// deleteOrgFile deletes the file of Organization acme; Flux has not pruned the
// object yet.
func deleteOrgFile(t *testing.T, f *flux) {
	t.Helper()
	if _, err := f.Writer.Commit(context.Background(), gitwrite.Change{Scope: orgScope, Repo: OfferRepo, Summary: "Delete Organization acme",
		ChangeID: gitwrite.NewChangeID(), Via: gitwrite.ViaAPI,
		Files: []gitwrite.FileChange{{Path: orgDir + "/acme.yaml", Op: gitwrite.OpDelete}}}); err != nil {
		t.Error(err)
	}
}

func wantNoOrganization(t *testing.T, f *flux, err error) {
	t.Helper()
	if !errors.Is(err, gitwrite.ErrNotFound) {
		t.Errorf("answer %v, want that of an Organization that is gone", err)
	}
	if _, _, err := f.Read(context.Background(), orgScope, OfferRepo, orgDir+"/acme.yaml"); !errors.Is(err, gitwrite.ErrNotFound) {
		t.Errorf("the file of the Organization that ended is there again: %v; commits %v", err, commitSummaries(f))
	}
}

// The Organization ends while the removal waits for its first commit, and its
// object, not applied from a file yet, still stands: the second pass writes
// nothing.
func TestARemovalWritesNothingForAnOrganizationThatEndedMeanwhile(t *testing.T) {
	f, c, d := newTest(t)
	f.off, d.SyncWait = true, 50*time.Millisecond
	org := acmeWith(t, "dev@acme.test admin")
	putOrgFile(t, f, org)
	c.set(org)
	d.Git = &endedBetween{flux: f, t: t}
	_, err := RemoveOrganizationMember(context.Background(), d, "acme", "t-acme", "dev@acme.test", testUser, gitwrite.ViaEvent)
	wantNoOrganization(t, f, err)
	if n := len(f.Commits()); n != 2 {
		t.Errorf("commits %v; want the removal and the end", commitSummaries(f))
	}
}

// After the end of the Organization, while the object that came from its file
// still stands, a team change writes nothing.
func TestATeamChangeAfterTheOrganizationsEndWritesNothing(t *testing.T) {
	for how, change := range memberChanges {
		t.Run(how, func(t *testing.T) {
			f, c, d := newTest(t)
			org := acmeWith(t, "dev@acme.test viewer")
			org.SetAnnotations(map[string]string{ChangeIDAnnotation: gitwrite.NewChangeID()})
			putOrgFile(t, f, org)
			c.set(org)
			deleteOrgFile(t, f)
			_, err := change(context.Background(), d, "acme", "t-acme")
			wantNoOrganization(t, f, err)
			if n := len(f.Commits()); n != 1 {
				t.Errorf("commits %v; want the end alone", commitSummaries(f))
			}
		})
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
