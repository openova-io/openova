package handlers

import (
	"log/slog"
	"net/http"

	"github.com/openova-io/openova/core/services/billing/store"
	"github.com/openova-io/openova/core/services/shared/middleware"
	"github.com/openova-io/openova/core/services/shared/respond"
)

// PaidBackOrder answers GET /billing/tenants/{id}/paid-back: how much of an
// order's payment went back, why and when. Like PaidOrder it answers the
// customer who paid and a superadmin; everybody else gets the 404 of an
// Organization without a pay-back.
func (h *Handler) PaidBackOrder(w http.ResponseWriter, r *http.Request) {
	tenantID := r.PathValue("id")
	back, err := h.Store.PaidBackOrderOfTenant(r.Context(), tenantID)
	if err == nil && back != nil && requireAdmin(r) != nil {
		var customer *store.Customer
		customer, err = h.Store.GetCustomerByUserID(r.Context(), middleware.UserIDFromContext(r.Context()))
		if customer == nil || customer.ID != back.CustomerID {
			back = nil
		}
	}
	if err != nil {
		slog.Error("paid back order is not read", "tenant_id", tenantID, "error", err)
		respond.Error(w, http.StatusInternalServerError, "failed to read the order")
		return
	}
	if back == nil {
		respond.Error(w, http.StatusNotFound, "no order was paid back")
		return
	}
	respond.OK(w, struct {
		*store.PaidBackOrder
		Currency string `json:"currency"`
	}{back, store.CreditCurrency})
}
