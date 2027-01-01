package orgintake

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/capability/binding"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/intent"
)

// tenantParam is the query parameter of the calls that act on an Organization:
// its id in the tenant service.
const tenantParam = "tenant"

// ownerRefusal is why a call may not act on an Organization. foreign: its file,
// or without one its live object, belongs to another tenant, so the caller's own
// Organization of that name does not exist.
type ownerRefusal struct {
	status       int
	code, detail string
	foreign      bool
}

// judge reports why a call for tenant id may not act on Organization slug, nil
// when it may. The name in the path only says WHICH Organization is meant; the
// call must also name the id the Organization was ordered with, its label
// openova.io/tenant-id. The Organization's file and its live object are both
// judged, whichever exist; with neither there is nothing to protect and the
// route answers for itself.
//
//   - the platform's own Organization (openova.io/scope: platform): 409
//     "platform-organization", whatever id is sent;
//   - no id sent: 503 "organization-id-missing", so that a caller of the
//     earlier release asks again until it runs this one;
//   - no label: 409 "organization-without-id";
//   - another record made it: 409 "organization-of-another-record"
//     (binding.AnotherRecord), which the provisioning service reads as "nothing
//     of this record stands";
//   - the file is the caller's and the live object another's: 409
//     "not-the-organization".
//
// The error is a record that could not be read.
func (rt *Route) judge(ctx context.Context, d intent.Deps, slug, id string) (*ownerRefusal, error) {
	var judged []*unstructured.Unstructured
	file, _, err := intent.ReadOrganization(ctx, d, slug)
	switch {
	case err == nil:
		judged = append(judged, file)
	case !errors.Is(err, gitwrite.ErrNotFound):
		return nil, err
	}
	if live := d.Cache.Get(d.ClusterID, "organization", "", slug); live != nil {
		judged = append(judged, live)
	}
	for _, o := range judged {
		if o.GetLabels()[intent.PlatformScopeLabel] == "platform" {
			return &ownerRefusal{status: http.StatusConflict, code: "platform-organization",
				detail: fmt.Sprintf("the Organization %s is the platform's own; this route never changes it; nothing was changed", slug)}, nil
		}
	}
	if len(judged) > 0 && id == "" {
		return &ownerRefusal{status: http.StatusServiceUnavailable, code: "organization-id-missing",
			detail: fmt.Sprintf("the call does not name the id of the Organization %s (?%s=); nothing was changed", slug, tenantParam)}, nil
	}
	for i, o := range judged {
		switch o.GetLabels()[tenantIDLabel] {
		case id:
		case "":
			return &ownerRefusal{status: http.StatusConflict, code: "organization-without-id",
				detail: fmt.Sprintf("the Organization %s carries no label %s, so it cannot be told whose it is; nothing was changed; a sovereign-admin sets the label in %s to the id of its record and asks again",
					slug, tenantIDLabel, intent.OrganizationPath(d.FQDN, slug))}, nil
		default:
			refusal := &ownerRefusal{status: http.StatusConflict, code: "not-the-organization",
				detail: fmt.Sprintf("the Organization %s belongs to another id than the one the call names; nothing was changed", slug)}
			if i == 0 {
				refusal.code, refusal.foreign = binding.AnotherRecord, true
			}
			return refusal, nil
		}
	}
	return nil, nil
}

// owned reports whether this call may act on Organization slug (judge), and
// answers the refusal otherwise. Nothing is changed by a refused call.
func (rt *Route) owned(w http.ResponseWriter, r *http.Request, d intent.Deps, slug string) bool {
	refusal, err := rt.judge(r.Context(), d, slug, strings.TrimSpace(r.URL.Query().Get(tenantParam)))
	switch {
	case err != nil:
		intent.WriteRefusal(w, err)
	case refusal != nil:
		refuse(w, refusal.status, refusal.code, refusal.detail)
	default:
		return true
	}
	return false
}
