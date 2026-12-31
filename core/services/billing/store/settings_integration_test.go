package store

// integration: real Postgres via BILLING_TEST_PG_URL
//
// The payment-provider credentials leave the database (BSS-142): a settings
// table written by an older service, with the two credential columns
// filled, loses both columns when the service starts, and keeps the
// publishable key and the time of the last change. A fresh database never
// gets the columns, and a second start changes nothing.

import (
	"context"
	"database/sql"
	"strings"
	"testing"
	"time"
)

// settingsColumns lists the columns of the settings table of the current
// schema, in their order.
func settingsColumns(t *testing.T, db *sql.DB) string {
	t.Helper()
	rows, err := db.QueryContext(context.Background(),
		`SELECT column_name FROM information_schema.columns
		  WHERE table_schema = current_schema() AND table_name = 'settings'
		  ORDER BY ordinal_position`)
	if err != nil {
		t.Fatalf("read settings columns: %v", err)
	}
	defer func() { _ = rows.Close() }()
	var cols []string
	for rows.Next() {
		var c string
		if err := rows.Scan(&c); err != nil {
			t.Fatalf("scan column: %v", err)
		}
		cols = append(cols, c)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("read settings columns: %v", err)
	}
	return strings.Join(cols, ",")
}

func TestSettingsMigrationDropsTheProviderKeyColumns(t *testing.T) {
	s, db, cleanup := freshSchema(t)
	defer cleanup()
	ctx := context.Background()
	const wantCols = "id,stripe_public_key,updated_at,purchase_records_keep_months"

	// A fresh database: the table is created without the two columns and
	// holds its one row.
	if got := settingsColumns(t, db); got != wantCols {
		t.Fatalf("fresh schema: settings columns = %q, want %q", got, wantCols)
	}
	var rowsInTable int
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM settings WHERE id = 1`).Scan(&rowsInTable); err != nil {
		t.Fatalf("count settings rows: %v", err)
	}
	if rowsInTable != 1 {
		t.Fatalf("fresh schema: %d settings rows with id 1, want 1", rowsInTable)
	}

	// The table as an older service wrote it, with both credentials stored.
	changed := time.Date(2026, 11, 1, 8, 0, 0, 0, time.UTC)
	for _, q := range []string{
		`DROP TABLE settings`,
		`CREATE TABLE settings (
			id INT PRIMARY KEY DEFAULT 1,
			stripe_secret_key TEXT NOT NULL DEFAULT '',
			stripe_webhook_secret TEXT NOT NULL DEFAULT '',
			stripe_public_key TEXT NOT NULL DEFAULT '',
			updated_at TIMESTAMPTZ NOT NULL DEFAULT now(),
			CONSTRAINT settings_single_row CHECK (id = 1)
		)`,
	} {
		if _, err := db.ExecContext(ctx, q); err != nil {
			t.Fatalf("set up the older table: %v", err)
		}
	}
	if _, err := db.ExecContext(ctx,
		`INSERT INTO settings (id, stripe_secret_key, stripe_webhook_secret, stripe_public_key, updated_at)
		 VALUES (1, 'sk_old_4f9a', 'whsec_old_7c21', 'pk_kept_51Abc', $1)`, changed); err != nil {
		t.Fatalf("fill the older row: %v", err)
	}
	if got := settingsColumns(t, db); got == wantCols {
		t.Fatalf("set-up did not restore the older columns: %q", got)
	}

	// The service starts twice: the first start drops the columns, the
	// second finds them gone and changes nothing.
	for start := 1; start <= 2; start++ {
		if err := s.Migrate(ctx); err != nil {
			t.Fatalf("start %d: migrate: %v", start, err)
		}
		if got := settingsColumns(t, db); got != wantCols {
			t.Fatalf("start %d: settings columns = %q, want %q", start, got, wantCols)
		}
		st, err := s.GetSettings(ctx)
		if err != nil {
			t.Fatalf("start %d: get settings: %v", start, err)
		}
		if st.StripePublicKey != "pk_kept_51Abc" || !st.UpdatedAt.Equal(changed) {
			t.Fatalf("start %d: settings = %q %s, want %q %s", start, st.StripePublicKey, st.UpdatedAt, "pk_kept_51Abc", changed)
		}
	}

	// The publishable key is still written and read back.
	if err := s.UpdateSettings(ctx, &Settings{StripePublicKey: "pk_new_77Xyz"}); err != nil {
		t.Fatalf("update settings: %v", err)
	}
	st, err := s.GetSettings(ctx)
	if err != nil {
		t.Fatalf("get settings after update: %v", err)
	}
	if st.StripePublicKey != "pk_new_77Xyz" || !st.UpdatedAt.After(changed) {
		t.Fatalf("after update: settings = %q %s, want %q after %s", st.StripePublicKey, st.UpdatedAt, "pk_new_77Xyz", changed)
	}
}
