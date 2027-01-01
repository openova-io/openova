package handlers

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"reflect"
	"strings"

	"github.com/openova-io/openova/core/services/shared/middleware"
	"github.com/openova-io/openova/core/services/shared/orgname"
	"github.com/openova-io/openova/core/services/shared/respond"
	"github.com/openova-io/openova/core/services/tenant/store"
)

// ownerEmailProblem is the plain sentence of an unfinished order whose owner's
// address the identity server does not take, or "". It is computed at every
// read from the one shared rule, so no reason is stored that could go stale.
func ownerEmailProblem(t *store.Tenant) string {
	if t == nil || t.OwnerEmail == "" || !unfinished(t.Status) || orgname.CheckAddress(t.OwnerEmail) == "" {
		return ""
	}
	return "Your order cannot be finished with the address " + t.OwnerEmail +
		", because the sign-in does not take it. Please enter another address of yours. Your order then goes on, and the change costs nothing."
}

// addressNotProven answers a correction whose new mailbox nobody has shown to
// be theirs.
const addressNotProven = "Please confirm the new address with the code we send to it."

// unfinished says that no Organization runs for the order yet. One with an
// address the identity server refuses never becomes "active".
func unfinished(status string) bool {
	return status == statusPendingPayment || status == statusProvisioning || status == statusFailed
}

// ownerCorrector is the part of store.Organizations a correction needs.
type ownerCorrector interface {
	CorrectOwner(ctx context.Context, t *store.Tenant, address string, c store.Commerce, is store.LaunchStatuses, send store.Announce) (*store.Tenant, error)
}

// correctOwner replaces the address of a stored order that the identity server
// refuses, and sends a launched order again. That is a start as any other, so
// billing is asked for the settled order first (settled_order.go). The order
// stays the same one, so nothing is paid twice; one that still waits for its
// settlement is launched by it. The new address becomes the owner of what may be paid already,
// and the change is final: it is stored only with a session of that address,
// which the auth service gives for the code it mailed there.
func (h *Handler) correctOwner(w http.ResponseWriter, r *http.Request, orders ownerCorrector, role string, t *store.Tenant, body orgUpdate) {
	if role != store.RoleOwner {
		respond.Error(w, http.StatusForbidden, "owner role required")
		return
	}
	if !reflect.DeepEqual(body, orgUpdate{OwnerEmail: body.OwnerEmail, OwnerEmailProof: body.OwnerEmailProof}) {
		respond.Error(w, http.StatusBadRequest, "owner_email is changed alone, without another field")
		return
	}
	// In lower case, as the auth service mails and proves it: what is stored is
	// exactly what was proven.
	address := strings.ToLower(strings.TrimSpace(*body.OwnerEmail))
	if msg := orgname.CheckAddress(address); msg != "" {
		respond.Error(w, http.StatusBadRequest, msg)
		return
	}
	if ownerEmailProblem(t) == "" {
		respond.Error(w, http.StatusConflict, "The address of this order needs no correction.")
		return
	}

	// 403 and not 401: the caller's own session is good.
	if body.OwnerEmailProof == nil || middleware.ProvenEmail(h.JWTSecret, *body.OwnerEmailProof) != address {
		respond.Error(w, http.StatusForbidden, addressNotProven)
		return
	}

	var order settledOrder
	if t.Status != statusPendingPayment {
		var settled bool
		if order, settled = h.askSettled(w, r, t.ID); !settled {
			return
		}
	}
	wait, cancel := personWait(r)
	defer cancel()
	corrected, err := h.launchCorrected(wait, orders, t, address, order)
	switch {
	case errors.Is(err, store.ErrNotAnnounced):
		slog.Error("correct owner address: the order was not sent again", "tenant_id", t.ID, "error", err)
		respond.Error(w, http.StatusServiceUnavailable, "Your order could not be sent again just now. Please try once more.")
		return
	case err != nil && waitedInVain(wait, err):
		stillChanging(w, t.ID, err)
		return
	case err != nil:
		slog.Error("correct owner address: store write failed", "tenant_id", t.ID, "error", err)
		storeFailed(w, err, "failed to update organization")
		return
	case corrected == nil:
		respond.Error(w, http.StatusConflict, "This order has just changed. Please load the page again.")
		return
	}
	slog.Info("correct owner address: order goes on", "tenant_id", t.ID, "status", corrected.Status)
	respond.OK(w, newOrgView(corrected))
}
