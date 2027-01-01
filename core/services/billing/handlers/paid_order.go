package handlers

import (
	"log/slog"
	"net/http"

	"github.com/openova-io/openova/core/services/shared/middleware"
	"github.com/openova-io/openova/core/services/shared/respond"
)

// PaidOrder answers GET /billing/tenants/{id}/paid-order: the order this
// Organization has paid, with what was bought, in the words of the launch
// call. Billing holds the debit, so it is the only service that can say an
// order is paid; the tenant service and provisioning ask here instead of
// reading it from a record of their own.
//
// It answers the customer who paid and a superadmin. Everybody else gets the
// 404 of an Organization without a paid order.
func (h *Handler) PaidOrder(w http.ResponseWriter, r *http.Request) {
	tenantID := r.PathValue("id")
	order, err := h.Store.PaidOrderOfTenant(r.Context(), tenantID)
	if err != nil {
		slog.Error("paid order is not read", "tenant_id", tenantID, "error", err)
		respond.Error(w, http.StatusInternalServerError, "failed to read the order")
		return
	}
	if order != nil && requireAdmin(r) != nil {
		customer, err := h.Store.GetCustomerByUserID(r.Context(), middleware.UserIDFromContext(r.Context()))
		if err != nil {
			slog.Error("customer of a paid order is not read", "tenant_id", tenantID, "error", err)
			respond.Error(w, http.StatusInternalServerError, "failed to read the order")
			return
		}
		if customer == nil || customer.ID != order.CustomerID {
			order = nil
		}
	}
	if order == nil {
		respond.Error(w, http.StatusNotFound, "no paid order")
		return
	}
	respond.OK(w, settlementLaunchBody(order))
}

// InternalPaid answers GET /billing/internal/organizations/{id}/paid: whether
// an order of this Organization is paid, and nothing about the order. The
// organizations service asks before it gives the name of an unpaid order away,
// and removes the record of that order then. An order that is being paid back is
// paid until the money is back: its pay-back needs the record.
//
// Both answers are a 200 that says so. "Not paid" is never a 404, which an
// older billing or a wrong address would give too.
func (h *Handler) InternalPaid(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	paid, err := h.Store.HoldsPayment(r.Context(), id)
	if err != nil {
		slog.Error("paid order is not read", "tenant_id", id, "error", err)
		respond.Error(w, http.StatusInternalServerError, "failed to read the order")
		return
	}
	respond.OK(w, map[string]any{"organization_id": id, "paid": paid})
}
