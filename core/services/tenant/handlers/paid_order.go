package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"time"

	"github.com/openova-io/openova/core/services/shared/respond"
	"github.com/openova-io/openova/core/services/tenant/store"
)

// userWait is how long a person waits for another change of the same
// Organization before he is told so. A launch that has begun goes on.
const userWait = 5 * time.Second

// stillChanging tells a person that his wait ended before the other change did.
func stillChanging(w http.ResponseWriter, id string, err error) {
	slog.Warn("the request ended while it waited for another change of the Organization", "tenant_id", id, "error", err)
	respond.Error(w, http.StatusServiceUnavailable, "another change of this organization is still running, try again")
}

// defaultBillingURL is billing inside the cluster.
const defaultBillingURL = "http://billing.org-services.svc.cluster.local:8085"

// billingClient asks billing for one order; a person waits for the answer.
var billingClient = &http.Client{Timeout: 5 * time.Second}

// paidOrder asks billing for the paid order of a tenant, with the sign-in of
// the administrator who asks. nil without an error: billing knows no paid order.
//
// Only billing's word makes an order a paid one; nothing on the tenant's record
// does.
func (h *Handler) paidOrder(ctx context.Context, authorization, id string) (*launchRequest, error) {
	base := h.BillingURL
	if base == "" {
		base = defaultBillingURL
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/billing/tenants/"+url.PathEscape(id)+"/paid-order", nil)
	if err != nil {
		return nil, fmt.Errorf("ask billing for the paid order: %w", err)
	}
	req.Header.Set("Authorization", authorization)
	resp, err := billingClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("ask billing for the paid order: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusNotFound:
		return nil, nil
	default:
		return nil, fmt.Errorf("ask billing for the paid order: billing answered %d", resp.StatusCode)
	}
	var paid launchRequest
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&paid); err != nil {
		return nil, fmt.Errorf("read the paid order from billing: %w", err)
	}
	if paid.OrderID == "" {
		return nil, errors.New("read the paid order from billing: it names no order")
	}
	return &paid, nil
}

// adminStore is the part of the store AdminUpdateStatus needs.
type adminStore interface {
	paidStore
	UpdateTenant(ctx context.Context, id string, t *store.Tenant) error
}

// setStatus is AdminUpdateStatus after its checks of the request.
//
// provisioning is never written as a status: it asks for a launch, and only an
// Organization that was launched and does not run, or whose order billing says
// is paid, gets one. Nor can a status be set that says an order which was never
// launched runs.
func (h *Handler) setStatus(w http.ResponseWriter, r *http.Request, s adminStore, id, status string) {
	tenant, err := s.GetTenant(r.Context(), id)
	if err != nil {
		respond.Error(w, http.StatusInternalServerError, "failed to get tenant")
		return
	}
	if tenant == nil {
		respond.Error(w, http.StatusNotFound, "tenant not found")
		return
	}
	switch {
	case status == statusProvisioning && tenant.Status == statusPendingPayment:
		h.launchIfPaid(w, r, s, id)
	case status == statusProvisioning && relaunchable(tenant):
		h.adminRelaunch(w, r, s, id, tenant.Status, store.Commerce{})
	case status == statusProvisioning && tenant.Status == statusDeleted:
		respond.Error(w, http.StatusConflict, "this Organization was deleted; nothing was changed")
	case status == statusProvisioning:
		respond.Error(w, http.StatusConflict, "this Organization is already launched; nothing was changed")
	case status != statusDeleted && tenant.Status == statusPendingPayment:
		respond.Error(w, http.StatusConflict, "this Organization is not launched yet; nothing was changed")
	default:
		tenant.Status = status
		if err := s.UpdateTenant(r.Context(), id, tenant); err != nil {
			respond.Error(w, http.StatusInternalServerError, "failed to update tenant status")
			return
		}
		respond.OK(w, tenant)
	}
}

// launchIfPaid launches an order that waits for billing, when billing says that
// it is paid, with what was paid.
func (h *Handler) launchIfPaid(w http.ResponseWriter, r *http.Request, s launchStore, id string) {
	paid, err := h.paidOrder(r.Context(), r.Header.Get("Authorization"), id)
	if err != nil {
		slog.Error("launch: billing did not say whether the order is paid", "tenant_id", id, "error", err)
		respond.Error(w, http.StatusServiceUnavailable, "billing did not say whether this order is paid; nothing was changed, try again")
		return
	}
	if paid == nil {
		respond.Error(w, http.StatusConflict, "this order is not paid; nothing was changed")
		return
	}
	h.adminRelaunch(w, r, s, id, statusPendingPayment, launchCommerce(*paid))
}
