package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// PaidBackOrder is what a customer reads about his order that was paid back.
// PaidAt is nil while the money is on its way. It leaves out who asked for it.
type PaidBackOrder struct {
	CustomerID      string     `json:"-"`
	OrderID         string     `json:"order_id"`
	Reason          string     `json:"reason"`
	RequestedAt     time.Time  `json:"requested_at"`
	PaidAt          *time.Time `json:"paid_at"`
	Currency        string     `json:"currency"`
	AmountMicroOMR  int64      `json:"amount_micro_omr"`
	VoucherCode     string     `json:"voucher_code,omitempty"`
	VoucherMicroOMR int64      `json:"voucher_micro_omr"`
}

// PaidBackOrderOfTenant returns the pay-back of an Organization's order, the
// newest one. Nil when none was paid back, and while another order of the
// Organization is paid: then the Organization has what it paid for.
func (s *Store) PaidBackOrderOfTenant(ctx context.Context, tenantID string) (*PaidBackOrder, error) {
	var p PaidBackOrder
	err := s.db.QueryRowContext(ctx,
		`SELECT o.customer_id, o.id, b.reason, b.requested_at, b.paid_at, o.currency, b.amount_micro_omr,
		        b.voucher_code, b.voucher_micro_omr
		   FROM orders o JOIN order_pay_backs b ON b.order_id = o.id
		  WHERE o.tenant_id = $1
		    AND NOT EXISTS (SELECT 1 FROM orders o WHERE o.tenant_id = $1 AND o.status = 'completed' AND NOT `+payingBack+`)
		  ORDER BY b.requested_at DESC LIMIT 1`, tenantID).
		Scan(&p.CustomerID, &p.OrderID, &p.Reason, &p.RequestedAt, &p.PaidAt, &p.Currency, &p.AmountMicroOMR, &p.VoucherCode, &p.VoucherMicroOMR)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("store: paid back order of %s: %w", tenantID, err)
	}
	return &p, nil
}
