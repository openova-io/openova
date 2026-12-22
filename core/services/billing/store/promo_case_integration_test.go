package store

// integration: real Postgres via BILLING_TEST_PG_URL
//
// A voucher code is looked up in upper case. A database written by an older
// service can hold codes in lower case, and two rows that differ only in
// case: the start of the service brings each to its one upper-case row, with
// its redemptions and orders, and a second start changes nothing.

import (
	"context"
	"testing"
	"time"
)

func TestMigrate_BringsPromoCodesToUpperCase(t *testing.T) {
	s, db, cleanup := freshSchema(t)
	defer cleanup()
	ctx := context.Background()
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}

	both, one := mkCustomer(t, s, "both"), mkCustomer(t, s, "one")
	mkPromo(t, s, "UNTOUCHED", 5, 3)
	// Alone: only the spelling changes.
	mkPromo(t, s, "alone", 7, 2)
	// A clash with an upper-case row: that row's terms stand.
	mkPromo(t, s, "CLASH", 50, 4)
	mkPromo(t, s, "clash", 10, 9)
	// A retired upper-case row stays retired.
	mkPromo(t, s, "GONE", 20, 0)
	mkPromo(t, s, "gone", 20, 0)
	exec(`UPDATE promo_codes SET deleted_at = now(), active = false WHERE code = 'GONE'`)
	// A clash of two rows, neither in upper case: the live one's terms stand.
	mkPromo(t, s, "Mixed", 30, 0)
	mkPromo(t, s, "mixed", 40, 0)
	exec(`UPDATE promo_codes SET created_at = $1 WHERE code = 'mixed'`, time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	exec(`UPDATE promo_codes SET deleted_at = now(), active = false WHERE code = 'Mixed'`)

	for _, r := range []struct {
		customer *Customer
		code     string
	}{{one, "alone"}, {both, "CLASH"}, {both, "clash"}, {one, "clash"}, {both, "mixed"}} {
		if _, err := s.RedeemPromoCode(ctx, r.customer.ID, r.code); err != nil {
			t.Fatalf("redeem %s: %v", r.code, err)
		}
	}
	exec(`INSERT INTO orders (customer_id, tenant_id, plan_id, amount_omr, promo_code) VALUES ($1, 'org', 'm', 5, 'clash')`, one.ID)

	type row struct {
		credit, max, redeemed int
		live                  bool
	}
	want := map[string]row{
		"UNTOUCHED": {5, 3, 0, true},
		"ALONE":     {7, 2, 1, true},
		"CLASH":     {50, 4, 3, true},
		"GONE":      {20, 0, 0, false},
		"MIXED":     {40, 0, 1, true},
	}
	for start := 1; start <= 2; start++ {
		if err := s.Migrate(ctx); err != nil {
			t.Fatalf("start %d: migrate: %v", start, err)
		}
		if n := countRows(t, db, `SELECT COUNT(*) FROM promo_codes`); n != len(want) {
			t.Errorf("start %d: %d promo codes, want %d", start, n, len(want))
		}
		for code, w := range want {
			var g row
			if err := db.QueryRowContext(ctx,
				`SELECT credit_omr, max_redemptions, times_redeemed, deleted_at IS NULL FROM promo_codes WHERE code = $1`, code,
			).Scan(&g.credit, &g.max, &g.redeemed, &g.live); err != nil {
				t.Errorf("start %d: %s: %v", start, code, err)
			} else if g != w {
				t.Errorf("start %d: %s = %+v, want %+v", start, code, g, w)
			}
		}
		// The customer who redeemed both spellings keeps one redemption.
		for q, n := range map[string]int{
			`SELECT COUNT(*) FROM promo_redemptions`:                      4,
			`SELECT COUNT(*) FROM promo_redemptions WHERE code = 'CLASH'`: 2,
			`SELECT COUNT(*) FROM promo_redemptions WHERE code = 'ALONE'`: 1,
			`SELECT COUNT(*) FROM promo_redemptions WHERE code = 'MIXED'`: 1,
			`SELECT COUNT(*) FROM orders WHERE promo_code = 'CLASH'`:      1,
		} {
			if got := countRows(t, db, q); got != n {
				t.Errorf("start %d: %s = %d, want %d", start, q, got, n)
			}
		}
	}
}
