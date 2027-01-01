package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

// PaidOrderOfTenant returns the newest order an Organization has paid, nil when
// none is paid. The first order and each change of a running Organization
// (order_change.go) are orders of their own, and every one carries the whole
// purchase, so the newest says what the Organization has. An order that is
// being paid back is not paid any more: nobody may launch it. A read error is
// an error, never "not paid" and never "paid".
func (s *Store) PaidOrderOfTenant(ctx context.Context, tenantID string) (*Order, error) {
	var id string
	err := s.db.QueryRowContext(ctx,
		`SELECT o.id FROM orders o WHERE o.tenant_id = $1 AND o.status = 'completed' AND NOT `+payingBack+` ORDER BY o.created_at DESC LIMIT 1`,
		tenantID).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("store: paid order of %s: %w", tenantID, err)
	}
	return s.GetOrder(ctx, id)
}

// HoldsPayment says whether an order of the Organization is paid and its money
// is not back yet. Unlike PaidOrderOfTenant it counts an order whose pay-back
// has begun: nobody may launch that one, but its pay-back still needs the record
// of the Organization, which is closed before the money moves (pay_back.go). A
// read error is an error, never "no".
func (s *Store) HoldsPayment(ctx context.Context, tenantID string) (holds bool, err error) {
	if err := s.db.QueryRowContext(ctx,
		`SELECT EXISTS (SELECT 1 FROM orders WHERE tenant_id = $1 AND status = 'completed')`, tenantID).Scan(&holds); err != nil {
		return false, fmt.Errorf("store: does billing hold a payment of %s: %w", tenantID, err)
	}
	return holds, nil
}
