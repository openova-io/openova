package store

// integration: real Postgres via BILLING_TEST_PG_URL
//
// An order priced from a published offer is read back with the version it
// was priced at, on every path that reads orders. The prepaid amount and the
// offer version are both int64 and sit side by side in each scan, so the
// values here differ: a read that swaps the two columns fails.

import (
	"context"
	"testing"
	"time"
)

func TestOrderOfferVersion_ReadBackOnEveryPath(t *testing.T) {
	s, _, cleanup := freshSchema(t)
	defer cleanup()
	ctx := context.Background()

	c := mkCustomer(t, s, "offer-v5")
	o := &Order{
		CustomerID:   c.ID,
		TenantID:     c.TenantID,
		PlanID:       "plan.m",
		Status:       "completed",
		AmountOMR:    7,
		AmountBaisa:  6490,
		PackageSKU:   "plan.m",
		PriceSource:  "offer:5",
		OfferVersion: 5,
		PrepaidBaisa: 6490,
	}
	if err := s.CreateOrder(ctx, o); err != nil {
		t.Fatalf("create order: %v", err)
	}

	check := func(path string, got *Order) {
		t.Helper()
		if got == nil {
			t.Fatalf("%s: the order is not read back", path)
		}
		if got.OfferVersion != 5 || got.PrepaidBaisa != 6490 || got.PriceSource != "offer:5" {
			t.Errorf("%s: offer_version=%d prepaid_baisa=%d price_source=%q, want 5, 6490, offer:5",
				path, got.OfferVersion, got.PrepaidBaisa, got.PriceSource)
		}
	}

	one, err := s.GetOrder(ctx, o.ID)
	if err != nil {
		t.Fatalf("get order: %v", err)
	}
	check("GetOrder", one)

	recent, err := s.ListRecentOrders(ctx)
	if err != nil {
		t.Fatalf("list recent orders: %v", err)
	}
	check("ListRecentOrders", orderWithID(recent, o.ID))

	launch, err := s.ListOrdersAwaitingLaunch(ctx, time.Hour, 10)
	if err != nil {
		t.Fatalf("list orders awaiting launch: %v", err)
	}
	check("ListOrdersAwaitingLaunch", orderWithID(launch, o.ID))
}

func orderWithID(orders []Order, id string) *Order {
	for i := range orders {
		if orders[i].ID == id {
			return &orders[i]
		}
	}
	return nil
}
