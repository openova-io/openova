package store

import (
	"context"
	"fmt"
	"math/big"
	"strings"
	"time"
)

// What later orders of an Organization collected (DESIGN.md §22.11). The
// first order's amount stands on the Source (cost_sources.prepaid_amount); the
// payment of an order that changed an Organization that exists is a row here.
// Both are credited from the statement of their period on, until they are used
// up (rating.CheckoutCredits).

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

// SourcePayment is what the checkout of one later order collected.
type SourcePayment struct {
	Amount     Decimal
	RecordedAt time.Time
}

// SourcePayments returns the payments recorded on the Source before t, in time
// order.
func (s *Store) SourcePayments(ctx context.Context, sourceID string, t time.Time) ([]SourcePayment, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT amount::text, recorded_at FROM source_payments
		WHERE source_id = $1 AND recorded_at < $2 ORDER BY recorded_at, order_id`, sourceID, t.UTC())
	if err != nil {
		return nil, mapErr(err)
	}
	defer func() { _ = rows.Close() }()
	var out []SourcePayment
	for rows.Next() {
		var p SourcePayment
		if err := rows.Scan(&p.Amount, &p.RecordedAt); err != nil {
			return nil, mapErr(err)
		}
		out = append(out, p)
	}
	return out, mapErr(rows.Err())
}

// CheckoutCredited returns the sum the statements of periods before from
// credited on the Source under sku, as a positive amount, and whether the
// Source's first statement is one of them. A cancelled statement credited
// nothing. A partner's customer sees the credit at the retail price, so the
// list amount is read where there is one.
func (s *Store) CheckoutCredited(ctx context.Context, sourceID, sku string, from time.Time) (sum Decimal, onFirst bool, err error) {
	err = s.db.QueryRowContext(ctx, `WITH l AS (
			SELECT st.period_start, l.sku, COALESCE(l.list_amount, l.amount) AS amount
			FROM rated_lines l JOIN statements st ON st.id = l.statement_id
			WHERE l.source_id = $1 AND st.period_start < $3::date AND st.status <> $4)
		SELECT COALESCE(-SUM(amount) FILTER (WHERE sku = $2), 0)::text,
			COALESCE(MIN(period_start) FILTER (WHERE sku = $2) = MIN(period_start), FALSE) FROM l`,
		sourceID, sku, from.UTC().Format("2006-01-02"), StatusCancelled).Scan(&sum, &onFirst)
	return sum, onFirst, mapErr(err)
}
