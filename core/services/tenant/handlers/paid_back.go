package handlers

import (
	"errors"
	"log/slog"
	"net/http"

	"github.com/openova-io/openova/core/services/shared/respond"
	"github.com/openova-io/openova/core/services/tenant/store"
)

// paidBackSentence answers whoever asks for an Organization back whose order
// the customer has the money of.
const paidBackSentence = "the order of this Organization was paid back; it stays deleted"

// errRuns refuses to close an Organization that runs or is being set up.
var errRuns = errors.New("the Organization runs or is being set up")

// InternalCloseUnlaunched is billing's question before it pays an order back:
// POST /tenant/internal/tenants/{id}/close-unlaunched. 200 = the Organization is
// deleted and stays deleted, so the money may go back. 409 with its status = it
// runs or is being set up, and nothing was changed. Repeating it is safe.
func (h *Handler) InternalCloseUnlaunched(w http.ResponseWriter, r *http.Request) {
	h.closeUnlaunched(w, r, h.Store, r.PathValue("id"))
}

// closeUnlaunched decides on the record as it is at the moment of the write, as
// a launch does, so one of the two wins: a launch that was written first keeps
// the Organization, and after the closure none is written any more.
func (h *Handler) closeUnlaunched(w http.ResponseWriter, r *http.Request, s recordChanger, id string) {
	var status string
	t, refused := changeOrganization(w, r, s, id, "tenant not found", "failed to close the Organization",
		func(t *store.Tenant) error {
			switch status = t.Status; status {
			case statusPendingPayment, statusFailed, statusDeleted:
				t.Status, t.PaidBack = statusDeleted, true
				return nil
			}
			return errRuns
		})
	switch {
	case refused != nil:
		respond.JSON(w, http.StatusConflict, map[string]string{"error": refused.Error(), "status": status})
	case t == nil: // answered
	default:
		// Whatever a launch left behind goes with this event. Billing asks again
		// until it is out.
		if err := h.publishDeleted(t); err != nil {
			slog.Error("the removal of an Organization that is paid back is not announced; billing asks again", "tenant_id", id, "error", err)
			respond.Error(w, http.StatusServiceUnavailable, "the removal could not be announced, try again")
			return
		}
		slog.Info("an Organization was closed because its order is paid back", "tenant_id", id, "from", status)
		respond.JSON(w, http.StatusOK, map[string]string{"status": t.Status})
	}
}
