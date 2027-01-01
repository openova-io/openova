package handlers

import (
	"cmp"
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"time"

	"github.com/openova-io/openova/core/services/shared/respond"
	"github.com/openova-io/openova/core/services/tenant/store"
)

var (
	errChangeInForce  = errors.New("the Organization has the change of this order")
	errChangeNotTried = errors.New("the change was not tried yet; it is tried by itself, so look again later")
	errChangeTried    = errors.New("the change is being tried at this moment and may still succeed; look again later")
	// errOrderPaidBack: the customer has the money of this order.
	errOrderPaidBack = errors.New("the order was paid back and is not applied any more")
)

// changeWithdrawal answers whether a paid change may be taken back. Refused says
// why not, Reason why the last try failed.
type changeWithdrawal struct {
	Name      string `json:"name"`
	Slug      string `json:"slug"`
	Status    string `json:"status"`
	Withdraws bool   `json:"withdraws"`
	Refused   string `json:"refused,omitempty"`
	Reason    string `json:"reason,omitempty"`
}

// InternalChangeOutcome is what billing shows before it pays a change back:
// GET /tenant/internal/tenants/{id}/orders/{order}/withdraw. It changes nothing.
func (h *Handler) InternalChangeOutcome(w http.ResponseWriter, r *http.Request) {
	h.withdrawChange(w, r, errOnlyRead)
}

// InternalWithdrawChange is billing's question before it pays a change back:
// POST /tenant/internal/tenants/{id}/orders/{order}/withdraw. 200 = the
// Organization stays as it is and never gets this change, so the money may go
// back. 409 = it has the change or may still get it, and nothing was changed.
// Repeating it is safe.
func (h *Handler) InternalWithdrawChange(w http.ResponseWriter, r *http.Request) {
	h.withdrawChange(w, r, nil)
}

// withdrawChange decides on the record as it is at the moment of the write, as
// an offer of the order does (changeByOrder), so one of the two wins. end is
// what the edit ends with: an error leaves the record as it is.
func (h *Handler) withdrawChange(w http.ResponseWriter, r *http.Request, end error) {
	id, order := r.PathValue("id"), r.PathValue("order")
	var now changeWithdrawal
	written, refused := changeOrganization(w, r, h.changing(nil), id, "tenant not found", "failed to take the change back",
		func(t *store.Tenant) error {
			now = changeWithdrawal{Name: cmp.Or(t.Name, t.Slug), Slug: t.Slug, Status: t.Status}
			if t.OrderPending(order) {
				now.Reason = t.PendingOrder.Failure
			}
			if err := mayWithdraw(t, order, time.Now()); err != nil {
				now.Refused = err.Error()
				return err
			}
			now.Withdraws = true
			t.WithdrawOrder(order)
			return end
		})
	switch {
	case written == nil && refused == nil: // answered
	case end != nil:
		respond.OK(w, now)
	case refused != nil:
		respond.JSON(w, http.StatusConflict, now)
	default:
		slog.Info("a paid change was withdrawn because its order is paid back", "tenant_id", id, "order_id", order, "reason", now.Reason)
		respond.OK(w, now)
	}
}

// mayWithdraw: the change of the order is not in force and cannot come into
// force any more. Provisioning gave up on the newest try, and one that broke
// off on its way out is as old as a try without an outcome, after which
// provisioning writes it no more.
func mayWithdraw(t *store.Tenant, order string, now time.Time) error {
	switch p := t.PendingOrder; {
	case slices.Contains(t.WithdrawnOrders, order), t.Status == statusDeleted:
		return nil
	case t.OrderID == order:
		return errChangeInForce
	case !t.OrderPending(order):
		return errChangeNotTried
	case p.SentAt == nil, !p.Ended, p.Doubt != nil && now.Sub(*p.Doubt) < orderOutcomeWait:
		return errChangeTried
	}
	return nil
}
