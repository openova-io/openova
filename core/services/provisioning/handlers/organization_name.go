package handlers

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"

	"github.com/openova-io/openova/core/services/shared/respond"
)

// organizationNamePath is the prefix of the name check. The tenant service asks
// it for the storefront, whose visitor chooses a name before he signs in, so it
// needs no verified caller (NeedsIdentity). It says no more than the public name
// check that asks it: whether a name is taken.
const organizationNamePath = "/provisioning/organization-names/"

// CheckOrganizationName tells the tenant service whether an Organization of
// this Sovereign already holds the name {slug}, also one the tenant service
// has no row for:
//
//	GET /provisioning/organization-names/{slug} → 200 {"slug","taken"}
//
// Only catalyst-api knows every Organization, so it is asked with this
// service's own ServiceAccount. Without its clear answer this one is 503,
// never "not taken".
func (h *Handler) CheckOrganizationName(w http.ResponseWriter, r *http.Request) {
	slug := r.PathValue("slug")
	if !validTenantSlug(slug) {
		respond.Error(w, http.StatusBadRequest, "not the name of an Organization")
		return
	}
	if h.OrganizationAPI == nil {
		respond.Error(w, http.StatusServiceUnavailable, "the Organizations cannot be read")
		return
	}
	taken, err := h.OrganizationAPI.organizationExists(r.Context(), slug)
	if err != nil {
		slog.Error("organization name check failed", "slug", slug, "error", err)
		respond.Error(w, http.StatusServiceUnavailable, "the Organizations cannot be read")
		return
	}
	respond.OK(w, map[string]any{"slug": slug, "taken": taken})
}

// organizationExists asks catalyst-api whether an Organization holds the name
// slug. Every answer but 200 with a boolean "exists" is an error, also that of
// a catalyst-api that does not serve the route yet.
func (a *OrganizationAPI) organizationExists(ctx context.Context, slug string) (bool, error) {
	status, answer, err := a.call(ctx, http.MethodGet, internalOrganizationsPath+"/"+slug, nil)
	if err != nil {
		return false, fmt.Errorf("ask catalyst-api for the Organization %s: %w", slug, err)
	}
	exists, ok := answer["exists"].(bool)
	if status != http.StatusOK || !ok {
		return false, fmt.Errorf("catalyst-api answered %d for the Organization %s: %v", status, slug, answer)
	}
	return exists, nil
}
