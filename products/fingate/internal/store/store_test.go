package store_test

import (
	"testing"
	"time"

	"github.com/openova-io/openova/products/fingate/internal/consent"
	"github.com/openova-io/openova/products/fingate/internal/store"
	"github.com/openova-io/openova/products/fingate/internal/store/storetest"
)

func TestMemoryPassesThePortTests(t *testing.T) {
	storetest.Run(t, func(_ *testing.T, now func() time.Time) store.Store { return store.NewMemory(now) })
}

func TestMemoryPassesThePaymentsPortTests(t *testing.T) {
	storetest.RunPayments(t, func(_ *testing.T, now func() time.Time) storetest.PaymentStore { return store.NewMemory(now) })
}

func TestMemoryPassesTheOutboxPortTests(t *testing.T) {
	storetest.RunOutbox(t, func(_ *testing.T, now func() time.Time) storetest.OutboxStore { return store.NewMemory(now) })
}

// Every consent family has a resource type of its own in the events, and a family the outbox does
// not know is refused rather than published under a guessed type.
func TestConsentRTY(t *testing.T) {
	seen := map[string]consent.Family{}
	for _, f := range consent.Families() {
		rty, err := store.ConsentRTY(f)
		if err != nil || rty == "" {
			t.Fatalf("family %s: %q, %v", f, rty, err)
		}
		if other, ok := seen[rty]; ok {
			t.Fatalf("families %s and %s share the resource type %s", f, other, rty)
		}
		seen[rty] = f
	}
	if rty, err := store.ConsentRTY(consent.Family("bulk-payment")); err == nil {
		t.Fatalf("an unknown family has the resource type %q", rty)
	}
}
