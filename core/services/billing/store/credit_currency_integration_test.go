package store

import (
	"context"
	"errors"
	"sync"
	"testing"
)

// The start of the release on a database that holds rows, by two copies at the
// same moment and once more: every row there is was counted in CreditCurrency,
// and a later start leaves another currency alone.
func TestIntegrationCreditCurrency_RowsThatExist(t *testing.T) {
	s, db, cleanup := freshSchema(t)
	defer cleanup()
	ctx := context.Background()
	customer := mkCustomer(t, s, "before")
	mustExec(t, db, `DROP TRIGGER credit_ledger_currency ON credit_ledger`)
	for _, table := range []string{"promo_codes", "credit_ledger", "orders"} {
		mustExec(t, db, `ALTER TABLE `+table+` DROP COLUMN currency`)
	}
	mustExec(t, db, `INSERT INTO promo_codes (code, credit_omr) VALUES ('OLD', 5)`)
	mustExec(t, db, `INSERT INTO orders (customer_id, tenant_id, plan_id, amount_omr) VALUES ($1, 'org-1', 'm', 7)`, customer.ID)
	mustExec(t, db, `INSERT INTO credit_ledger (customer_id, amount_omr, reason) VALUES ($1, 5, 'promo:OLD'), ($1, -3, 'usage')`, customer.ID)

	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i := range errs {
		other := New(anotherCopy(t, db))
		wg.Add(1)
		go func() { defer wg.Done(); errs[i] = other.Migrate(ctx) }()
	}
	wg.Wait()
	if err := errors.Join(errs...); err != nil {
		t.Fatal(err)
	}
	var rows int
	if err := db.QueryRow(`SELECT (SELECT count(*) FROM promo_codes WHERE currency = 'OMR') + (SELECT count(*) FROM orders WHERE currency = 'OMR')
		+ (SELECT count(*) FROM credit_ledger WHERE currency = 'OMR')`).Scan(&rows); err != nil || rows != 4 {
		t.Fatalf("%d of 4 rows in OMR, %v", rows, err)
	}

	mustExec(t, db, `INSERT INTO promo_codes (code, credit_omr, currency) VALUES ('NEW', 8, 'USD')`)
	// A copy of the release before redeems it and names no currency.
	mustExec(t, db, `INSERT INTO credit_ledger (customer_id, amount_omr, reason) VALUES ($1, 8, 'promo:NEW')`, customer.ID)
	if err := s.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	got, err := s.CreditBalances(ctx, customer.ID)
	if err != nil || len(got) != 2 || got[0] != (CreditBalance{"OMR", 2_000_000}) || got[1] != (CreditBalance{"USD", 8_000_000}) {
		t.Fatalf("balances %v, %v", got, err)
	}
	if micro, err := s.GetCreditBalanceMicroOMR(ctx, customer.ID); err != nil || micro != 2_000_000 {
		t.Errorf("the balance in OMR is %d, %v", micro, err)
	}
	if none, err := s.CreditBalances(ctx, mkCustomer(t, s, "new").ID); err != nil || len(none) != 0 {
		t.Errorf("a customer without an entry holds %v, %v", none, err)
	}
}
