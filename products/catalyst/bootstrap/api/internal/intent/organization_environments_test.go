package intent

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/orgroster"
)

func environmentFor(name, org string) *unstructured.Unstructured {
	obj := &unstructured.Unstructured{Object: map[string]interface{}{"apiVersion": EnvironmentAPIVersion, "kind": "Environment",
		"spec": map[string]interface{}{"organizationRef": org}}}
	obj.SetName(name)
	return obj
}

// TestADevelopersEnvironmentsInTheRecord: a developer's Environments are of the
// Organization, replace the old ones, stay when nobody names any, and go with
// the role and with the person.
func TestADevelopersEnvironmentsInTheRecord(t *testing.T) {
	f, _, d := newTest(t)
	ctx := context.Background()
	putOrgFile(t, f, organization("acme"))
	if names, err := OrganizationEnvironments(ctx, d, "acme", "t-acme"); err != nil || len(names) != 0 {
		t.Fatalf("without any Environment: %v, %v", names, err)
	}
	for name, org := range map[string]string{"acme-test": "acme", "acme-dev": "acme", "acme-two-prod": "acme-two", "beta-prod": "beta"} {
		putEnvFile(t, f, environmentFor(name, org))
	}
	if names, err := OrganizationEnvironments(ctx, d, "acme", "t-acme"); err != nil || !reflect.DeepEqual(names, []string{"acme-dev", "acme-test"}) {
		t.Fatalf("the Environments of acme: %v, %v", names, err)
	}
	if _, err := OrganizationEnvironments(ctx, d, "acme", "t-other"); !errors.Is(err, ErrNotTheOrganization) {
		t.Fatalf("with the id of another Organization: %v", err)
	}

	set := func(role string, environments *[]string) (Outcome, error) {
		return SetOrganizationMember(ctx, d, "acme", "t-acme", invited, role, environments, testUser, gitwrite.ViaAPI)
	}
	want := func(when string, environments ...string) {
		t.Helper()
		people, err := OrganizationPeople(ctx, d, "acme", "t-acme")
		if err != nil {
			t.Fatal(err)
		}
		if p, _ := orgroster.Find(people, invited); !reflect.DeepEqual(p.Environments, environments) {
			t.Fatalf("%s: the record names %q, want %q", when, p.Environments, environments)
		}
	}
	for name, c := range map[string]struct {
		role  string
		names []string
	}{
		"of another Organization":        {"developer", []string{"beta-prod"}},
		"of one whose name begins alike": {"developer", []string{"acme-two-prod"}},
		"his and one that is not there":  {"developer", []string{"acme-dev", "acme-gone"}},
		"an empty name":                  {"developer", []string{""}},
		"an admin has all of them":       {"admin", []string{"acme-dev"}},
		"a viewer has none":              {"viewer", []string{"acme-dev"}},
	} {
		n := len(f.Commits())
		var refused *EnvironmentError
		if _, err := set(c.role, &c.names); !errors.As(err, &refused) || len(f.Commits()) != n {
			t.Errorf("%s: %v, %d commits more; want an EnvironmentError and none", name, err, len(f.Commits())-n)
		}
	}

	if _, err := InviteOrganizationMember(ctx, d, "acme", "t-acme", invited, "developer", &[]string{"acme-test", "acme-dev", "acme-test"}, testUser, gitwrite.ViaAPI); err != nil {
		t.Fatal(err)
	}
	want("invited", "acme-dev", "acme-test")
	if out, err := InviteOrganizationMember(ctx, d, "acme", "t-acme", invited, "developer", nil, testUser, gitwrite.ViaAPI); err != nil || !out.Noop {
		t.Fatalf("invited again: %+v, %v", out, err)
	}
	if _, err := AcceptOrganizationInvitation(ctx, d, "acme", "t-acme", invited, testUser, gitwrite.ViaAPI); err != nil {
		t.Fatal(err)
	}
	want("accepted", "acme-dev", "acme-test")
	for _, step := range []struct {
		when  string
		role  string
		names *[]string
		want  []string
	}{
		{"one fewer", "developer", &[]string{"acme-dev"}, []string{"acme-dev"}},
		{"nobody names any", "developer", nil, []string{"acme-dev"}},
		{"now a viewer", "viewer", nil, nil},
		{"a developer again", "developer", nil, nil},
		{"with one", "developer", &[]string{"acme-test"}, []string{"acme-test"}},
		{"taken away", "developer", &[]string{}, nil},
		{"with one again", "developer", &[]string{"acme-test"}, []string{"acme-test"}},
	} {
		if _, err := set(step.role, step.names); err != nil {
			t.Fatalf("%s: %v", step.when, err)
		}
		want(step.when, step.want...)
	}
	if _, err := RemoveOrganizationMember(ctx, d, "acme", "t-acme", invited, testUser, gitwrite.ViaAPI); err != nil {
		t.Fatal(err)
	}
	if _, err := set("developer", nil); err != nil {
		t.Fatal(err)
	}
	want("removed and added again")
}
