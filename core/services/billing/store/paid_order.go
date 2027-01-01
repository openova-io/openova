package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

// PaidOrderOfTenant returns the order an Organization has paid, nil when none
// is paid. The debit transaction refuses a second paid order of one
// Organization (refuseSecondPaymentTx), so there is at most one; the newest
// wins for rows older than that rule. An order that is being paid back is not
// paid any more: nobody may launch it. A read error is an error, never "not
// paid" and never "paid".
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
