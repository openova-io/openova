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

// rosterOf is the owner list of the committed file of Organization slug, one
// "email role" per entry, in the file's order.
func rosterOf(t *testing.T, f *flux, slug string) []string {
	t.Helper()
	obj, _ := orgFileOf(t, f, slug)
	owners, _, err := unstructured.NestedSlice(obj.Object, "spec", "owners")
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, o := range owners {
		m := o.(map[string]interface{})
		out = append(out, m["email"].(string)+" "+m["role"].(string))
	}
	return out
}

func wantRoster(t *testing.T, f *flux, slug string, want ...string) {
	t.Helper()
	if got := rosterOf(t, f, slug); !reflect.DeepEqual(got, want) {
		t.Fatalf("the owner list is %q, want %q", got, want)
	}
}

// Every role reaches the record by the same way: a new person is added behind
// the first owner, a repetition commits nothing, and another role changes the
// one entry the person has, whatever the case of the address.
func TestSetOrganizationMemberWritesTheOwnerListOnce(t *testing.T) {
	for _, role := range []string{"admin", "developer", "viewer"} {
		t.Run(role, func(t *testing.T) {
			f, _, d := newTest(t)
			ctx := context.Background()
			putOrgFile(t, f, organization("acme"))
			if out, err := SetOrganizationMember(ctx, d, "acme", "t-acme", " Dev@Acme.test ", role, nil, testUser, gitwrite.ViaAPI); err != nil || out.Noop {
				t.Fatalf("add: %+v, %v", out, err)
			}
			wantRoster(t, f, "acme", "owner@acme.test owner", "dev@acme.test "+role)
			if out, err := SetOrganizationMember(ctx, d, "acme", "t-acme", "DEV@acme.test", role, nil, testUser, gitwrite.ViaAPI); err != nil || !out.Noop || len(f.Commits()) != 1 {
				t.Fatalf("the same again: %+v, %v, %d commits; want a Noop", out, err, len(f.Commits()))
			}
			other := "viewer"
			if role == "viewer" {
				other = "admin"
			}
			if _, err := SetOrganizationMember(ctx, d, "acme", "t-acme", "dev@ACME.test", other, nil, testUser, gitwrite.ViaAPI); err != nil {
				t.Fatalf("change the role: %v", err)
			}
			wantRoster(t, f, "acme", "owner@acme.test owner", "dev@acme.test "+other)
		})
	}
}

// A removal takes the person's entry and the person's grant in one commit; the
// grants of the others and a file that is not an owner grant stay.
func TestRemoveOrganizationMemberTakesEntryAndGrantInOneCommit(t *testing.T) {
	f, _, d := newTest(t)
	ctx := context.Background()
	putOrgFile(t, f, organization("acme"))
	if _, err := SetOrganizationMember(ctx, d, "acme", "t-acme", "dev@acme.test", "developer", nil, testUser, gitwrite.ViaAPI); err != nil {
		t.Fatal(err)
	}
	org, _ := orgFileOf(t, f, "acme")
	if _, err := CommitOwnerGrants(ctx, d, org); err != nil {
		t.Fatal(err)
	}
	devGrant := AccessPath(d.FQDN, "acme-dev-at-acme-test")
	if scheduleFileAt(t, f, devGrant) == nil {
		t.Fatalf("no grant of the invited person: %v", commitSummaries(f))
	}
	n := len(f.Commits())
	if out, err := RemoveOrganizationMember(ctx, d, "acme", "t-acme", "Dev@acme.test", testUser, gitwrite.ViaAPI); err != nil || out.Noop {
		t.Fatalf("remove: %+v, %v", out, err)
	}
	commits := f.Commits()
	if len(commits) != n+1 || len(commits[n].Paths) != 2 {
		t.Fatalf("commits %v; want one that holds the list and the grant", commitSummaries(f))
	}
	wantRoster(t, f, "acme", "owner@acme.test owner")
	if scheduleFileAt(t, f, devGrant) != nil || scheduleFileAt(t, f, acmeOwnerGrant) == nil {
		t.Fatalf("want the removed person's grant gone and the owner's kept: %v", commitSummaries(f))
	}
	if out, err := RemoveOrganizationMember(ctx, d, "acme", "t-acme", "dev@acme.test", testUser, gitwrite.ViaAPI); err != nil || !out.Noop || len(f.Commits()) != n+1 {
		t.Fatalf("remove again: %+v, %v; want a Noop", out, err)
	}

	foreign := grant("acme-dev-at-acme-test", "dev@acme.test", "viewer")
	b, err := Serialize(foreign)
	if err != nil {
		t.Fatal(err)
	}
	f.Put(OfferRepo, devGrant, b)
	if out, err := RemoveOrganizationMember(ctx, d, "acme", "t-acme", "dev@acme.test", testUser, gitwrite.ViaAPI); err != nil || !out.Noop || scheduleFileAt(t, f, devGrant) == nil {
		t.Fatalf("a grant another component wrote: %+v, %v; want it untouched", out, err)
	}
}

// An owner is never changed or removed by a member change; an unknown
// Organization and an incomplete change commit nothing either.
func TestOrganizationMemberRefusals(t *testing.T) {
	f, _, d := newTest(t)
	ctx := context.Background()
	putOrgFile(t, f, organization("acme"))
	set := func(slug, email, role string) error {
		_, err := SetOrganizationMember(ctx, d, slug, "t-"+slug, email, role, nil, testUser, gitwrite.ViaAPI)
		return err
	}
	remove := func(slug, email string) error {
		_, err := RemoveOrganizationMember(ctx, d, slug, "t-"+slug, email, testUser, gitwrite.ViaAPI)
		return err
	}
	for name, c := range map[string]struct{ got, want error }{
		"set an owner":           {set("acme", "Owner@acme.test", "viewer"), ErrOrganizationOwner},
		"remove an owner":        {remove("acme", "Owner@acme.test"), ErrOrganizationOwner},
		"make an owner":          {set("acme", "dev@acme.test", "owner"), ErrInvalid},
		"no role":                {set("acme", "dev@acme.test", ""), ErrInvalid},
		"no address":             {set("acme", " ", "viewer"), ErrInvalid},
		"remove no address":      {remove("acme", ""), ErrInvalid},
		"set in an unknown one":  {set("nobody", "dev@acme.test", "viewer"), gitwrite.ErrNotFound},
		"remove from an unknown": {remove("nobody", "dev@acme.test"), gitwrite.ErrNotFound},
	} {
		if !errors.Is(c.got, c.want) {
			t.Errorf("%s: %v, want %v", name, c.got, c.want)
		}
	}
	if len(f.Commits()) != 0 {
		t.Fatalf("a refusal committed: %v", commitSummaries(f))
	}
}

// onceRacer is a commit library on which another writer puts its own version
// of the Organization's file just before the first commit.
type onceRacer struct {
	*flux
	race func()
}

func (r *onceRacer) Commit(ctx context.Context, c gitwrite.Change) (gitwrite.Result, error) {
	if r.race != nil {
		r.race()
		r.race = nil
	}
	return r.flux.Commit(ctx, c)
}

// Of two changes at the same moment neither is lost: the later one reads the
// file again and keeps the other's entry.
func TestSetOrganizationMemberKeepsAChangeMadeAtTheSameMoment(t *testing.T) {
	f, _, d := newTest(t)
	putOrgFile(t, f, organization("acme"))
	d.Git = &onceRacer{flux: f, race: func() {
		obj, _ := orgFileOf(t, f, "acme")
		owners, _, _ := unstructured.NestedSlice(obj.Object, "spec", "owners")
		owners = append(owners, map[string]interface{}{"email": "other@acme.test", "role": "admin"})
		if err := unstructured.SetNestedSlice(obj.Object, owners, "spec", "owners"); err != nil {
			t.Fatal(err)
		}
		putOrgFile(t, f, obj)
	}}
	if _, err := SetOrganizationMember(context.Background(), d, "acme", "t-acme", "dev@acme.test", "viewer", nil, testUser, gitwrite.ViaAPI); err != nil {
		t.Fatal(err)
	}
	wantRoster(t, f, "acme", "owner@acme.test owner", "other@acme.test admin", "dev@acme.test viewer")
	if m := f.Commits(); !strings.HasPrefix(m[len(m)-1].Message, "Update Organization acme\n") {
		t.Fatalf("commits: %v", commitSummaries(f))
	}
}
