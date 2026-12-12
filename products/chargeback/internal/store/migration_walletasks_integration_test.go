package store_test

import (
	"context"
	"testing"
	"time"

	"github.com/openova-io/openova/products/chargeback/internal/store"
)

// TestIntegrationWalletAsksMigrationOverOldAttempts stands a database at the
// shape before the count of asks and the released state, holding wallet
// attempts of that shape in every state it allowed plus an intent that is no
// wallet attempt, applies the migration, and asserts each clause: every
// attempt counts as asked once (it may have been asked), the other intent
// counts none, every attempt keeps its state and gets a blank order (looked
// up when it is asked again), released is a state the database accepts after
// it and refused before it, a state outside the list stays refused, and the
// migration run a second time changes nothing.
//
// The payments: the database holds a manual and a wallet payment. Under the
// old index a wallet payment under a manual payment's reference cannot be
// stored (asserted), so no data of the old shape refuses the new indexes;
// after the migration the two kinds share a reference, while a second
// payment of the same kind under the same reference is still refused.
func TestIntegrationWalletAsksMigrationOverOldAttempts(t *testing.T) {
	const schema = "walletasks_migration"
	db := openPAYGUnmigrated(t, schema)
	ctx := context.Background()
	st := store.New(db)
	if err := st.MigrateUpTo(ctx, store.MigrationWalletAsks-1); err != nil {
		t.Fatalf("migrate to the shape before the count of asks: %v", err)
	}
	var custID string
	if err := db.QueryRowContext(ctx, `INSERT INTO customers (slug, name, admin_email, kind, billing_mode, status)
		VALUES ('acme', 'Acme', 'a@acme.example', 'external', 'chargeback', 'active') RETURNING id`).Scan(&custID); err != nil {
		t.Fatal(err)
	}
	statement := func(period string) string {
		t.Helper()
		var id string
		if err := db.QueryRowContext(ctx, `INSERT INTO statements (customer_id, period_start, period_end, currency, subtotal, tax_rate, tax, total, status, issued_at)
			VALUES ($1, $2::date, ($2::date + interval '1 month' - interval '1 day')::date, 'OMR', 5, 0, 0, 5, 'issued', $3) RETURNING id`,
			custID, period, time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC)).Scan(&id); err != nil {
			t.Fatalf("insert statement: %v", err)
		}
		return id
	}
	old := map[string]string{} // attempt id -> its state
	for i, s := range []string{store.AttemptRequested, store.AttemptTaken, store.AttemptBooked, store.AttemptDeclined, store.AttemptMismatch} {
		var id string
		if err := db.QueryRowContext(ctx, `INSERT INTO payment_intents (customer_id, purpose, statement_id, amount, currency, gateway, status, wallet_state, wallet_ledger_row)
			VALUES ($1, 'collection', $2, 5, 'OMR', 'wallet', 'requested', $3, '') RETURNING id`,
			custID, statement(time.Date(2026, time.Month(3+i), 1, 0, 0, 0, 0, time.UTC).Format("2006-01-02")), s).Scan(&id); err != nil {
			t.Fatalf("seed a %s attempt of the old shape: %v", s, err)
		}
		old[id] = s
	}
	var other string
	if err := db.QueryRowContext(ctx, `INSERT INTO payment_intents (customer_id, purpose, amount, currency, gateway, status)
		VALUES ($1, 'checkout', 5, 'OMR', 'stripe', 'pending') RETURNING id`, custID).Scan(&other); err != nil {
		t.Fatal(err)
	}
	released := statement("2026-01-01")
	insertReleased := func() error {
		_, err := db.ExecContext(ctx, `INSERT INTO payment_intents (customer_id, purpose, statement_id, amount, currency, gateway, status, wallet_state)
			VALUES ($1, 'collection', $2, 5, 'OMR', 'wallet', 'failed', 'released')`, custID, released)
		return err
	}
	if err := insertReleased(); err == nil {
		t.Fatal("before the migration a released attempt was stored: the test proves nothing")
	}
	payment := func(gateway, reference string) error {
		method := "transfer"
		if gateway == "wallet" {
			method = "gateway"
		}
		_, err := db.ExecContext(ctx, `INSERT INTO payments (customer_id, amount, method, reference, gateway) VALUES ($1, 4, $2, $3, $4)`,
			custID, method, reference, gateway)
		return err
	}
	if err := payment("manual", "led-7"); err != nil {
		t.Fatalf("seed a manual payment of the old shape: %v", err)
	}
	if err := payment("wallet", "led-8"); err != nil {
		t.Fatalf("seed a wallet payment of the old shape: %v", err)
	}
	// The old index: one reference per customer over every payment, so a
	// wallet payment under the manual payment's reference cannot exist, and
	// the new indexes cannot meet such a pair.
	if err := payment("wallet", "led-7"); err == nil {
		t.Fatal("before the migration a wallet payment under a manual payment's reference was stored: the old shape allowed the pair")
	}

	check := func(when string) {
		t.Helper()
		for id, s := range old {
			var state, order string
			var asks int
			if err := db.QueryRowContext(ctx, `SELECT wallet_state, wallet_asks, wallet_order FROM payment_intents WHERE id = $1`, id).Scan(&state, &asks, &order); err != nil {
				t.Fatalf("%s: read the %s attempt: %v", when, s, err)
			}
			if state != s || asks != 1 || order != "" {
				t.Errorf("%s: the %s attempt is %s, asked %d, order %q; want %s, asked once, no order", when, s, state, asks, order, s)
			}
		}
		var asks int
		if err := db.QueryRowContext(ctx, `SELECT wallet_asks FROM payment_intents WHERE id = $1`, other).Scan(&asks); err != nil || asks != 0 {
			t.Errorf("%s: the intent that is no wallet attempt counts %d asks (%v); want 0", when, asks, err)
		}
	}
	if err := st.MigrateUpTo(ctx, store.MigrationWalletAsks); err != nil {
		t.Fatalf("apply the migration: %v", err)
	}
	check("after the migration")
	if err := insertReleased(); err != nil {
		t.Errorf("after the migration a released attempt is refused: %v", err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE payment_intents SET wallet_state = 'refunded' WHERE id = $1`, other); err == nil {
		t.Error("after the migration a wallet state outside the list was stored")
	}
	if err := payment("wallet", "led-7"); err != nil {
		t.Errorf("after the migration a wallet payment under a manual payment's reference is refused: %v", err)
	}
	if err := payment("wallet", "led-8"); err == nil {
		t.Error("after the migration a second wallet payment under one ledger row was stored")
	}
	if err := payment("manual", "led-7"); err == nil {
		t.Error("after the migration a second manual payment under one reference was stored")
	}

	// Run twice: with its record removed the migration runs again over the
	// columns it added; it applies, and no attempt changes.
	if _, err := db.ExecContext(ctx, `DELETE FROM schema_migrations WHERE version = $1`, store.MigrationWalletAsks); err != nil {
		t.Fatal(err)
	}
	if err := st.MigrateUpTo(ctx, store.MigrationWalletAsks); err != nil {
		t.Fatalf("the migration run a second time: %v", err)
	}
	check("after the second run")
	var payments int
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM payments WHERE customer_id = $1 AND reference = 'led-7'`, custID).Scan(&payments); err != nil || payments != 2 {
		t.Errorf("after the second run %d payments carry led-7 (%v); want the manual one and the wallet one", payments, err)
	}
	if err := payment("wallet", "led-7"); err == nil {
		t.Error("after the second run a second wallet payment under one ledger row was stored")
	}
}
