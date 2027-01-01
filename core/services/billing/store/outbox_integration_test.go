package store

// Integration tests of the wallet-credited outbox row against a real
// PostgreSQL. They are gated on BILLING_TEST_PG_URL like
// voucher_integration_test.go and run in the job `integration` of
// .github/workflows/test-billing-integration.yaml.

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"reflect"
	"testing"
	"time"
)

// seedCompletedOrders writes n completed orders of the customer one minute
// apart from base and returns their ids oldest first.
func seedCompletedOrders(t *testing.T, db *sql.DB, c *Customer, base time.Time, n int) []string {
	t.Helper()
	ids := make([]string, 0, n)
	for i := 0; i < n; i++ {
		var id string
		if err := db.QueryRowContext(context.Background(),
			`INSERT INTO orders (customer_id, tenant_id, plan_id, amount_omr, status, created_at, same_purchase_judged)
			 VALUES ($1, $2, 's', 0, 'completed', $3, true) RETURNING id`,
			c.ID, c.TenantID, base.Add(time.Duration(i)*time.Minute),
		).Scan(&id); err != nil {
			t.Fatalf("seed order %d: %v", i, err)
		}
		ids = append(ids, id)
	}
	return ids
}

// walletCreditedRows returns the data of every wallet-credited outbox row.
func walletCreditedRows(t *testing.T, db *sql.DB) []WalletCredited {
	t.Helper()
	rows, err := db.QueryContext(context.Background(),
		`SELECT payload FROM event_outbox WHERE subject = $1 ORDER BY id`, WalletCreditedSubject)
	if err != nil {
		t.Fatalf("read outbox: %v", err)
	}
	defer func() { _ = rows.Close() }()
	var out []WalletCredited
	for rows.Next() {
		var b []byte
		if err := rows.Scan(&b); err != nil {
			t.Fatalf("scan outbox: %v", err)
		}
		var w WalletCredited
		if err := json.Unmarshal(b, &w); err != nil {
			t.Fatalf("decode outbox payload %s: %v", b, err)
		}
		out = append(out, w)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("read outbox: %v", err)
	}
	return out
}

// A customer with 55 completed orders and one pending one redeems a voucher
// in a checkout: the event lists the newest 50 completed orders, newest
// first, starting with the checkout's own order. The six oldest are left
// out, the newest is never lost, and the pending order is not listed.
func TestIntegrationWalletCredited_TheNewestFiftyOrdersNewestFirst(t *testing.T) {
	// integration: real Postgres via BILLING_TEST_PG_URL
	s, db, cleanup := freshSchema(t)
	defer cleanup()

	ctx := context.Background()
	cust := mkCustomer(t, s, "lambda")
	mkPromo(t, s, "TENOFF", 10, 1)
	seeded := seedCompletedOrders(t, db, cust, time.Now().Add(-48*time.Hour), 55)
	if _, err := db.ExecContext(ctx,
		`INSERT INTO orders (customer_id, tenant_id, plan_id, amount_omr, status, created_at)
		 VALUES ($1, $2, 's', 0, 'pending', $3)`,
		cust.ID, cust.TenantID, time.Now().Add(-time.Hour)); err != nil {
		t.Fatalf("seed pending order: %v", err)
	}

	order := &Order{CustomerID: cust.ID, TenantID: "tenant-lambda-new", PlanID: "m",
		AmountBaisa: 5000, Status: "completed", PriceSource: "offer:0", PromoCode: "TENOFF"}
	after, err := s.CreditOnlyCheckout(ctx, order, nil)
	if err != nil || after != 5000000 {
		t.Fatalf("checkout: balance-after %d, %v; want 5000000", after, err)
	}

	want := []string{order.ID}
	for i := len(seeded) - 1; len(want) < 50; i-- {
		want = append(want, seeded[i])
	}
	got := walletCreditedRows(t, db)
	if len(got) != 1 {
		t.Fatalf("outbox rows: got %d, want 1", len(got))
	}
	if !reflect.DeepEqual(got[0].OrderIDs, want) {
		t.Errorf("orderIds: got %d ids starting %v, want the checkout's order then seeded orders 55 down to 7", len(got[0].OrderIDs), got[0].OrderIDs[:min(3, len(got[0].OrderIDs))])
	}
	if got[0].AmountMicro != 10000000 || got[0].BalanceAfterMicro != 5000000 || got[0].Cause != WalletCreditedCauseVoucher {
		t.Errorf("event data: %+v", got[0])
	}
}

// The voucher's credit and its event commit together or not at all. A
// checkout the balance does not cover writes neither; a checkout whose event
// the database refuses keeps neither the credit, the order nor the debit; the
// same checkout once the event is accepted writes one of each.
func TestIntegrationCreditOnlyCheckout_CreditAndEventCommitTogether(t *testing.T) {
	// integration: real Postgres via BILLING_TEST_PG_URL
	s, db, cleanup := freshSchema(t)
	defer cleanup()

	ctx := context.Background()
	cust := mkCustomer(t, s, "mu")
	mkPromo(t, s, "TENOFF", 10, 1)
	grantCredit(t, db, cust.ID, 1)
	xl := func() *Order {
		return &Order{CustomerID: cust.ID, TenantID: cust.TenantID, PlanID: "xl",
			AmountBaisa: 13990, Status: "completed", PriceSource: "offer:0", PromoCode: "TENOFF"}
	}
	nothingWritten := func(when string, balance int64) {
		t.Helper()
		if n := len(walletCreditedRows(t, db)); n != 0 {
			t.Errorf("%s: %d wallet-credited rows, want 0", when, n)
		}
		if n := countRows(t, db, `SELECT COUNT(*) FROM promo_redemptions WHERE code = 'TENOFF'`); n != 0 {
			t.Errorf("%s: %d redemptions, want 0", when, n)
		}
		if n := countRows(t, db, `SELECT COUNT(*) FROM orders WHERE customer_id = $1`, cust.ID); n != 0 {
			t.Errorf("%s: %d orders, want 0", when, n)
		}
		if bal, _ := s.GetCreditBalanceMicroOMR(ctx, cust.ID); bal != balance {
			t.Errorf("%s: balance %d, want %d", when, bal, balance)
		}
	}

	// No event without its credit: the refused checkout rolls the voucher back.
	var short *InsufficientCreditError
	if _, err := s.CreditOnlyCheckout(ctx, xl(), nil); !errors.As(err, &short) {
		t.Fatalf("want *InsufficientCreditError, got %v", err)
	}
	nothingWritten("short", 1000000)

	// No credit without its event: the database refuses the event row.
	grantCredit(t, db, cust.ID, 4)
	if _, err := db.ExecContext(ctx,
		`ALTER TABLE event_outbox ADD CONSTRAINT refuse_wallet_credited CHECK (subject <> 'catalyst.wallet.credited.v1')`); err != nil {
		t.Fatalf("add constraint: %v", err)
	}
	if _, err := s.CreditOnlyCheckout(ctx, xl(), nil); err == nil {
		t.Fatal("want an error when the event row is refused")
	}
	nothingWritten("event refused", 5000000)

	if _, err := db.ExecContext(ctx, `ALTER TABLE event_outbox DROP CONSTRAINT refuse_wallet_credited`); err != nil {
		t.Fatalf("drop constraint: %v", err)
	}
	after, err := s.CreditOnlyCheckout(ctx, xl(), nil)
	if err != nil || after != 1010000 {
		t.Fatalf("checkout with the event accepted: balance-after %d, %v; want 1010000", after, err)
	}
	if n := len(walletCreditedRows(t, db)); n != 1 {
		t.Errorf("wallet-credited rows: got %d, want 1", n)
	}
	if n := countRows(t, db, `SELECT COUNT(*) FROM promo_redemptions WHERE code = 'TENOFF'`); n != 1 {
		t.Errorf("redemptions: got %d, want 1", n)
	}
	assertWalletInvariant(t, s, db, cust.ID, "TENOFF")
}

// The paid order and its event commit together or not at all: a checkout whose
// event the database refuses keeps neither the order nor the debit, and the
// same checkout once the event is accepted writes one of each.
func TestIntegrationCreditOnlyCheckout_OrderAndEventCommitTogether(t *testing.T) {
	// integration: real Postgres via BILLING_TEST_PG_URL
	s, db, cleanup := freshSchema(t)
	defer cleanup()

	ctx := context.Background()
	cust := mkCustomer(t, s, "nu")
	grantCredit(t, db, cust.ID, 14)
	checkout := func() (*Order, error) {
		order := &Order{CustomerID: cust.ID, TenantID: cust.TenantID, PlanID: "xl",
			AmountBaisa: 13990, Status: "completed", PriceSource: "offer:0", Setup: OrderSetup{Subdomain: "nu"}}
		_, err := s.CreditOnlyCheckout(ctx, order, nil)
		return order, err
	}
	written := func(when string, want int, balance int64) {
		t.Helper()
		if n := countRows(t, db, `SELECT COUNT(*) FROM event_outbox WHERE subject = $1`, OrderPlacedSubject); n != want {
			t.Errorf("%s: %d order.placed rows, want %d", when, n, want)
		}
		if n := countRows(t, db, `SELECT COUNT(*) FROM orders WHERE customer_id = $1`, cust.ID); n != want {
			t.Errorf("%s: %d orders, want %d", when, n, want)
		}
		if bal, err := s.GetCreditBalanceMicroOMR(ctx, cust.ID); err != nil || bal != balance {
			t.Errorf("%s: balance %d, %v; want %d", when, bal, err, balance)
		}
	}

	if _, err := db.ExecContext(ctx,
		`ALTER TABLE event_outbox ADD CONSTRAINT refuse_order_placed CHECK (subject <> 'catalyst.billing.order.placed')`); err != nil {
		t.Fatalf("add constraint: %v", err)
	}
	if _, err := checkout(); err == nil {
		t.Fatal("want an error when the event row is refused")
	}
	written("event refused", 0, 14000000)

	if _, err := db.ExecContext(ctx, `ALTER TABLE event_outbox DROP CONSTRAINT refuse_order_placed`); err != nil {
		t.Fatalf("drop constraint: %v", err)
	}
	order, err := checkout()
	if err != nil {
		t.Fatalf("checkout with the event accepted: %v", err)
	}
	written("event accepted", 1, 10000)
	if n := countRows(t, db,
		`SELECT COUNT(*) FROM event_outbox WHERE ce_subject = $1 AND payload->>'id' = $2 AND payload->>'subdomain' = 'nu'`,
		cust.TenantID, order.ID); n != 1 {
		t.Errorf("the event does not name the Organization and its order")
	}
}
