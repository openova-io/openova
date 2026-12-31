package handlers

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/openova-io/openova/core/services/shared/events"
	"github.com/openova-io/openova/core/services/tenant/store"
)

// The event of a new Organization names what was bought: its order and its
// plan. Without them the Organization is built and nobody can tell what for.
// Both ways to a new Organization are read here: the one that launches at once
// and the one that waits for its payment.
func TestTheEventOfANewOrganizationHasItsOrderAndItsPlan(t *testing.T) {
	bought := store.Tenant{ID: "t-1", Slug: "acme", Name: "Acme", OwnerID: "u-1", PlanID: "m", OrderID: "ord-1"}

	t.Run("launched at once", func(t *testing.T) {
		prod := &recordingProducer{}
		h := &Handler{Producer: prod}
		created := bought
		if err := h.launchTenant(context.Background(), &created); err != nil {
			t.Fatal(err)
		}
		orderAndPlan(t, prod)
	})

	t.Run("launched when it is paid", func(t *testing.T) {
		prod := &recordingProducer{}
		h := &Handler{Producer: prod}
		waits := bought
		waits.Status = statusPendingPayment
		s := &oneTenantStore{t: waits}
		if got, err := h.launchFrom(context.Background(), s, "t-1", statusPendingPayment, store.Commerce{}); err != nil || got == nil {
			t.Fatalf("launch = %v, %v", got, err)
		}
		orderAndPlan(t, prod)
	})
}

// orderAndPlan reads the bytes that go out, by the names the receivers use.
func orderAndPlan(t *testing.T, prod *recordingProducer) {
	t.Helper()
	var created []*events.Event
	for _, e := range prod.published {
		if e.Type == "tenant.created" {
			created = append(created, e)
		}
	}
	if len(created) != 1 {
		t.Fatalf("%d events tenant.created, want 1", len(created))
	}
	var wire struct {
		PlanID  string `json:"plan_id"`
		OrderID string `json:"order_id"`
	}
	if err := json.Unmarshal(created[0].Data, &wire); err != nil {
		t.Fatal(err)
	}
	if wire.OrderID != "ord-1" {
		t.Errorf("the event has the order %q, want ord-1", wire.OrderID)
	}
	if wire.PlanID != "m" {
		t.Errorf("the event has the plan %q, want m", wire.PlanID)
	}
}
