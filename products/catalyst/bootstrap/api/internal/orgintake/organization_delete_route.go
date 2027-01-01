package orgintake

import (
	"fmt"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/capability/binding"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/intent"
)

// HandleDelete serves the deletion of Organization {id} when its tenant is
// deleted, the only way the provisioning service removes what a tenant owns:
//
//	DELETE /api/v1/internal/organizations/{id}?tenant=<tenant id>
//
// It runs the one removal of every route (binding.RemoveOrganization), as the
// console deletes an Organization: its sections of shared Contexts, its
// Application files, its own file and its Environments' files; the
// Organization controller removes its namespace, its vCluster and its
// Applications. While anything of it stands the answer is 503
// "organization-removing" with what stands, so the caller asks again and
// reports the tenant removed, which frees the name for an order, only once
// nothing does: 200. An Organization with neither a file nor an object is 200
// "absent". One of the name that another record than the query's made is 409
// "organization-of-another-record" and nothing of it is removed: nothing of
// the caller's record stands either. A delete without the tenant is 422
// "tenant-required": it could remove a later Organization of the name. A
// commit path that is not ready answers 503. The platform's own Organization,
// one that carries no tenant, and one whose file and live object name two
// tenants are 409 and nothing of them is removed (judge, owner.go).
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
	tenant := strings.TrimSpace(r.URL.Query().Get(tenantParam))
	if tenant == "" {
		refuse(w, http.StatusUnprocessableEntity, "tenant-required",
			fmt.Sprintf("the delete of Organization %s names no tenant (?tenant=), so it could remove a later Organization of the name; nothing was committed", slug))
		return
	}
	d, err := intent.OrganizationsReady(r.Context(), rt.orgs)
	if err != nil {
		intent.WriteRefusal(w, err)
		return
	}
	refusal, err := rt.judge(r.Context(), d, slug, tenant)
	if err != nil {
		intent.WriteRefusal(w, err)
		return
	}
	// Another tenant's Organization is not refused here: the caller's own is gone,
	// and RemoveOrganization answers that without touching this one.
	if refusal != nil && !refusal.foreign {
		refuse(w, refusal.status, refusal.code, refusal.detail)
		return
	}
	out, err := binding.RemoveOrganization(r.Context(), d, nil, binding.Removal{Org: slug, Tenant: tenant, Via: gitwrite.ViaEvent})
	if err != nil {
		refused(w, err)
		return
	}
	if out.Another {
		refuseAnotherRecord(w, slug)
		return
	}
	if len(out.Standing) > 0 {
		refuse(w, http.StatusServiceUnavailable, binding.OrganizationRemoving,
			fmt.Sprintf("Organization %s is being removed; still there: %s; send the same delete again", slug, strings.Join(out.Standing, "; ")))
		return
	}
	status := "removed"
	if out.Outcome.Noop {
		status = "absent"
	}
	writeJSON(w, http.StatusOK, map[string]any{"status": status, "organization": slug})
}

// refuseAnotherRecord answers a change of Organization slug that names another
// record than the one that made it.
func refuseAnotherRecord(w http.ResponseWriter, slug string) {
	refuse(w, http.StatusConflict, binding.AnotherRecord,
		fmt.Sprintf("Organization %s was made by another record than the one the call names (?tenant=); nothing was committed", slug))
}
