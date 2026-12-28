package handlers

// Who reads a provision.
//
// The provision of an Organization (its state, steps with their messages,
// order, plan, Applications, subdomain and times) goes to a member of the
// Organization and to the superadmin role, and to nobody else: main.go lets
// only a verified caller in (NeedsIdentity), and the reads here ask whether he
// is a member (mayRead). The storefront's waiting page sends the session the
// customer bought with.

import (
	"context"
	"net/http"

	"github.com/openova-io/openova/core/services/provisioning/store"
	"github.com/openova-io/openova/core/services/shared/respond"
)

// provisionStore is the part of the store the two reads use.
type provisionStore interface {
	GetProvision(ctx context.Context, id string) (*store.Provision, error)
	GetProvisionByTenant(ctx context.Context, tenantID string) (*store.Provision, error)
}

func (h *Handler) provisions() provisionStore {
	if h.Provisions != nil {
		return h.Provisions
	}
	return h.Store
}

// GetStatus returns the provision by ID. Whose it is stands in the record, so
// the record is read before the caller's membership is.
func (h *Handler) GetStatus(w http.ResponseWriter, r *http.Request) {
	p, err := h.provisions().GetProvision(r.Context(), r.PathValue("id"))
	if err == nil && p != nil {
		if refusal := h.mayRead(r, p.TenantID); refusal != nil {
			respond.Error(w, refusal.status, refusal.msg)
			return
		}
	}
	answerProvision(w, p, err, "provision not found")
}

// GetByTenant returns the provision of a given Organization.
func (h *Handler) GetByTenant(w http.ResponseWriter, r *http.Request) {
	orgID := r.PathValue("tenantId")
	if refusal := h.mayRead(r, orgID); refusal != nil {
		respond.Error(w, refusal.status, refusal.msg)
		return
	}
	p, err := h.provisions().GetProvisionByTenant(r.Context(), orgID)
	answerProvision(w, p, err, "provision not found for tenant")
}

func answerProvision(w http.ResponseWriter, p *store.Provision, err error, missing string) {
	if err != nil {
		respond.Error(w, http.StatusInternalServerError, "failed to get provision")
		return
	}
	if p == nil {
		respond.Error(w, http.StatusNotFound, missing)
		return
	}
	if p.Steps == nil {
		p.Steps = []store.ProvisionStep{} // a list to its readers, never null
	}
	respond.OK(w, p)
}
