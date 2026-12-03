// org_tenant_org_cr_delete_denial_test.go — #5426 second half.
//
// The sibling file org_tenant_org_cr_delete_test.go proves the handler
// deletes the Organization. That is not the property that failed live on
// hw293: the delete was asked for, it was REFUSED, and the handler returned
// 204 anyway. Measured on hw293 2026-08-10:
//
//	DELETE /api/v1/organizations/{id}  ->  204 No Content
//	catalyst-api log: organizations.orgs.openova.io is forbidden:
//	  User "system:serviceaccount:catalyst:catalyst-api-cutover-driver"
//	  cannot delete resource "organizations" in API group
//	  "orgs.openova.io" at the cluster scope
//	Organization CR:  deletionTimestamp: null, finalizer still attached,
//	                  resourceVersion frozen
//	T+138s:           namespace + vcluster StatefulSet BACK under a new uid
//	                  (the surviving CR's Flux sources rebuilt them)
//
// A permission error reported as success is a lie the caller cannot
// detect — the console, a script and a User all read 204 as "deleted".
// Since CTL-180 the route deletes the Organization's file in Git and Flux
// prunes the object, so a delete can be refused at two places: the commit
// (the Git server refuses the robot) and Flux's prune (the API server
// refuses Flux). These guards assert, for both: WHEN THE DELETE IS
// REFUSED, DOES THE CALLER LEARN.
package handler

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/store"
)

// forbidOrganizationDelete makes the fake apiserver refuse `delete
// organizations` exactly the way the live one did — same GroupResource,
// same verb, so err is apierrors.IsForbidden — here to Flux's prune.
func forbidOrganizationDelete(dyn *dynamicfake.FakeDynamicClient) {
	dyn.PrependReactor("delete", "organizations", func(action k8stesting.Action) (bool, runtime.Object, error) {
		name := ""
		if da, ok := action.(k8stesting.DeleteAction); ok {
			name = da.GetName()
		}
		return true, nil, apierrors.NewForbidden(
			schema.GroupResource{Group: "orgs.openova.io", Resource: "organizations"},
			name,
			// Verbatim shape of the live denial (hw293, catalyst-api log).
			errRBACDeniedLiveShape,
		)
	})
}

var errRBACDeniedLiveShape = &forbiddenDetail{}

type forbiddenDetail struct{}

func (e *forbiddenDetail) Error() string {
	return `User "system:serviceaccount:catalyst:catalyst-api-cutover-driver" ` +
		`cannot delete resource "organizations" in API group "orgs.openova.io" ` +
		`at the cluster scope`
}

// errCommitRefused is the Git server refusing the commit of the robot, as a
// Gitea answers a token without write access to the fleet repository.
var errCommitRefused = errors.New(`gitwrite: commit to openova/sovereign-regions: HTTP 403: user does not have permission to write to the repository`)

// TestDeleteOrganization_RefusedDeleteIsNotReportedAsSuccess is the decisive
// guard. A refused commit MUST NOT become a 204, and neither may a prune
// that Flux could not make: the route then answers 202, the change not
// applied, never 204.
func TestDeleteOrganization_RefusedDeleteIsNotReportedAsSuccess(t *testing.T) {
	h, dyn, _, _ := newOrgDeleteCascadeHarness(t)
	rec := seedOrgRecordAndCR(t, h, dyn, "denyprobe")
	orgSim(t, h).fail = errCommitRefused

	w := deleteOrgViaHandler(t, h, rec.OrganizationID)

	if w.Code == http.StatusNoContent {
		t.Fatalf("the Git server REFUSED the commit of the delete and the handler still answered "+
			"204 No Content — the caller is told the Organization was deleted when nothing was "+
			"deleted (#5426, measured live on hw293). body=%q", w.Body.String())
	}
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("want 500 intent-failed on a refused commit, got %d body=%q", w.Code, w.Body.String())
	}

	h2, dyn2, _, _ := newOrgDeleteCascadeHarness(t)
	rec2 := seedOrgRecordAndCR(t, h2, dyn2, "pruneprobe")
	forbidOrganizationDelete(dyn2)
	if w := deleteOrgViaHandler(t, h2, rec2.OrganizationID); w.Code != http.StatusAccepted || !strings.Contains(w.Body.String(), `"state":"committed"`) {
		t.Fatalf("Flux's prune refused: want 202 committed (not applied), got %d body=%q", w.Code, w.Body.String())
	}
}

// TestDeleteOrganization_DenialBodyNamesWhatWasDenied — the status code
// alone tells a script something failed; the body must tell an operator
// WHAT, or the next session repeats the hw293 investigation from zero.
func TestDeleteOrganization_DenialBodyNamesWhatWasDenied(t *testing.T) {
	h, dyn, _, _ := newOrgDeleteCascadeHarness(t)
	rec := seedOrgRecordAndCR(t, h, dyn, "denybody")
	orgSim(t, h).fail = errCommitRefused

	w := deleteOrgViaHandler(t, h, rec.OrganizationID)

	var body map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("denial response body is not JSON: %v (raw=%q)", err, w.Body.String())
	}
	str := func(k string) string {
		s, _ := body[k].(string)
		return s
	}
	if str("error") == "" {
		t.Fatalf("denial response carries no `error` key: %v", body)
	}
	// The message must name the Organization and the refusal, so an
	// operator can go straight to the robot's access.
	joined := strings.ToLower(str("error") + " " + str("message"))
	if !strings.Contains(joined, "organization denybody") {
		t.Fatalf("denial body never names the Organization: %v", body)
	}
	if !strings.Contains(joined, "permission") {
		t.Fatalf("denial body never says the delete was refused: %v", body)
	}
}

// TestDeleteOrganization_DenialLeavesRecordUndeleted — the store must not
// be stamped STSDeleted when the delete was refused. A "deleted" audit row
// on a live Organization is the same lie one layer down: the console list
// drops the Org while its namespace, vCluster and Keycloak realm keep running.
func TestDeleteOrganization_DenialLeavesRecordUndeleted(t *testing.T) {
	h, dyn, _, _ := newOrgDeleteCascadeHarness(t)
	rec := seedOrgRecordAndCR(t, h, dyn, "denystate")
	orgSim(t, h).fail = errCommitRefused

	_ = deleteOrgViaHandler(t, h, rec.OrganizationID)

	got, ok := h.orgTenantDeps.Store.Get(rec.OrganizationID)
	if !ok {
		t.Fatalf("record vanished from the store after a FAILED delete")
	}
	if got.State == store.STSDeleted || !strings.HasPrefix(got.LastError, "organization_cr_delete:") {
		t.Fatalf("record stamped %s (lastError %q) while the Organization CR is still live — "+
			"the console will hide an Organization whose namespace/vCluster/realm keep running", got.State, got.LastError)
	}

	// And the CR really is still there — the control on this assertion.
	if _, err := dyn.Resource(organizationGVR()).Get(context.Background(), "denystate", metav1.GetOptions{}); err != nil {
		t.Fatalf("precondition broken: the refused commit should have BLOCKED the delete, CR get: %v", err)
	}
}

// TestDeleteOrganization_SuccessStillReturns204 is the control: with the
// apiserver allowing the delete (no reactor), the honest path is unchanged.
// Without this a "fix" that always refuses would pass the three guards above.
func TestDeleteOrganization_SuccessStillReturns204(t *testing.T) {
	h, dyn, _, _ := newOrgDeleteCascadeHarness(t)
	rec := seedOrgRecordAndCR(t, h, dyn, "allowprobe")

	w := deleteOrgViaHandler(t, h, rec.OrganizationID)

	if w.Code != http.StatusNoContent {
		t.Fatalf("permitted delete: want 204 got %d body=%q", w.Code, w.Body.String())
	}
	got, ok := h.orgTenantDeps.Store.Get(rec.OrganizationID)
	if !ok || got.State != store.STSDeleted {
		t.Fatalf("permitted delete must stamp STSDeleted, got ok=%v state=%v", ok, got.State)
	}
}
