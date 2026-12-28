package orgintake

import (
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/intent"
)

// HandleDelete serves the deletion of Organization {id} when its tenant is
// deleted, the only way the provisioning service removes what a tenant owns:
//
//	DELETE /api/v1/internal/organizations/{id}?tenant=<tenant id>
//
// A name is taken again after its Organization is deleted, so the caller says
// which one it means: tenant is the id of its tenant, which the Organization
// carries as the label openova.io/tenant-id. An Organization of another tenant
// is left alone, and the answer is 200 "absent": the one that was meant is
// gone. An Organization without the label, asked for by an id, cannot be told
// apart: 409 organization-without-tenant, so the caller keeps the deletion
// open and a sovereign-admin deletes it in the console. An empty tenant means
// the Organization without the label. Without the parameter the name alone
// decides (a caller of an older release).
//
// The Organization's file and its Environments' files are deleted in one
// commit as the console deletes an Organization (intent.DeleteOrganization; a
// live Organization without a file is adopted first), and the Organization
// controller removes its namespace, its vCluster and its Applications. 202
// with the change; an Organization with neither a file nor an object commits
// nothing and answers 200 "absent", so the caller may report the tenant
// removed. A commit path that is not ready answers 503, so the caller asks
// again.
func (rt *Route) HandleDelete(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodDelete {
		w.Header().Set("Allow", "DELETE")
		refuse(w, http.StatusMethodNotAllowed, "method-not-allowed", "this route accepts DELETE only")
		return
	}
	if !rt.authenticate(w, r) {
		return
	}
	slug := chi.URLParam(r, "id")
	if !slugRE.MatchString(slug) {
		refuse(w, http.StatusUnprocessableEntity, "invalid-slug", fmt.Sprintf("%q is not the name of an Organization; nothing was committed", slug))
		return
	}
	d, err := intent.OrganizationsReady(r.Context(), rt.orgs)
	if err != nil {
		intent.WriteRefusal(w, err)
		return
	}
	var is func(*unstructured.Unstructured) error
	if r.URL.Query().Has("tenant") {
		is = ofTenant(strings.TrimSpace(r.URL.Query().Get("tenant")))
	}
	out, err := intent.DeleteOrganizationIf(r.Context(), d, slug, is, gitwrite.Identity{}, gitwrite.ViaEvent)
	if errors.Is(err, errOtherTenant) {
		slog.Warn("delete Organization: the name belongs to another tenant's Organization now, nothing was deleted", "organization", slug, "error", err)
		writeJSON(w, http.StatusOK, map[string]any{"status": "absent", "organization": slug})
		return
	}
	if errors.Is(err, errNoTenant) {
		refuse(w, http.StatusConflict, "organization-without-tenant", err.Error())
		return
	}
	if err != nil {
		intent.WriteRefusal(w, err)
		return
	}
	if out.Noop {
		writeJSON(w, http.StatusOK, map[string]any{"status": "absent", "organization": slug})
		return
	}
	intent.Answer(w, out, intent.OfferRepo, 0, nil)
}

var (
	errOtherTenant = errors.New("the Organization belongs to another tenant")
	errNoTenant    = errors.New("the Organization names no tenant")
)

// ofTenant accepts the Organization of the tenant id, and only the one that
// names no tenant when id is "".
func ofTenant(id string) func(*unstructured.Unstructured) error {
	return func(org *unstructured.Unstructured) error {
		held := strings.TrimSpace(org.GetLabels()[tenantIDLabel])
		switch {
		case held == id:
			return nil
		case held == "":
			return fmt.Errorf("%w: the Organization %s has no label %s, so it is not known to be the one of tenant %s; nothing was committed", errNoTenant, org.GetName(), tenantIDLabel, id)
		default:
			return fmt.Errorf("%w: %s is of tenant %s, asked for was %q", errOtherTenant, org.GetName(), held, id)
		}
	}
}
