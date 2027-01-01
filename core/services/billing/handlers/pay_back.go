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
// it runs, is being set up or has ready Applications, or does not withdraw a
// change; refused is why. The order stays paid.
type organizationRuns struct {
	status       string
	applications []string
	refused      string
}

func (e *organizationRuns) Error() string {
	if e.refused != "" {
		return e.refused
	}
	if len(e.applications) > 0 {
		return "the Organization is in use, these Applications of it are ready: " + strings.Join(e.applications, ", ")
	}
	return fmt.Sprintf("the Organization is %q", e.status)
}

// payBackPreview says what a pay-back of the order would do at this moment.
// Deletes: the Organization and its data are deleted for good. Change: the order
// changes an Organization that runs; that change is withdrawn and the
// Organization stays, and FailedFor is why the change is not in force. Refused:
// nothing would be paid back, and why.
type payBackPreview struct {
	OrderID         string           `json:"order_id"`
	Organization    *organizationNow `json:"organization"`
	LaunchStartedAt *time.Time       `json:"launch_started_at"`
	Deletes         bool             `json:"deletes"`
	Refused         string           `json:"refused"`
	Change          bool             `json:"change"`
	FailedFor       string           `json:"failed_for,omitempty"`
}

// organizationNow is the Organization as the organizations service sees it at
// the moment of the answer: its record, and what of it is ready in the cluster.
type organizationNow struct {
	Name         string   `json:"name"`
	Slug         string   `json:"slug"`
	Status       string   `json:"status"`
	Applications []string `json:"applications"`
	closes       bool
	refused      string
	failedFor    string
}

const organizationIsDeleted = "deleted"

// LookAtPayBack serves GET /billing/admin/orders/{id}/pay-back: what a
// sovereign-admin reads before he confirms. It changes nothing. 503 = the
// Organization cannot be read, so nobody knows what would be deleted.
func (h *Handler) LookAtPayBack(w http.ResponseWriter, r *http.Request) {
	if err := requireVoucherIssuer(r); err != nil {
		respond.Error(w, http.StatusForbidden, err.Error())
		return
	}
	order, ok := h.checkPayBack(w, r)
	if !ok {
		return
	}
	answer := payBackPreview{OrderID: r.PathValue("id"), LaunchStartedAt: order.LaunchStartedAt, Refused: order.Refused, Change: order.Change != ""}
	if order.Record != nil && answer.Refused == "" {
		answer.Refused = "it is already being paid back"
	}
	if answer.Refused == "" {
		soon, cancel := context.WithTimeout(r.Context(), payBackAnswer)
		defer cancel()
		now, refused, ok := h.organizationOf(soon, w, order)
		if !ok {
			return
		}
		if now != nil {
			answer.FailedFor = now.failedFor
		}
		answer.Organization, answer.Refused = now, refused
		answer.Deletes = refused == "" && !answer.Change && now.Status != organizationIsDeleted
	}
	respond.OK(w, answer)
}

// checkPayBack reads the order of the path. false = answered.
func (h *Handler) checkPayBack(w http.ResponseWriter, r *http.Request) (*store.PayBackCheck, bool) {
	order, err := h.Store.CheckPayBack(r.Context(), r.PathValue("id"))
	switch {
	case errors.Is(err, store.ErrUnknownOrder):
		respond.Error(w, http.StatusNotFound, "order not found")
	case err != nil:
		slog.Error("pay back: the order is not read", "order_id", r.PathValue("id"), "error", err)
		respond.Error(w, http.StatusInternalServerError, "the pay-back did not begin; send the request again")
	default:
		return order, true
	}
	return nil, false
}

// organizationOf reads the Organization and says why its order is not paid back,
// "" when it can be. false = it cannot be read, which is answered.
func (h *Handler) organizationOf(ctx context.Context, w http.ResponseWriter, order *store.PayBackCheck) (now *organizationNow, refused string, ok bool) {
	now, err := h.lookAtOrganization(ctx, order.TenantID, order.Change)
	switch {
	case err != nil:
		slog.Error("pay back: the Organization is not read, nothing begins", "tenant_id", order.TenantID, "error", err)
		respond.Error(w, http.StatusServiceUnavailable, "the Organization cannot be read; nothing was paid back, try again")
		return nil, "", false
	case now == nil:
		return nil, "there is no record of its Organization, and it is not known that it was deleted", true
	case !now.closes:
		return now, (&organizationRuns{status: now.Status, applications: now.Applications, refused: now.refused}).Error(), true
	}
	return now, "", true
}

// PayBackOrder serves POST /billing/admin/orders/{id}/pay-back with the body
// {"reason": "...", "organization": "..."}: a sovereign-admin pays an order back
// whose launch failed for good. The Organization and its data are deleted with
// it, so organization is its name as he typed it, compared with the name of this
// moment. It is not needed for one that is deleted already, nor for a change of
// one that runs, which is withdrawn while the Organization stays. 200 = the money is back, with the record; a repeat gets the same
// record and moves no money. 202 = it began and is taken up again by itself.
// 409 = nothing is paid back, and why.
func (h *Handler) PayBackOrder(w http.ResponseWriter, r *http.Request) {
	if err := requireVoucherIssuer(r); err != nil {
		respond.Error(w, http.StatusForbidden, err.Error())
		return
	}
	var in struct {
		Reason       string `json:"reason"`
		Organization string `json:"organization"`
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

	soon, cancel := context.WithTimeout(r.Context(), payBackAnswer)
	defer cancel()
	order, ok := h.checkPayBack(w, r)
	if !ok {
		return
	}
	// One that began was confirmed already: the repeat goes on with it.
	if order.Record == nil && order.Refused == "" {
		now, refused, ok := h.organizationOf(soon, w, order)
		switch {
		case !ok:
			return
		case refused != "":
			respond.Error(w, http.StatusConflict, refused+"; nothing was paid back")
			return
		case order.Change == "" && now.Status != organizationIsDeleted && strings.TrimSpace(in.Organization) != strings.TrimSpace(now.Name):
			respond.Error(w, http.StatusBadRequest, fmt.Sprintf(
				"the Organization and all its data are deleted for good: organization must be its name, %q; nothing was paid back", now.Name))
			return
		}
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
	paid, err := h.finishPayBack(soon, begun)
	var runs *organizationRuns
	switch {
	case errors.As(err, &runs):
		respond.Error(w, http.StatusConflict, runs.Error()+"; it is kept and nothing was paid back")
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
// for good, or the change of a running one is withdrawn, and only then the money moves. It may run again after any step, and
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
	err = h.closeOrganization(ctx, p.TenantID, p.Change)
	var runs *organizationRuns
	if errors.As(err, &runs) {
		if err := h.Store.WithdrawPayBack(ctx, p.OrderID, attempt); err != nil {
			return nil, err
		}
		slog.Warn("pay back: withdrawn, the Organization is kept", "order_id", p.OrderID, "tenant_id", p.TenantID,
			"status", runs.status, "applications", runs.applications, "refused", runs.refused, "requested_by", p.RequestedBy)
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
// for good, or to withdraw the change of the order change. nil = it is done. A
// lost answer is an error: the question is asked again, and a repeat is safe
// there.
func (h *Handler) closeOrganization(ctx context.Context, tenantID, change string) error {
	answer, code, err := h.askUnlaunched(ctx, http.MethodPost, tenantID, change)
	if err != nil {
		return err
	}
	switch {
	case code == http.StatusOK && answer.Status == organizationIsDeleted:
		return nil
	case change != "" && code == http.StatusOK && answer.Withdraws != nil && *answer.Withdraws:
		return nil
	case code == http.StatusConflict && answer.Status != "":
		return &organizationRuns{status: answer.Status, applications: answer.Applications, refused: answer.Refused}
	case code == http.StatusNotFound && answer.Error != "":
		// No record alone does not say that it was deleted; the deletion
		// billing was told of does (as in CloseDeletedOrder).
		deleted, err := h.Store.OrganizationDeleted(ctx, tenantID)
		if err == nil && !deleted {
			err = fmt.Errorf("close Organization %s: there is no record of it, and none of its deletion", tenantID)
		}
		return err
	}
	return fmt.Errorf("close Organization %s: the organizations service answered %d", tenantID, code)
}

// lookAtOrganization reads the Organization as it is now. nil without an error:
// there is no record of it, and none of its deletion.
func (h *Handler) lookAtOrganization(ctx context.Context, tenantID, change string) (*organizationNow, error) {
	answer, code, err := h.askUnlaunched(ctx, http.MethodGet, tenantID, change)
	if err != nil {
		return nil, err
	}
	if change != "" {
		answer.Closes = answer.Withdraws
	}
	switch {
	case code == http.StatusOK && answer.Status != "" && answer.Name != "" && answer.Closes != nil:
		return &organizationNow{Name: answer.Name, Slug: answer.Slug, Status: answer.Status,
			Applications: append([]string{}, answer.Applications...), closes: *answer.Closes,
			refused: answer.Refused, failedFor: answer.Reason}, nil
	case code == http.StatusNotFound && answer.Error != "":
		deleted, err := h.Store.OrganizationDeleted(ctx, tenantID)
		if err != nil || !deleted {
			return nil, err
		}
		return &organizationNow{Status: organizationIsDeleted, Applications: []string{}, closes: true}, nil
	}
	return nil, fmt.Errorf("look at Organization %s: the organizations service answered %d", tenantID, code)
}

// unlaunchedAnswer is what the organizations service says about an Organization
// that may be closed, or about a change of it that may be withdrawn.
type unlaunchedAnswer struct {
	Name         string   `json:"name"`
	Slug         string   `json:"slug"`
	Status       string   `json:"status"`
	Applications []string `json:"applications"`
	Closes       *bool    `json:"closes"`
	Error        string   `json:"error"`
	Withdraws    *bool    `json:"withdraws"`
	Refused      string   `json:"refused"`
	Reason       string   `json:"reason"`
}

// askUnlaunched looks at the Organization (GET) or closes it (POST); with a
// change it looks at that or withdraws it.
func (h *Handler) askUnlaunched(ctx context.Context, method, tenantID, change string) (answer unlaunchedAnswer, code int, err error) {
	if h.TenantURL == "" {
		return answer, 0, errors.New("no address of the organizations service")
	}
	question := "/close-unlaunched"
	if change != "" {
		question = "/orders/" + url.PathEscape(change) + "/withdraw"
	}
	wait, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(wait, method,
		h.TenantURL+"/tenant/internal/tenants/"+url.PathEscape(tenantID)+question, nil)
	if err != nil {
		return answer, 0, fmt.Errorf("%s Organization %s: %w", method, tenantID, err)
	}
	resp, err := h.callTenant(req)
	if err != nil {
		return answer, 0, fmt.Errorf("%s Organization %s: %w", method, tenantID, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&answer); err != nil {
		return answer, 0, fmt.Errorf("%s Organization %s: the answer %d is not read: %w", method, tenantID, resp.StatusCode, err)
	}
	return answer, resp.StatusCode, nil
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
