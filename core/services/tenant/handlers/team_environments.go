package handlers

// team_environments.go — the Environments of an Organization, from which the
// Team page lets an owner or an administrator choose those in which a member
// changes Applications (ACC-671). They are files beside the Organization's
// record, so this service asks catalyst-api, and keeps no copy: a name that is
// offered here is judged again when the record takes it.

import (
	"context"
	"log/slog"
	"net/http"

	"github.com/openova-io/openova/core/services/shared/orgmembers"
	"github.com/openova-io/openova/core/services/shared/respond"
)

// ListEnvironments answers the names of an Organization's Environments
// (owner/admin only: who gives a role chooses from them).
func (h *Handler) ListEnvironments(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if _, ok := h.requireOwnerOrAdmin(w, r, id); !ok {
		return
	}
	tenant, err := h.teamStore().GetTenant(r.Context(), id)
	if err != nil {
		storeFailed(w, err, "failed to read the organization")
		return
	}
	if tenant == nil {
		respond.Error(w, http.StatusNotFound, "organization not found")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), peopleTimeout)
	defer cancel()
	names, err := h.TeamRecord.environments(ctx, tenant.Subdomain, id)
	if err != nil {
		slog.Warn("team: the environments could not be read", "tenant_id", id, "error", err)
		respond.Error(w, http.StatusBadGateway, "The Environments could not be read. Try again in a moment.")
		return
	}
	respond.OK(w, orgmembers.OrganizationEnvironments{Environments: names})
}
