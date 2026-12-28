package handlers

import (
	"context"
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
	return status == statusPendingPayment || status == "provisioning" || status == "failed"
}

// ownerCorrector is the one store write of a correction: compare and set.
type ownerCorrector interface {
	CorrectOwnerEmail(ctx context.Context, id, fromEmail, toEmail, fromStatus, toStatus string) (bool, error)
}

// correctOwner replaces the address of a stored order that the identity server
// refuses, and sends a launched order again. The order stays the same one, so
// nothing is paid twice; one that still waits for its payment is launched by
// the payment. The new address becomes the owner of what may be paid already,
// and the change is final: it is stored only with a session of that address,
// which the auth service gives for the code it mailed there. Of two corrections
// at once exactly one wins, and so exactly one sends the order again.
func (h *Handler) correctOwner(ctx context.Context, w http.ResponseWriter, orders ownerCorrector, role string, t *store.Tenant, body orgUpdate) {
	if role != "owner" {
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

	refused, before, after := t.OwnerEmail, t.Status, "provisioning"
	if before == statusPendingPayment {
		after = before
	}
	won, err := orders.CorrectOwnerEmail(ctx, t.ID, refused, address, before, after)
	if err != nil {
		slog.Error("correct owner address: store write failed", "tenant_id", t.ID, "error", err)
		respond.Error(w, http.StatusInternalServerError, "failed to update organization")
		return
	}
	if !won {
		respond.Error(w, http.StatusConflict, "This order has just changed. Please load the page again.")
		return
	}
	t.OwnerEmail, t.Status = address, after

	if before != statusPendingPayment {
		if err := h.publishTenantCreated(t, true); err != nil {
			// Not sent: put the order back, so that the person can send it again.
			slog.Error("correct owner address: publishing tenant.created failed", "tenant_id", t.ID, "error", err)
			if _, err := orders.CorrectOwnerEmail(context.WithoutCancel(ctx), t.ID, address, refused, after, before); err != nil {
				slog.Error("correct owner address: putting the order back failed", "tenant_id", t.ID, "error", err)
			}
			respond.Error(w, http.StatusServiceUnavailable, "Your order could not be sent again just now. Please try once more.")
			return
		}
		h.dispatchCart(ctx, t, ":cart-corrected:")
	}
	slog.Info("correct owner address: order goes on", "tenant_id", t.ID, "status", after)
	respond.OK(w, newOrgView(t))
}
