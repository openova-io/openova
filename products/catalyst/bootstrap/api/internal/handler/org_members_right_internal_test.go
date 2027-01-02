// org_members_right_internal_test.go: the member routes change only the record
// of the Organization on which the organizations service judged the person who
// asks (ACC-630).
package handler

import (
	"net/http"
	"testing"

	"sigs.k8s.io/yaml"

	"github.com/openova-io/openova/core/services/shared/orgmembers"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/intent"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/orgintake"
)

func TestInternalOrgMembers_OnlyTheRecordOfTheOrganizationThatWasJudged(t *testing.T) {
	const dev, own = "dev@example.test", "tenant-zeta"
	f := newIntakeFixture(t)
	f.controllerRan(t, "zeta")
	if code, ans := f.call(t, provisioningBearer, intakeJSON(t, order("zeta", "order-1", "m")), false); code != http.StatusCreated {
		t.Fatalf("create: %d %v", code, ans)
	}
	installTokenReviewReactor(t, f.core, orgintake.OrganizationsServiceAccount, orgintake.Audience)
	set, remove := orgmembers.RecordSet("zeta"), orgmembers.RecordRemove("zeta")
	// The person is on the list, so that a removal would commit too.
	if code, ans := f.member(t, set, organizationsBearer, orgmembers.RecordChange{TenantID: own, Email: dev, Role: orgmembers.RoleViewer}); code != http.StatusOK && code != http.StatusAccepted {
		t.Fatalf("set: %d %v", code, ans)
	}
	for _, c := range []struct {
		name, id string
		labels   map[string]string // on the record, over the ones it has; "" takes one off
		code     int
		err      string
	}{
		{"another id", "tenant-eta", nil, http.StatusConflict, orgmembers.NotThisOrganization},
		{"no id", "", nil, http.StatusUnprocessableEntity, "invalid-tenant-id"},
		{"a record without an id", own, map[string]string{"openova.io/tenant-id": ""}, http.StatusConflict, orgmembers.NotThisOrganization},
		{"the platform's own", own, map[string]string{"openova.io/tenant-id": own, intent.PlatformScopeLabel: "platform"}, http.StatusConflict, orgmembers.NotThisOrganization},
	} {
		t.Run(c.name, func(t *testing.T) {
			if c.labels != nil {
				record := f.org.orgFile(t, "zeta")
				labels := record.GetLabels()
				for k, v := range c.labels {
					labels[k] = v
					if v == "" {
						delete(labels, k)
					}
				}
				record.SetLabels(labels)
				b, err := yaml.Marshal(record.Object)
				if err != nil {
					t.Fatal(err)
				}
				f.org.Put(intent.OfferRepo, intent.OrganizationPath(orgSimFQDN, "zeta"), b)
			}
			n := f.orgCommits()
			for path, change := range map[string]orgmembers.RecordChange{
				set:    {TenantID: c.id, Email: dev, Role: orgmembers.RoleAdmin},
				remove: {TenantID: c.id, Email: dev},
			} {
				if code, ans := f.member(t, path, organizationsBearer, change); code != c.code || ans["error"] != c.err {
					t.Errorf("%s: %d %v, want %d %s", path, code, ans, c.code, c.err)
				}
			}
			if got := f.orgCommits() - n; got != 0 || f.roleInRecord(t, "zeta", dev) != "viewer" {
				t.Errorf("%d commits, the role is %q; want none and viewer", got, f.roleInRecord(t, "zeta", dev))
			}
		})
	}
}
