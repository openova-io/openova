package orgintake

import (
	"errors"
	"fmt"
	"net/http"

	"github.com/go-chi/chi/v5"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/intent"
)

// HandleExists tells whether an Organization already holds the name {id}:
//
//	GET /api/v1/internal/organizations/{id}
//
// A name is held by a live Organization or by its committed file. The answer
// is 200 {"organization","exists"} and says nothing else about the record. A
// question that cannot be answered is refused, never answered with false: the
// tenant service gives a new Organization its name on this answer.
func (rt *Route) HandleExists(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", "GET")
		refuse(w, http.StatusMethodNotAllowed, "method-not-allowed", "this route accepts GET only")
		return
	}
	if !rt.authenticate(w, r) {
		return
	}
	slug := chi.URLParam(r, "id")
	if !slugRE.MatchString(slug) {
		refuse(w, http.StatusUnprocessableEntity, "invalid-slug", fmt.Sprintf("%q is not the name of an Organization", slug))
		return
	}
	d, err := intent.OrganizationsReady(r.Context(), rt.orgs)
	if err != nil {
		intent.WriteRefusal(w, err)
		return
	}
	exists := d.Cache.Get(d.ClusterID, "organization", "", slug) != nil
	if !exists {
		_, _, err := intent.ReadOrganization(r.Context(), d, slug)
		if err != nil && !errors.Is(err, gitwrite.ErrNotFound) {
			intent.WriteRefusal(w, err)
			return
		}
		exists = err == nil
	}
	writeJSON(w, http.StatusOK, map[string]any{"organization": slug, "exists": exists})
}
