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
	"strings"
	"time"
	"unicode/utf8"

	"github.com/openova-io/openova/core/services/billing/store"
	"github.com/openova-io/openova/core/services/shared/middleware"
	"github.com/openova-io/openova/core/services/shared/respond"
)

// maxPayBackReason is the longest reason, in characters.
const maxPayBackReason = 500

// payBackAnswer is how long a person's request goes on with the pay-back. The
// sovereign-admin console waits 3 seconds for billing; what is not ended by then
// is left to the sweep, and the answer says so.
const payBackAnswer = 2 * time.Second

// organizationRuns: the organizations service keeps the Organization, because
// it runs or is being set up. The order stays paid.
type organizationRuns struct{ status string }

func (e *organizationRuns) Error() string {
	return fmt.Sprintf("the Organization is %q", e.status)
}

// PayBackOrder serves POST /billing/admin/orders/{id}/pay-back with the body
// {"reason": "..."}: a sovereign-admin pays an order back whose launch failed
// for good. 200 = the money is back, with the record; a repeat gets the same
// record and moves no money. 202 = it began and is taken up again by itself.
// 409 = nothing is paid back, and why.
func (h *Handler) PayBackOrder(w http.ResponseWriter, r *http.Request) {
	if err := requireVoucherIssuer(r); err != nil {
		respond.Error(w, http.StatusForbidden, err.Error())
		return
	}
	var in struct {
		Reason string `json:"reason"`
	}
	if err := decodeErasureBody(w, r, &in); err != nil {
		respond.Error(w, http.StatusBadRequest, "invalid request body")
		return
	}
	in.Reason = strings.TrimSpace(in.Reason)
	if n := utf8.RuneCountInString(in.Reason); n == 0 || n > maxPayBackReason {
		respond.Error(w, http.StatusBadRequest, fmt.Sprintf("reason is required, at most %d characters", maxPayBackReason))
		return
	}
	by := middleware.UserIDFromContext(r.Context())
	if by == "" {
		respond.Error(w, http.StatusUnauthorized, "missing user identity")
		return
	}

	begun, err := h.Store.BeginPayBack(r.Context(), r.PathValue("id"), by, in.Reason)
	var refused *store.PayBackRefusedError
	switch {
	case errors.Is(err, store.ErrUnknownOrder):
		respond.Error(w, http.StatusNotFound, "order not found")
		return
	case errors.As(err, &refused):
		respond.Error(w, http.StatusConflict, refused.Reason+"; nothing was paid back")
		return
	case err != nil:
		slog.Error("pay back: not begun", "order_id", r.PathValue("id"), "error", err)
		respond.Error(w, http.StatusInternalServerError, "the pay-back did not begin; send the request again")
		return
	}
	soon, cancel := context.WithTimeout(r.Context(), payBackAnswer)
	defer cancel()
	paid, err := h.finishPayBack(soon, begun)
	var runs *organizationRuns
	switch {
	case errors.As(err, &runs):
		respond.Error(w, http.StatusConflict, runs.Error()+" and is kept; nothing was paid back")
	case errors.Is(err, errWithdrawn):
		respond.Error(w, http.StatusConflict, err.Error()+"; nothing was paid back")
	case err != nil:
		slog.Error("pay back: begun and not finished; the next sweep goes on", "order_id", begun.OrderID, "error", err)
		respond.JSON(w, http.StatusAccepted, begun)
	default:
		respond.OK(w, paid)
	}
}

// finishPayBack takes a begun pay-back to its end: the Organization is closed
// for good, and only then the money moves. It may run again after any step, and
// twice at the same moment.
//
// Who wins against a launch is decided by the organizations service, on its
// record, in one write: a launch that is written first keeps the Organization
// and the pay-back is withdrawn; after the closure no launch is written.
func (h *Handler) finishPayBack(ctx context.Context, p *store.PayBack) (*store.PayBack, error) {
	if p.PaidAt != nil {
		return p, nil
	}
	attempt, open, err := h.Store.TryPayBack(ctx, p.OrderID)
	if err != nil {
		return nil, err
	}
	if !open { // another one ended or withdrew it meanwhile
		return h.endedPayBack(ctx, p.OrderID)
	}
	err = h.closeOrganization(ctx, p.TenantID)
	var runs *organizationRuns
	if errors.As(err, &runs) {
		if err := h.Store.WithdrawPayBack(ctx, p.OrderID, attempt); err != nil {
			return nil, err
		}
		slog.Warn("pay back: withdrawn, the Organization is kept", "order_id", p.OrderID, "tenant_id", p.TenantID,
			"status", runs.status, "requested_by", p.RequestedBy)
		if ended, err := h.endedPayBack(ctx, p.OrderID); err == nil {
			return ended, nil // another attempt was told of the closure and paid
		}
		return nil, runs
	}
	if err != nil {
		return nil, err
	}
	paid, err := h.Store.PayOrderBack(ctx, p)
	if err != nil {
		return nil, err
	}
	slog.Info("an order was paid back", "order_id", paid.OrderID, "tenant_id", paid.TenantID, "requested_by", paid.RequestedBy,
		"amount_micro_omr", paid.AmountMicroOMR, "voucher_micro_omr", paid.VoucherMicroOMR)
	return paid, nil
}

// errWithdrawn: another request was told meanwhile that the Organization is
// kept, and took the record away. Nothing goes on by itself.
var errWithdrawn = errors.New("the pay-back was withdrawn, because the Organization is kept")

// endedPayBack is the record of an order that is paid back, errWithdrawn when
// there is no record any more.
func (h *Handler) endedPayBack(ctx context.Context, orderID string) (*store.PayBack, error) {
	p, err := h.Store.PayBackOfOrder(ctx, orderID)
	if err != nil {
		return nil, err
	}
	if p == nil {
		return nil, errWithdrawn
	}
	if p.PaidAt == nil {
		return nil, errors.New("the pay-back is not paid")
	}
	return p, nil
}

// closeOrganization asks the organizations service to close the Organization
// for good. nil = it is closed. A lost answer is an error: the question is
// asked again, and a repeat is safe there.
func (h *Handler) closeOrganization(ctx context.Context, tenantID string) error {
	if h.TenantURL == "" {
		return errors.New("no address of the organizations service")
	}
	wait, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(wait, http.MethodPost,
		h.TenantURL+"/tenant/internal/tenants/"+url.PathEscape(tenantID)+"/close-unlaunched", nil)
	if err != nil {
		return fmt.Errorf("close Organization %s: %w", tenantID, err)
	}
	resp, err := h.callTenant(req)
	if err != nil {
		return fmt.Errorf("close Organization %s: %w", tenantID, err)
	}
	defer func() { _ = resp.Body.Close() }()
	var answer struct {
		Status string `json:"status"`
		Error  string `json:"error"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&answer); err != nil {
		return fmt.Errorf("close Organization %s: the answer %d is not read: %w", tenantID, resp.StatusCode, err)
	}
	switch {
	case resp.StatusCode == http.StatusOK && answer.Status == "deleted":
		return nil
	case resp.StatusCode == http.StatusConflict && answer.Status != "":
		return &organizationRuns{status: answer.Status}
	case resp.StatusCode == http.StatusNotFound && answer.Error != "":
		// No record alone does not say that it was deleted; the deletion
		// billing was told of does (as in CloseDeletedOrder).
		deleted, err := h.Store.OrganizationDeleted(ctx, tenantID)
		if err == nil && !deleted {
			err = fmt.Errorf("close Organization %s: there is no record of it, and none of its deletion", tenantID)
		}
		return err
	}
	return fmt.Errorf("close Organization %s: the organizations service answered %d", tenantID, resp.StatusCode)
}

// payBackResumer takes up the pay-backs that began and did not end.
type payBackResumer interface {
	resumePayBacks(ctx context.Context, limit int)
}

func (h *Handler) resumePayBacks(ctx context.Context, limit int) {
	begun, err := h.Store.ListBegunPayBacks(ctx, limit)
	if err != nil {
		slog.Error("pay back: the begun ones are not read; the next sweep tries again", "error", err)
		return
	}
	for i := range begun {
		if _, err := h.finishPayBack(ctx, &begun[i]); err != nil {
			slog.Error("pay back: not finished", "order_id", begun[i].OrderID, "requested_at", begun[i].RequestedAt, "error", err)
		}
	}
}
