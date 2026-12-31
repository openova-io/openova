package handlers

import (
	"testing"

	"github.com/openova-io/openova/core/services/tenant/store"
)

// TestPaymentRefusal_EveryState: only an order that waits for its payment may be
// paid. For every other state billing gets a sentence it can show, so its
// checkout never has to guess from a missing field
// (core/services/billing/handlers/checkout_states_test.go reads these answers).
func TestPaymentRefusal_EveryState(t *testing.T) {
	for _, order := range []string{"", "o"} {
		if got := paymentRefusal(&store.Tenant{Status: statusPendingPayment, OrderID: order}); got != "" {
			t.Errorf("an order that waits for its payment is refused: %q", got)
		}
		for _, status := range []string{statusProvisioning, statusActive, statusFailed, "suspended", statusDeleted, "", "a later state"} {
			if paymentRefusal(&store.Tenant{Status: status, OrderID: order}) == "" {
				t.Errorf("status %q, order %q: nothing refuses a payment", status, order)
			}
		}
	}
}
