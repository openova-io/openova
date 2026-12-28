package store

import (
	"context"
	"fmt"
	"math/big"
	"strings"
	"time"
)

// What later orders of an Organization collected (DESIGN.md §22.11). The
// first order's amount stands on the Source (cost_sources.prepaid_amount) and
// is credited on its first statement; the payment of an order that changed the
// package of an Organization that exists is a row here, credited on the
// statement of the period it was recorded in, the period its package starts in.

// MigrationSourcePayments is the schema version that adds the payments of
// later orders. Located by content, like the others.
var MigrationSourcePayments = func() int {
	for i, m := range migrations {
		if m == sourcePaymentsMigrationSQL {
			return i + 1
		}
	}
	return len(migrations)
}()

// sourcePaymentsMigrationSQL is appended at the END of migrations.
const sourcePaymentsMigrationSQL = `
CREATE TABLE IF NOT EXISTS source_payments (
	source_id UUID NOT NULL REFERENCES cost_sources(id) ON DELETE CASCADE,
	order_id TEXT NOT NULL,
	amount NUMERIC(20,3) NOT NULL CHECK (amount > 0),
	recorded_at TIMESTAMPTZ NOT NULL,
	PRIMARY KEY (source_id, order_id)
);
`

// RecordSourcePayment records, once per order, what the checkout of a later
// order collected for the Source's package; recorded reports whether this call
// wrote the row. Only a platform Source carries one.
func (s *Store) RecordSourcePayment(ctx context.Context, sourceID, orderID string, amount Decimal, at time.Time) (recorded bool, err error) {
	if orderID == "" || at.IsZero() {
		return false, fmt.Errorf("%w: a payment names its order and its time", ErrInvalid)
	}
	if r, ok := new(big.Rat).SetString(strings.TrimSpace(string(amount))); !ok || r.Sign() <= 0 {
		return false, fmt.Errorf("%w: a payment is a positive money string, not %q", ErrInvalid, amount)
	}
	var platform bool
	if err := s.db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM cost_sources WHERE id = $1 AND layer = $2 AND NOT internal)`, sourceID, LayerPlatform).Scan(&platform); err != nil {
		return false, mapErr(err)
	}
	if !platform {
		return false, ErrNotFound
	}
	res, err := s.db.ExecContext(ctx, `INSERT INTO source_payments (source_id, order_id, amount, recorded_at) VALUES ($1, $2, $3::numeric, $4)
		ON CONFLICT (source_id, order_id) DO NOTHING`, sourceID, orderID, strings.TrimSpace(string(amount)), at.UTC())
	if err != nil {
		return false, mapErr(err)
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// SourcePayments returns the amounts recorded on the Source in [from, to), in
// time order.
func (s *Store) SourcePayments(ctx context.Context, sourceID string, from, to time.Time) ([]Decimal, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT amount::text FROM source_payments
		WHERE source_id = $1 AND recorded_at >= $2 AND recorded_at < $3 ORDER BY recorded_at, order_id`, sourceID, from.UTC(), to.UTC())
	if err != nil {
		return nil, mapErr(err)
	}
	defer func() { _ = rows.Close() }()
	var out []Decimal
	for rows.Next() {
		var d Decimal
		if err := rows.Scan(&d); err != nil {
			return nil, mapErr(err)
		}
		out = append(out, d)
	}
	return out, mapErr(rows.Err())
}
