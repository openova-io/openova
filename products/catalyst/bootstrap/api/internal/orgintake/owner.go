package orgintake

import (
	"errors"
	"fmt"
	"net/http"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/intent"
)

// organizationParam is the query parameter of the calls that act on an
// Organization: its id in the tenant service, as the stream route names it.
const organizationParam = "organization"

// owned reports whether this call may act on Organization slug, and answers
// the refusal otherwise. The name in the path only says WHICH Organization is
// meant; the call must also name the id the Organization was ordered with, its
// label openova.io/tenant-id. The Organization's file and its live object are
// both judged, whichever exist; with neither there is nothing to protect and
// the route answers for itself.
//
//   - the platform's own Organization (openova.io/scope: platform): 409
//     "platform-organization", whatever id is sent;
//   - no id sent: 503 "organization-id-missing", so that a caller of the
//     earlier release asks again until it runs this one;
//   - no label: 409 "organization-without-id";
//   - another id: 409 "not-the-organization".
//
// Nothing is changed by a refused call.
func (rt *Route) owned(w http.ResponseWriter, r *http.Request, d intent.Deps, slug string) bool {
	var judged []*unstructured.Unstructured
	file, _, err := intent.ReadOrganization(r.Context(), d, slug)
	switch {
	case err == nil:
		judged = append(judged, file)
	case !errors.Is(err, gitwrite.ErrNotFound):
		intent.WriteRefusal(w, err)
		return false
	}
	if live := d.Cache.Get(d.ClusterID, "organization", "", slug); live != nil {
		judged = append(judged, live)
	}
	if len(judged) == 0 {
		return true
	}
	for _, o := range judged {
		if o.GetLabels()[intent.PlatformScopeLabel] == "platform" {
			refuse(w, http.StatusConflict, "platform-organization",
				fmt.Sprintf("the Organization %s is the platform's own; this route never changes it; nothing was changed", slug))
			return false
		}
	}
	id := r.URL.Query().Get(organizationParam)
	if id == "" {
		refuse(w, http.StatusServiceUnavailable, "organization-id-missing",
			fmt.Sprintf("the call does not name the id of the Organization %s; nothing was changed", slug))
		return false
	}
	for _, o := range judged {
		switch o.GetLabels()[tenantIDLabel] {
		case id:
		case "":
			refuse(w, http.StatusConflict, "organization-without-id",
				fmt.Sprintf("the Organization %s carries no label %s, so it cannot be told whose it is; nothing was changed; a sovereign-admin sets the label in %s to the id of its record and asks again",
					slug, tenantIDLabel, intent.OrganizationPath(d.FQDN, slug)))
			return false
		default:
			refuse(w, http.StatusConflict, "not-the-organization",
				fmt.Sprintf("the Organization %s belongs to another id than the one the call names; nothing was changed", slug))
			return false
		}
	}
	return true
}
