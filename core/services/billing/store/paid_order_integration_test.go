package store

import (
	"context"
	"database/sql"
	"fmt"
	"testing"
	"time"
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

// TestIntegrationHoldsPayment: billing holds the payment of an Organization from
// the debit until the money is back, also while the order is being paid back.
func TestIntegrationHoldsPayment(t *testing.T) {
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
	is := func(when string, want bool) {
		t.Helper()
		if got, err := s.HoldsPayment(ctx, "org-one"); err != nil || got != want {
			t.Errorf("%s: %v, %v; want %v", when, got, err, want)
		}
		if got, err := s.HoldsPayment(ctx, "org-two"); err != nil || got {
			t.Errorf("%s: another Organization holds the payment: %v, %v", when, got, err)
		}
	}
	pay := func() *Order {
		t.Helper()
		o := order("completed")
		if _, err := s.CreditOnlyCheckout(ctx, o, nil); err != nil {
			t.Fatal(err)
		}
		return o
	}
	begin := func(o *Order) *PayBack {
		t.Helper()
		p, err := s.BeginPayBack(ctx, o.ID, "admin-1", "the setup failed")
		if err != nil {
			t.Fatal(err)
		}
		return p
	}

	is("no order", false)
	if err := s.CreateOrder(ctx, order("pending")); err != nil {
		t.Fatal(err)
	}
	is("an order that waits for its payment", false)
	first := pay()
	is("paid", true)
	begin(first)
	is("the pay-back began", true)
	begin(first)
	is("asked for again", true)
	if err := s.WithdrawPayBack(ctx, first.ID, 0); err != nil {
		t.Fatal(err)
	}
	is("the pay-back was withdrawn", true)

	// PayOrderBack runs only after the organizations service closed the record
	// for good and announced its deletion. So with the money back nothing of the
	// order needs the name any more: "no" here cannot strand a payment, and
	// "yes" would hold the name for ever.
	if _, err := s.PayOrderBack(ctx, begin(first)); err != nil {
		t.Fatal(err)
	}
	is("the money is back", false)

	// The order that was paid back hides no paid one of the same Organization.
	second := pay()
	is("one paid back, one paid", true)
	begin(second)
	is("one paid back, one being paid back", true)
	if got, err := s.PaidOrderOfTenant(ctx, "org-one"); err != nil || got != nil {
		t.Errorf("an order that is being paid back is offered to a launch: %+v, %v", got, err)
	}

	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if got, err := s.HoldsPayment(ctx, "org-one"); err == nil || got {
		t.Errorf("unreadable orders: %v, %v; want an error", got, err)
	}
}

// TestIntegrationHoldsPayment_WhileThePayBackCommits: the money moves in one
// transaction. Until it is committed the payment is held, and the question does
// not wait for it.
func TestIntegrationHoldsPayment_WhileThePayBackCommits(t *testing.T) {
	// integration: real Postgres via BILLING_TEST_PG_URL
	s, db, cleanup := freshSchema(t)
	defer cleanup()
	ctx := context.Background()
	customer := mkCustomer(t, s, "buyer")
	grantCredit(t, db, customer.ID, 100)
	o := &Order{CustomerID: customer.ID, TenantID: "org-one", PlanID: "xl", AmountBaisa: 13990, Status: "completed", PriceSource: "offer:0"}
	if _, err := s.CreditOnlyCheckout(ctx, o, nil); err != nil {
		t.Fatal(err)
	}
	holds := func(when string, want bool) {
		t.Helper()
		if got, err := s.HoldsPayment(ctx, "org-one"); err != nil || got != want {
			t.Errorf("%s: %v, %v; want %v", when, got, err, want)
		}
	}
	payBack := func(end func(*sql.Tx) error) {
		t.Helper()
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback() }()
		if err := lockCustomerOfOrder(ctx, tx, o.ID); err != nil {
			t.Fatal(err)
		}
		if _, err := payBackTx(ctx, tx, o.ID, "admin-1", "the setup failed"); err != nil {
			t.Fatal(err)
		}
		holds("the money moved, not committed", true)
		if err := end(tx); err != nil {
			t.Fatal(err)
		}
	}
	payBack((*sql.Tx).Rollback)
	holds("rolled back", true)
	payBack((*sql.Tx).Commit)
	holds("committed", false)
}

// TestIntegrationHoldsPayment_BehindManyNewerOrders: the question is about one
// Organization, so neither the number of paid orders nor the age of this one
// changes the answer.
func TestIntegrationHoldsPayment_BehindManyNewerOrders(t *testing.T) {
	// integration: real Postgres via BILLING_TEST_PG_URL
	s, _, cleanup := freshSchema(t)
	defer cleanup()
	customer := mkCustomer(t, s, "buyer")
	holds := func(tenantID string, want bool) {
		t.Helper()
		if got, err := s.HoldsPayment(context.Background(), tenantID); err != nil || got != want {
			t.Errorf("%s: %v, %v; want %v", tenantID, got, err, want)
		}
	}
	holds("org-almost-a-day", false)
	mkOrderAt(t, s, customer.ID, "org-almost-a-day", "completed", 24*time.Hour-time.Minute)
	mkOrderAt(t, s, customer.ID, "org-a-day", "completed", 24*time.Hour+time.Minute)
	for i := range 101 {
		mkOrderAt(t, s, customer.ID, fmt.Sprint("org-", i), "completed", 0)
	}
	holds("org-almost-a-day", true)
	holds("org-a-day", true)
	holds("org-nobody", false)
}
