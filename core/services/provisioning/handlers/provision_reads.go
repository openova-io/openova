package handlers

// Who reads a provision, and how much of it.
//
// The storefront's waiting page reads the provision of a customer who has no
// session yet, so both reads answer without a sign-in. What such a caller gets
// is what that page shows: the state, and each step with its state, and the
// message of a step that failed. The rest of the record (its order, plan,
// Applications, subdomain and times) goes to a member of the Organization and
// to the superadmin role.

import (
	"context"
	"net/http"

	"github.com/openova-io/openova/core/services/provisioning/store"
	"github.com/openova-io/openova/core/services/shared/middleware"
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

// GetStatus returns the provision status by ID.
func (h *Handler) GetStatus(w http.ResponseWriter, r *http.Request) {
	p, err := h.provisions().GetProvision(r.Context(), r.PathValue("id"))
	h.answerProvision(w, r, p, err, "provision not found")
}

// GetByTenant returns the provision status for a given tenant.
func (h *Handler) GetByTenant(w http.ResponseWriter, r *http.Request) {
	p, err := h.provisions().GetProvisionByTenant(r.Context(), r.PathValue("tenantId"))
	h.answerProvision(w, r, p, err, "provision not found for tenant")
}

// publicProvision is what a caller who is not a member reads.
type publicProvision struct {
	Status string       `json:"status"`
	Steps  []publicStep `json:"steps"`
}

type publicStep struct {
	Name    string `json:"name"`
	Status  string `json:"status"`
	Message string `json:"message,omitempty"`
}

func publicView(p *store.Provision) publicProvision {
	view := publicProvision{Status: p.Status, Steps: make([]publicStep, 0, len(p.Steps))}
	for _, s := range p.Steps {
		step := publicStep{Name: s.Name, Status: s.Status}
		if s.Status == "failed" {
			step.Message = s.Message
		}
		view.Steps = append(view.Steps, step)
	}
	return view
}

func (h *Handler) answerProvision(w http.ResponseWriter, r *http.Request, p *store.Provision, err error, missing string) {
	if err != nil {
		respond.Error(w, http.StatusInternalServerError, "failed to get provision")
		return
	}
	if p == nil {
		respond.Error(w, http.StatusNotFound, missing)
		return
	}
	switch {
	case middleware.UserIDFromContext(r.Context()) == "":
		respond.OK(w, publicView(p))
		return
	case middleware.RoleFromContext(r.Context()) == "superadmin":
		respond.OK(w, p)
		return
	}
	if _, refusal := h.callerRole(r, p.TenantID); refusal != nil {
		// Whether the caller is a member is not known: saying so keeps a
		// member's console from taking the short answer for the record.
		if refusal.status == http.StatusBadGateway {
			respond.Error(w, refusal.status, refusal.msg)
			return
		}
		respond.OK(w, publicView(p))
		return
	}
	respond.OK(w, p)
}
