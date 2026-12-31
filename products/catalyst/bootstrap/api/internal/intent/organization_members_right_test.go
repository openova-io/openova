package intent

import (
	"context"
	"errors"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
)

// memberChanges are the two ways to change a team, for a person who is on the
// list of teamOf, so that each would commit something.
var memberChanges = map[string]func(ctx context.Context, d Deps, slug, tenantID string) (Outcome, error){
	"set": func(ctx context.Context, d Deps, slug, tenantID string) (Outcome, error) {
		return SetOrganizationMember(ctx, d, slug, tenantID, "dev@acme.test", "admin", testUser, gitwrite.ViaAPI)
	},
	"remove": func(ctx context.Context, d Deps, slug, tenantID string) (Outcome, error) {
		return RemoveOrganizationMember(ctx, d, slug, tenantID, "dev@acme.test", testUser, gitwrite.ViaAPI)
	},
}

// teamOf is Organization acme with a viewer and with these labels.
func teamOf(t *testing.T, labels map[string]string) *unstructured.Unstructured {
	t.Helper()
	obj := organization("acme")
	obj.SetLabels(labels)
	owners, _, _ := unstructured.NestedSlice(obj.Object, "spec", "owners")
	owners = append(owners, map[string]interface{}{"email": "dev@acme.test", "role": "viewer"})
	if err := unstructured.SetNestedSlice(obj.Object, owners, "spec", "owners"); err != nil {
		t.Fatal(err)
	}
	return obj
}

// A member change reaches only the record of the Organization on which the
// asking person's right was checked, and a refusal commits nothing.
func TestMemberChangesReachOnlyTheOrganizationThatWasJudged(t *testing.T) {
	own := map[string]string{organizationTenantLabel: "t-acme"}
	for name, c := range map[string]struct {
		labels map[string]string
		id     string
		want   error
	}{
		"another id":           {own, "t-beta", ErrNotTheOrganization},
		"no id":                {own, "", ErrInvalid},
		"a record without id":  {nil, "t-acme", ErrNotTheOrganization},
		"the platform's own":   {map[string]string{PlatformScopeLabel: "platform"}, "t-acme", ErrNotTheOrganization},
		"the platform's by id": {map[string]string{PlatformScopeLabel: "platform", organizationTenantLabel: "t-acme"}, "t-acme", ErrNotTheOrganization},
	} {
		for how, change := range memberChanges {
			t.Run(how+" "+name, func(t *testing.T) {
				f, _, d := newTest(t)
				putOrgFile(t, f, teamOf(t, c.labels))
				if _, err := change(context.Background(), d, "acme", c.id); !errors.Is(err, c.want) {
					t.Errorf("%v, want %v", err, c.want)
				}
				if n := len(f.Commits()); n != 0 {
					t.Errorf("a refusal committed: %v", commitSummaries(f))
				}
				wantRoster(t, f, "acme", "owner@acme.test owner", "dev@acme.test viewer")
			})
		}
	}
}

// A live Organization whose file is not in Git yet is not adopted for a change
// that is refused.
func TestARefusedMemberChangeAdoptsNothing(t *testing.T) {
	for how, change := range memberChanges {
		t.Run(how, func(t *testing.T) {
			f, c, d := newTest(t)
			c.set(teamOf(t, map[string]string{organizationTenantLabel: "t-acme"}))
			if _, err := change(context.Background(), d, "acme", "t-beta"); !errors.Is(err, ErrNotTheOrganization) {
				t.Errorf("%v, want %v", err, ErrNotTheOrganization)
			}
			if n := len(f.Commits()); n != 0 {
				t.Errorf("a refusal committed: %v", commitSummaries(f))
			}
			if out, err := change(context.Background(), d, "acme", "t-acme"); err != nil || out.Noop {
				t.Errorf("the Organization's own change: %+v, %v", out, err)
			}
		})
	}
}

// A name that changes hands between the read and the commit is refused in its
// new version.
func TestMemberChangesAreComparedWithTheVersionTheyReplace(t *testing.T) {
	for how, change := range memberChanges {
		t.Run(how, func(t *testing.T) {
			f, _, d := newTest(t)
			putOrgFile(t, f, teamOf(t, map[string]string{organizationTenantLabel: "t-acme"}))
			d.Git = &onceRacer{flux: f, race: func() {
				putOrgFile(t, f, teamOf(t, map[string]string{organizationTenantLabel: "t-next"}))
			}}
			if _, err := change(context.Background(), d, "acme", "t-acme"); !errors.Is(err, ErrNotTheOrganization) {
				t.Errorf("%v, want %v", err, ErrNotTheOrganization)
			}
			wantRoster(t, f, "acme", "owner@acme.test owner", "dev@acme.test viewer")
		})
	}
}
