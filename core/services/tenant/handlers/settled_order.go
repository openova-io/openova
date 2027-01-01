package handlers

import (
	"errors"
	"log/slog"
	"net/http"

	"github.com/openova-io/openova/core/services/shared/respond"
	"github.com/openova-io/openova/core/services/tenant/store"
)

// The one rule for the start of an Organization: its order is settled, by a
// payment, a voucher or a plan that costs nothing. Billing alone knows that,
// and says it in two ways: it calls the internal launch route once a checkout
// is settled (InternalLaunchTenant, which admits only billing), or it answers
// the question for the paid order (askSettled). A checkout with nothing left to
// pay settles its order as a payment does, so the three are one here.
//
// The rule is a value: launchFrom, finishLaunch and launchCorrected, the only
// ways to a start, take a settledOrder, and only settledBy makes one. A route that has
// not heard billing's word has nothing to pass them. Neither a field of the
// request nor of the record stands in for that word.
// TestOnlyASettledOrderStartsAnOrganization holds this.

// The sentences a person reads where the rule says no.
const (
	startsWhenSettled = "This Organization starts when its order is settled: by a payment, a voucher or a plan that costs nothing."
	orderNotSettled   = "this Organization has no order that is settled by a payment, a voucher or a plan that costs nothing; nothing was changed"
)

var errNotSettled = errors.New(orderNotSettled)

// settledOrder is what billing says was settled: the purchase to start with.
type settledOrder struct{ purchase store.Commerce }

// settledBy turns billing's word into a settledOrder. A word that names no
// order settles none: starting the Organization with what its record holds
// would start what its owner wrote there, not what was settled.
func settledBy(word launchRequest) (settledOrder, error) {
	o := settledOrder{purchase: launchCommerce(word)}
	return o, o.check()
}

// check refuses the zero value.
func (o settledOrder) check() error {
	if o.purchase.OrderID == "" {
		return errNotSettled
	}
	return nil
}

// again is the order for an Organization whose first launch wrote it onto the
// record already (launchedAlready).
func (o settledOrder) again() settledOrder {
	return settledOrder{purchase: launchedAlready(o.purchase)}
}

// askSettled asks billing for the settled order of an Organization on behalf of
// the administrator who wants it started, or of its owner, who paid it. false: there is none or billing did
// not say, and he is told so.
func (h *Handler) askSettled(w http.ResponseWriter, r *http.Request, id string) (settledOrder, bool) {
	word, err := h.paidOrder(r.Context(), r.Header.Get("Authorization"), id)
	if err != nil {
		slog.Error("launch: billing did not say whether the order is settled", "tenant_id", id, "error", err)
		respond.Error(w, http.StatusServiceUnavailable, "billing did not say whether this order is settled; nothing was changed, try again")
		return settledOrder{}, false
	}
	if word == nil {
		respond.Error(w, http.StatusConflict, orderNotSettled)
		return settledOrder{}, false
	}
	order, err := settledBy(*word)
	if err != nil {
		respond.Error(w, http.StatusConflict, orderNotSettled)
		return settledOrder{}, false
	}
	if word.Change != nil {
		// The newest order changed the Organization while it ran. Its start alone
		// would put the purchase on the record and not into force: the
		// Organization resource is made once. So the change is applied first.
		if _, err := h.applyChangeOrder(r.Context(), id, *word); err != nil {
			slog.Error("launch: the newest order is not applied", "tenant_id", id, "order_id", word.OrderID, "error", err)
			respond.Error(w, http.StatusServiceUnavailable, "the last change of this Organization is paid and not applied yet; nothing was started, try again")
			return settledOrder{}, false
		}
		order = order.again()
	}
	return order, true
}
