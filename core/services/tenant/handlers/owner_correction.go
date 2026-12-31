package handlers

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"reflect"
	"strings"
	"time"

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

// ownerCorrector is the part of the store a correction needs.
type ownerCorrector interface {
	launchStore
	recordChanger
	CorrectOwner(ctx context.Context, id, from, refused, address, to, run string) (*store.Tenant, error)
}

// correctOwner replaces the address of a stored order that the identity server
// refuses, and sends a launched order again. The order stays the same one, so
// nothing is paid twice; one that still waits for its payment is launched by
// the payment. The new address becomes the owner of what may be paid already,
// and the change is final: it is stored only with a session of that address,
// which the auth service gives for the code it mailed there. Of two corrections
// at once exactly one wins, and so exactly one sends the order again: as a
// launch again with a mark of its own, so that what the launch with the refused
// address still reports does not end this one.
func (h *Handler) correctOwner(ctx context.Context, w http.ResponseWriter, orders ownerCorrector, role string, t *store.Tenant, body orgUpdate) {
	if role != roleOwner {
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

	run := ""
	if t.Status != statusPendingPayment {
		run = store.NewLaunchRun(time.Now())
	}
	wait, cancel := context.WithTimeout(ctx, userWait)
	defer cancel()
	corrected, err := orders.CorrectOwner(wait, t.ID, t.Status, t.OwnerEmail, address, statusProvisioning, run)
	switch {
	case err != nil && waitedInVain(wait, err):
		stillChanging(w, t.ID, err)
		return
	case err != nil:
		slog.Error("correct owner address: store write failed", "tenant_id", t.ID, "error", err)
		respond.Error(w, http.StatusInternalServerError, "failed to update organization")
		return
	case corrected == nil:
		respond.Error(w, http.StatusConflict, "This order has just changed. Please load the page again.")
		return
	}

	if run != "" {
		if err := h.announceLaunch(ctx, orders, corrected, statusFailed); err != nil {
			// Not sent: put the address back, so that the person can send the order again.
			slog.Error("correct owner address: the order was not sent again", "tenant_id", t.ID, "error", err)
			putAddressBack(ctx, orders, corrected, t.OwnerEmail)
			respond.Error(w, http.StatusServiceUnavailable, "Your order could not be sent again just now. Please try once more.")
			return
		}
	}
	slog.Info("correct owner address: order goes on", "tenant_id", t.ID, "status", corrected.Status)
	respond.OK(w, newOrgView(corrected))
}

// errOrderMovedOn: another change came first, and the record stays as it is.
var errOrderMovedOn = errors.New("the order has changed since the correction")

// putAddressBack undoes the address of a correction whose launch was not
// announced, also when the caller has hung up meanwhile. announceLaunch has
// taken the launch back, and the status says so: any other status means that
// another process has taken the announcement over, with the corrected address.
func putAddressBack(ctx context.Context, orders ownerCorrector, corrected *store.Tenant, refused string) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), userWait)
	defer cancel()
	_, err := orders.UpdateTenant(ctx, corrected.ID, func(cur *store.Tenant) error {
		if cur.LaunchRun != corrected.LaunchRun || cur.OwnerEmail != corrected.OwnerEmail || cur.Status != statusFailed {
			return errOrderMovedOn
		}
		cur.OwnerEmail = refused
		return nil
	})
	if err != nil {
		slog.Error("correct owner address: putting the address back failed", "tenant_id", corrected.ID, "error", err)
	}
}
