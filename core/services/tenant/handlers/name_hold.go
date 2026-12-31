package handlers

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"github.com/openova-io/openova/core/services/shared/orgslug"
	"github.com/openova-io/openova/core/services/shared/respond"
	"github.com/openova-io/openova/core/services/tenant/store"
)

// An order holds its name from its placing to its payment: a lease on the
// record itself, renewed each time its owner places the order again. An order
// that is never paid gives the name back when the lease ends.
const (
	// payableFor is how long after its placing an order may be paid.
	payableFor = 24 * time.Hour
	// nameHeldFor is how long the name of an unpaid order is held. It is longer
	// than payableFor by more than the 24 hours in which billing goes on
	// offering a paid order for its launch (SETTLEMENT_LAUNCH_LOOKBACK), so a
	// name is not given away while a paid launch can still arrive.
	nameHeldFor = 72 * time.Hour
)

// Why a name is not available (CheckSlug).
const (
	nameReserved = "reserved" // the platform keeps it
	nameInvalid  = "invalid"  // no Organization can be named so
	nameHeld     = "held"     // an order of the storefront waits for its payment or its launch
	nameTaken    = "taken"    // an Organization has it
)

const (
	paymentRefusedTooLate = "This order waited too long for its payment. Please place it again."
	nameNotChecked        = "the name cannot be checked right now, please try again"
)

// orderPaymentRefusal is paymentRefusal with the time in which an unpaid order
// may be paid.
func orderPaymentRefusal(t *store.Tenant, now time.Time) string {
	if t.Status == statusPendingPayment && !t.LaunchedOnce() && now.Sub(t.UpdatedAt) > payableFor {
		return paymentRefusedTooLate
	}
	return paymentRefusal(t)
}

// holdsName says that the record t still holds its name. Only the hold of an
// unpaid order ends.
func holdsName(t *store.Tenant, now time.Time) bool {
	return t.Status != statusPendingPayment || t.LaunchedOnce() || now.Sub(t.UpdatedAt) <= nameHeldFor
}

// unavailable is why the name slug cannot be ordered, "" when it can. An error
// means that nobody can tell, which is never "available". It judges by the same
// records as CreateOrg: this service's own, then the platform's.
func (h *Handler) unavailable(ctx context.Context, slug, authorization string) (string, error) {
	if h.reservedSlug(slug) || orgslug.Refusal(slug, h.Pool.Default(), h.SovereignFQDN, h.Pool...) != "" {
		return nameReserved, nil
	}
	if !validTenantSlug(slug) {
		return nameInvalid, nil
	}
	named, err := h.Store.TenantsBySlug(ctx, slug)
	if err != nil {
		return "", err
	}
	now := time.Now()
	for i := range named {
		if !holdsName(&named[i], now) {
			continue
		}
		switch named[i].Status {
		case statusPendingPayment, statusProvisioning, statusFailed:
			return nameHeld, nil
		}
		return nameTaken, nil
	}
	taken, err := h.organizationNameTaken(ctx, slug, authorization)
	if err != nil || !taken {
		return "", err
	}
	return nameTaken, nil
}

// nameOrder is an order as far as its name goes.
type nameOrder struct {
	userID, parentDomain string
	deferred             bool
	offered              func(domain string) bool
}

// judge decides the order o by the records that have its name already. parked is
// the caller's own unpaid order, which he takes up again; ended are the orders
// whose hold is over, to be removed before the name is given. A refusal is the
// reason to refuse the order.
func (o nameOrder) judge(named []store.Tenant, now time.Time) (parked *store.Tenant, ended []store.Tenant, refusal string) {
	for i := range named {
		t := &named[i]
		reason := takenSlugRefusal(t, o.userID, o.parentDomain, o.deferred, o.offered)
		switch {
		case reason == "" && parked == nil:
			parked = t
		case !holdsName(t, now):
			ended = append(ended, *t)
		case reason == "":
			return nil, nil, slugTaken
		default:
			return nil, nil, reason
		}
	}
	return parked, ended, ""
}

// endOrders removes the unpaid orders whose hold is over, and answers the
// request when one of them cannot be removed: it was placed again or paid in
// this moment, and then it holds the name.
func (h *Handler) endOrders(w http.ResponseWriter, r *http.Request, ended []store.Tenant) bool {
	ctx, cancel := context.WithTimeout(r.Context(), userWait)
	defer cancel()
	for _, t := range ended {
		gone, err := h.Store.EndOrder(ctx, t.ID, statusPendingPayment, time.Now().Add(-nameHeldFor))
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, store.ErrAnotherChange) {
			stillChanging(w, t.ID, err)
			return false
		}
		if err != nil {
			slog.Error("CreateOrg: an unpaid order whose hold is over was not removed", "tenant_id", t.ID, "error", err)
			respond.Error(w, http.StatusServiceUnavailable, orderNotSaved)
			return false
		}
		if !gone {
			respond.Error(w, http.StatusConflict, slugTaken)
			return false
		}
		slog.Info("CreateOrg: an order that was never paid gave its name back",
			"tenant_id", t.ID, "slug", t.Slug, "placed", t.UpdatedAt)
	}
	return true
}

// errNameShared: another order of the same moment has the name too.
var errNameShared = errors.New("another order has the name")

// keepsName looks, after the new record t is stored, whether it is alone with
// its name, and takes it back when it is not. The database cannot refuse the
// second record of a name, so each order writes first and looks then: of two
// orders in the same moment at least one sees the other. When both do, both are
// refused and nothing is held; never do two keep one name.
func (h *Handler) keepsName(ctx context.Context, t *store.Tenant) error {
	named, err := h.Store.TenantsBySlug(ctx, t.Slug)
	if err == nil {
		now := time.Now()
		for i := range named {
			if named[i].ID != t.ID && holdsName(&named[i], now) {
				err = errNameShared
			}
		}
	}
	if err == nil {
		return nil
	}
	// The caller may have hung up; his record must not stay.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), userWait)
	defer cancel()
	if _, endErr := h.Store.EndOrder(ctx, t.ID, t.Status, t.UpdatedAt); endErr != nil {
		slog.Error("CreateOrg: the refused order was not removed", "tenant_id", t.ID, "slug", t.Slug, "error", endErr)
	}
	return fmt.Errorf("the name %s of order %s: %w", t.Slug, t.ID, err)
}
