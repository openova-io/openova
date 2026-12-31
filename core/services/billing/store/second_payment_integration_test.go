package store

import (
	"context"
	"errors"
	"sync"
	"testing"
)

// TestIntegrationSecondPayment_OneOrderOneDebit: a tenant is paid once, when
// the same customer pays again, when another customer pays for it, and when
// both pay at the same moment. A refused payment redeems no voucher.
func TestIntegrationSecondPayment_OneOrderOneDebit(t *testing.T) {
	// integration: real Postgres via BILLING_TEST_PG_URL
	s, db, cleanup := freshSchema(t)
	defer cleanup()
	ctx := context.Background()
	first, second := mkCustomer(t, s, "tab-a"), mkCustomer(t, s, "tab-b")
	grantCredit(t, db, first.ID, 100)
	grantCredit(t, db, second.ID, 100)
	mkPromo(t, s, "TENOFF", 10, 5)
	order := func(c *Customer, tenant, promo string) *Order {
		return &Order{CustomerID: c.ID, TenantID: tenant, PlanID: "xl", AmountBaisa: 13990,
			Status: "completed", PriceSource: "offer:0", PromoCode: promo}
	}
	paidFor := func(tenant string) int {
		return countRows(t, db, `SELECT COUNT(*) FROM orders WHERE tenant_id = $1`, tenant)
	}

	if _, err := s.CreditOnlyCheckout(ctx, order(first, "org-one", ""), nil); err != nil {
		t.Fatalf("first payment: %v", err)
	}
	for who, c := range map[string]*Customer{"the same customer": first, "another customer": second} {
		if _, err := s.CreditOnlyCheckout(ctx, order(c, "org-one", "TENOFF"), nil); !errors.Is(err, ErrOrderAlreadyPaid) {
			t.Errorf("%s pays again: want ErrOrderAlreadyPaid, got %v", who, err)
		}
	}
	if n := paidFor("org-one"); n != 1 {
		t.Errorf("orders of org-one: %d, want 1", n)
	}
	if n := countRows(t, db, `SELECT COUNT(*) FROM promo_redemptions`); n != 0 {
		t.Errorf("redemptions of refused payments: %d, want 0", n)
	}

	const calls = 12
	errs := make([]error, calls)
	var wg sync.WaitGroup
	for i := range errs {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			c := first
			if i%2 == 1 {
				c = second
			}
			_, errs[i] = s.CreditOnlyCheckout(ctx, order(c, "org-two", ""), nil)
		}(i)
	}
	wg.Wait()
	paid := 0
	for _, err := range errs {
		switch {
		case err == nil:
			paid++
		case !errors.Is(err, ErrOrderAlreadyPaid):
			t.Errorf("payment at the same moment: %v", err)
		}
	}
	if n := paidFor("org-two"); paid != 1 || n != 1 {
		t.Errorf("payments at the same moment: %d accepted, %d orders; want 1 and 1", paid, n)
	}
	a, _ := s.GetCreditBalanceMicroOMR(ctx, first.ID)
	b, _ := s.GetCreditBalanceMicroOMR(ctx, second.ID)
	if a+b != 200000000-2*13990000 {
		t.Errorf("both wallets hold %d micro-OMR, want 200 OMR less two payments", a+b)
	}

	// Another order of the same customer is another tenant: it is paid.
	if _, err := s.CreditOnlyCheckout(ctx, order(first, "org-three", ""), nil); err != nil {
		t.Errorf("a new Organization of a customer who paid before: %v", err)
	}
}
