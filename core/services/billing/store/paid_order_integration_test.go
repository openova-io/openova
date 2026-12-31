package store

import (
	"context"
	"testing"
)

// TestIntegrationPaidOrder_OnlyADebitedOrderIsPaid: an order that was opened
// and not paid is not the Organization's paid order; the one billing debited
// is, and only for its own Organization.
func TestIntegrationPaidOrder_OnlyADebitedOrderIsPaid(t *testing.T) {
	// integration: real Postgres via BILLING_TEST_PG_URL
	s, db, cleanup := freshSchema(t)
	defer cleanup()
	ctx := context.Background()
	customer := mkCustomer(t, s, "buyer")
	grantCredit(t, db, customer.ID, 100)
	order := func(status string) *Order {
		return &Order{CustomerID: customer.ID, TenantID: "org-one", PlanID: "xl", AmountBaisa: 13990,
			Status: status, PriceSource: "offer:0"}
	}
	if err := s.CreateOrder(ctx, order("pending")); err != nil {
		t.Fatal(err)
	}
	if got, err := s.PaidOrderOfTenant(ctx, "org-one"); err != nil || got != nil {
		t.Fatalf("an order that waits for its payment reads as paid: %+v, %v", got, err)
	}
	paid := order("completed")
	if _, err := s.CreditOnlyCheckout(ctx, paid, nil); err != nil {
		t.Fatal(err)
	}
	got, err := s.PaidOrderOfTenant(ctx, "org-one")
	if err != nil || got == nil || got.ID != paid.ID || got.PlanID != "xl" {
		t.Errorf("paid order: %+v, %v, want %s", got, err, paid.ID)
	}
	if got, err := s.PaidOrderOfTenant(ctx, "org-two"); err != nil || got != nil {
		t.Errorf("another Organization has the paid order: %+v, %v", got, err)
	}
}
