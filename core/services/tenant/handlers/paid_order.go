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

// personWait is the request's context for a change that may have to wait.
func personWait(r *http.Request) (context.Context, context.CancelFunc) {
	return context.WithTimeout(r.Context(), userWait)
}

// waitedInVain tells whether err is the end of the wait: the wait's own time is
// over, or the store says that the other change had not ended.
func waitedInVain(wait context.Context, err error) bool {
	return wait.Err() != nil || errors.Is(err, store.ErrAnotherChange)
}

// stillChanging tells a person that his wait ended before the other change did.
func stillChanging(w http.ResponseWriter, id string, err error) {
	slog.Warn("the request ended while it waited for another change of the Organization", "tenant_id", id, "error", err)
	respond.Error(w, http.StatusServiceUnavailable, "another change of this organization is still running, try again")
}

// storeFailure is the status of an answer to a store that failed: 503 when a
// read ended before the database had answered, which the same request may well
// get next time, 500 otherwise. What the store did not say is never answered as
// if it had: not as "not found", not as a free name.
func storeFailure(err error) int {
	if errors.Is(err, store.ErrReadEnded) {
		return http.StatusServiceUnavailable
	}
	return http.StatusInternalServerError
}

// storeFailed answers a request the store failed; failed says what did not
// happen.
func storeFailed(w http.ResponseWriter, err error, failed string) {
	status := storeFailure(err)
	if status == http.StatusServiceUnavailable {
		failed += ": the database did not answer in time, try again"
	}
	respond.Error(w, status, failed)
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
	recordChanger
	ownerRestorer
}

// ownerRestorer is the part of the store that gives a restored Organization
// its owner back.
type ownerRestorer interface {
	ListMembers(ctx context.Context, tenantID string) ([]store.Member, error)
	AddMember(ctx context.Context, m *store.Member) error
}

// restoreOwner makes the owner a member again when no member is left. Only the
// deletion empties the list (members_consumer.go), and without a membership the
// restored Organization is missing from its owner's list. The other members are
// gone with the purge; the owner invites them again. Repeating it adds no
// second owner.
func restoreOwner(ctx context.Context, s ownerRestorer, tenant *store.Tenant) error {
	if tenant.OwnerID == "" {
		return nil
	}
	members, err := s.ListMembers(ctx, tenant.ID)
	if err != nil || len(members) > 0 {
		return err
	}
	return s.AddMember(ctx, &store.Member{
		TenantID: tenant.ID, UserID: tenant.OwnerID, Email: tenant.OwnerEmail, Role: "owner",
		JoinedAt: time.Now().UTC(),
	})
}

// setStatus is AdminUpdateStatus after its checks of the request.
//
// provisioning is never written as a status: it asks for a launch, and only an
// Organization that was launched and does not run, or whose order billing says
// is paid, gets one. Nor can a status be set that says an order which was never
// launched runs. All of it is decided on the record as it is at the moment of
// the write.
func (h *Handler) setStatus(w http.ResponseWriter, r *http.Request, s adminStore, id, status string) {
	var instead func() // the answer in place of a plain write
	conflict := func(sentence string) func() {
		return func() { respond.Error(w, http.StatusConflict, sentence) }
	}
	tenant, refused := changeOrganization(w, r, s, id, "tenant not found", "failed to update tenant status",
		func(t *store.Tenant) error {
			instead = nil
			switch from := t.Status; {
			case status == statusProvisioning && from == statusPendingPayment:
				instead = func() { h.launchIfPaid(w, r, s, id) }
			case status == statusProvisioning && relaunchable(t):
				named := namesAnOrder(t)
				instead = func() { h.relaunch(w, r, s, id, from, named) }
			case status == statusProvisioning && from == statusDeleted:
				instead = conflict("this Organization was deleted; nothing was changed")
			case status == statusProvisioning:
				instead = conflict("this Organization is already launched; nothing was changed")
			case status != statusDeleted && from == statusPendingPayment:
				instead = conflict("this Organization is not launched yet; nothing was changed")
			default:
				t.Status = status
				return nil
			}
			return errNoPlainWrite
		})
	switch {
	case refused != nil:
		instead()
	case tenant != nil && status != statusDeleted:
		// Any status but deleted restores a deleted Organization, and its
		// owner gets it back.
		if err := restoreOwner(r.Context(), s, tenant); err != nil {
			slog.Error("failed to restore the owner as member", "tenant_id", id, "error", err)
			respond.Error(w, storeFailure(err), "the status is set, but the owner has no access yet; send the request again")
			return
		}
		respond.OK(w, tenant)
	case tenant != nil:
		respond.OK(w, tenant)
	}
}

// errNoPlainWrite refuses a status that is not simply written.
var errNoPlainWrite = errors.New("this status is not written as it is")

// launchIfPaid launches an order that waits for billing, when billing says that
// it is paid, with what was paid.
func (h *Handler) launchIfPaid(w http.ResponseWriter, r *http.Request, s launchStore, id string) {
	switch paid, ok := h.askForPaidOrder(w, r, id); {
	case !ok:
	case paid == nil:
		notPaid(w)
	default:
		h.adminRelaunch(w, r, s, id, statusPendingPayment, launchCommerce(*paid))
	}
}

// relaunch launches an Organization again whose launch failed or got stuck, with
// what billing says was paid. The record is no statement of that: its owner can
// change it, and it may lack its order. Where billing holds no paid order, a
// record that names one (named) is not launched, and one that names none is
// launched as it is: it was never sold.
func (h *Handler) relaunch(w http.ResponseWriter, r *http.Request, s launchStore, id, from string, named bool) {
	switch paid, ok := h.askForPaidOrder(w, r, id); {
	case !ok:
	case paid != nil:
		h.adminRelaunch(w, r, s, id, from, launchedAlready(launchCommerce(*paid)))
	case named:
		notPaid(w)
	default:
		h.adminRelaunch(w, r, s, id, from, store.Commerce{})
	}
}

// notPaid answers a launch of an order that billing does not hold as paid.
func notPaid(w http.ResponseWriter) {
	respond.Error(w, http.StatusConflict, "this order is not paid; nothing was changed")
}

// askForPaidOrder is paidOrder for a person: false means that billing did not
// say, and that he is told so.
func (h *Handler) askForPaidOrder(w http.ResponseWriter, r *http.Request, id string) (*launchRequest, bool) {
	paid, err := h.paidOrder(r.Context(), r.Header.Get("Authorization"), id)
	if err != nil {
		slog.Error("launch: billing did not say whether the order is paid", "tenant_id", id, "error", err)
		respond.Error(w, http.StatusServiceUnavailable, "billing did not say whether this order is paid; nothing was changed, try again")
		return nil, false
	}
	return paid, true
}
