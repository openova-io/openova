package orgintake

import (
	"fmt"
	"net/http"

	"github.com/go-chi/chi/v5"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/intent"
)

// HandleDelete serves the deletion of Organization {id} when its tenant is
// deleted, the only way the provisioning service removes what a tenant owns:
//
//	DELETE /api/v1/internal/organizations/{id}?organization=<id in the tenant service>
//
// It acts only for the id the Organization's label carries, and never on the
// platform's own Organization (owned, owner.go).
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
	if !rt.owned(w, r, d, slug) {
		return
	}
	out, err := intent.DeleteOrganization(r.Context(), d, slug, gitwrite.Identity{}, gitwrite.ViaEvent)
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
