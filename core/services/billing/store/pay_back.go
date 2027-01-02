package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

// A paid order whose launch failed for good is paid back (BSS-629). An order is
// paid from the wallet only, so the money goes back there, and the credit of the
// voucher redeemed with the order goes back to the voucher.
//
// It is a saga over two services, and order_pay_backs is its log and its audit
// record at once, one row per order:
//
//	begun     BeginPayBack writes who asked and why. From here on the order is
//	          offered to no launch.
//	closed    the organizations service closes the Organization for good, or says
//	          that it runs. For an order that changes a running one it withdraws
//	          the change instead, or says that it may still succeed. After a no, WithdrawPayBack takes the row away and the order
//	          stays paid.
//	paid      PayOrderBack moves the money, ends the order and writes paid_at, in
//	          one transaction.
//
// A row without paid_at is taken up again by the settlement-launch sweep, so a
// crash between any two steps ends nowhere. The order is the idempotency key.
//
// What goes back is read from the ledger and from nowhere else: each entry of a
// pay-back reverses entries of the purchase, takes its amount from them and
// names them in its metadata, {"reverses": [entry ids]}. The offer, the voucher
// and the order's own columns may say something else by then.
//
// A row goes with its order, when the keeping time of an erased customer ends. A
// row without paid_at holds the order and the ledger (erasureOrderRuns).
var payBackMigrations = []string{
	`CREATE TABLE IF NOT EXISTS order_pay_backs (
		order_id UUID PRIMARY KEY REFERENCES orders(id) ON DELETE CASCADE,
		requested_by TEXT NOT NULL,
		reason TEXT NOT NULL,
		requested_at TIMESTAMPTZ NOT NULL DEFAULT now(),
		attempts INT NOT NULL DEFAULT 0,
		paid_at TIMESTAMPTZ,
		amount_micro_omr BIGINT NOT NULL DEFAULT 0,
		voucher_code TEXT NOT NULL DEFAULT '',
		voucher_micro_omr BIGINT NOT NULL DEFAULT 0
	)`,
	`CREATE INDEX IF NOT EXISTS order_pay_backs_begun_idx ON order_pay_backs (attempts, requested_at) WHERE paid_at IS NULL`,
	// A table made before the record went with its order.
	`DO $$ BEGIN
		IF NOT EXISTS (SELECT 1 FROM pg_constraint WHERE conrelid = 'order_pay_backs'::regclass
			AND conname = 'order_pay_backs_order_id_fkey' AND confdeltype = 'c') THEN
			ALTER TABLE order_pay_backs DROP CONSTRAINT IF EXISTS order_pay_backs_order_id_fkey,
				ADD CONSTRAINT order_pay_backs_order_id_fkey FOREIGN KEY (order_id) REFERENCES orders(id) ON DELETE CASCADE;
		END IF;
	END $$`,
}

// changeOf is PayBack.Change of `orders o`.
const changeOf = `CASE WHEN o.org_change IS NULL THEN '' ELSE o.id::text END`

// payingBack selects the orders of `orders o` whose pay-back began and did not
// end.
const payingBack = `EXISTS (SELECT 1 FROM order_pay_backs b WHERE b.order_id = o.id AND b.paid_at IS NULL)`

// PayBackByBilling is in the record who asked when no person did: the
// Organization was deleted before any launch of it (CloseDeletedOrder).
const PayBackByBilling = "billing"

// PayBack is the record of one order's pay-back. PaidAt is nil until the money
// has moved. VoucherCode is empty when no voucher got its credit back.
type PayBack struct {
	OrderID         string     `json:"order_id"`
	TenantID        string     `json:"tenant_id"`
	RequestedBy     string     `json:"requested_by"`
	Reason          string     `json:"reason"`
	RequestedAt     time.Time  `json:"requested_at"`
	PaidAt          *time.Time `json:"paid_at"`
	AmountMicroOMR  int64      `json:"amount_micro_omr"`
	VoucherCode     string     `json:"voucher_code,omitempty"`
	VoucherMicroOMR int64      `json:"voucher_micro_omr"`
	// Change is the order's id when it changes an Organization that runs: then
	// the change is withdrawn and the Organization stays. Else "".
	Change string `json:"-"`
}

// PayBackRefusedError says why an order is not one to pay back.
type PayBackRefusedError struct{ Reason string }

func (e *PayBackRefusedError) Error() string { return e.Reason }

// orderPaidMicro is what the ledger says was paid for the order, positive.
const orderPaidMicro = `SELECT COALESCE(-SUM(amount_omr::bigint * 1000000 + amount_micro_omr), 0) AS paid` + orderPayments

// orderPayments are the ledger's entries of the payment of the order.
const orderPayments = ` FROM credit_ledger WHERE order_id = $1::text AND reason = 'order-payment'`

// errNoPayBack: the record is not there although this transaction wrote or saw
// it.
var errNoPayBack = errors.New("the record of the pay-back is gone")

// BeginPayBack writes down that the order is to be paid back. An order whose
// pay-back began or ended already gives its record back unchanged.
// ErrUnknownOrder when there is no such order, a *PayBackRefusedError when it is
// not one to pay back; nothing is written then.
func (s *Store) BeginPayBack(ctx context.Context, orderID, by, reason string) (*PayBack, error) {
	if !orderIDPattern.MatchString(orderID) {
		return nil, ErrUnknownOrder
	}
	orderID = strings.ToLower(orderID) // as the ledger has it
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("store: begin to pay order %s back: %w", orderID, err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := lockCustomerOfOrder(ctx, tx, orderID); err != nil {
		return nil, err
	}
	order, err := checkPayBack(ctx, tx, orderID)
	if err != nil {
		return nil, err
	}
	if order.Record != nil {
		return order.Record, nil
	}
	if order.Refused != "" {
		return nil, &PayBackRefusedError{Reason: order.Refused}
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO order_pay_backs (order_id, requested_by, reason) VALUES ($1, $2, $3)`, orderID, by, reason); err != nil {
		return nil, fmt.Errorf("store: begin to pay order %s back: %w", orderID, err)
	}
	p, err := payBackOf(ctx, tx, orderID)
	if err != nil {
		return nil, err
	}
	if p == nil {
		return nil, fmt.Errorf("store: begin to pay order %s back: %w", orderID, errNoPayBack)
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("store: begin to pay order %s back: %w", orderID, err)
	}
	return p, nil
}

// PayBackCheck is an order as a pay-back finds it. Refused says why it is not one
// to pay back, "" when it is. Record is its pay-back, nil when none began.
// LaunchStartedAt is when a launch of it was first taken. Change is as in PayBack.
type PayBackCheck struct {
	TenantID        string
	LaunchStartedAt *time.Time
	Refused         string
	Record          *PayBack
	Change          string
}

// CheckPayBack reads what BeginPayBack would decide now, and writes nothing.
func (s *Store) CheckPayBack(ctx context.Context, orderID string) (*PayBackCheck, error) {
	if !orderIDPattern.MatchString(orderID) {
		return nil, ErrUnknownOrder
	}
	return checkPayBack(ctx, s.db, strings.ToLower(orderID))
}

func checkPayBack(ctx context.Context, q oneRow, orderID string) (*PayBackCheck, error) {
	var status, launch string
	var price, paid int64
	var c PayBackCheck
	err := q.QueryRowContext(ctx,
		`SELECT o.status, o.tenant_id, o.launch_state, o.launch_started_at, o.amount_baisa * 1000, `+changeOf+`, (`+orderPaidMicro+`)
		   FROM orders o WHERE o.id = $1::text::uuid`, orderID).Scan(&status, &c.TenantID, &launch, &c.LaunchStartedAt, &price, &c.Change, &paid)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrUnknownOrder
	}
	if err != nil {
		return nil, fmt.Errorf("store: may order %s be paid back: %w", orderID, err)
	}
	c.Refused = payBackRefusal(status, c.TenantID, launch, c.Change != "", price, paid)
	c.Record, err = payBackOf(ctx, q, orderID)
	return &c, err
}

func payBackRefusal(status, tenantID, launch string, change bool, price, paid int64) string {
	switch {
	case status == OrderPaidBack:
		return "this order was already paid back"
	case status != "completed" || tenantID == "":
		return "this order is not a paid order of an Organization"
	case change && launch == LaunchDone:
		return "the Organization has the change of this order"
	case launch == LaunchDone:
		return "the Organization of this order was launched and ran"
	case launch == "gone":
		return "the Organization of this order was deleted, and it is not known that it never ran"
	case paid < price:
		return "the credit account holds no full payment of this order"
	}
	return ""
}

// lockCustomerOfOrder is the first statement of every transaction that begins,
// withdraws or pays a pay-back. The order of the locks is that of
// CreditOnlyCheckout: the customer's row, the Organization's id, the voucher's
// row; the record of the pay-back is written under the customer's row. TryPayBack
// alone takes only the record, and nothing after it.
func lockCustomerOfOrder(ctx context.Context, tx *sql.Tx, orderID string) error {
	if _, err := tx.ExecContext(ctx,
		`SELECT 1 FROM customers WHERE id = (SELECT customer_id FROM orders WHERE id = $1) FOR UPDATE`, orderID); err != nil {
		return fmt.Errorf("store: order %s: lock customer: %w", orderID, err)
	}
	return nil
}

// oneRow is a database or a transaction to read one row from.
type oneRow interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

// payBackOf reads the record of the order, nil when it has none.
func payBackOf(ctx context.Context, q oneRow, orderID string) (*PayBack, error) {
	var p PayBack
	err := q.QueryRowContext(ctx,
		`SELECT b.order_id, o.tenant_id, b.requested_by, b.reason, b.requested_at, b.paid_at, b.amount_micro_omr, b.voucher_code, b.voucher_micro_omr, `+changeOf+`
		   FROM order_pay_backs b JOIN orders o ON o.id = b.order_id WHERE b.order_id = $1`, orderID).
		Scan(&p.OrderID, &p.TenantID, &p.RequestedBy, &p.Reason, &p.RequestedAt, &p.PaidAt, &p.AmountMicroOMR, &p.VoucherCode, &p.VoucherMicroOMR, &p.Change)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("store: read the pay-back of order %s: %w", orderID, err)
	}
	return &p, nil
}

// PayBackOfOrder reads the record of the order, nil when it has none.
func (s *Store) PayBackOfOrder(ctx context.Context, orderID string) (*PayBack, error) {
	return payBackOf(ctx, s.db, orderID)
}

// ListBegunPayBacks returns the pay-backs whose money has not moved, the least
// tried first.
func (s *Store) ListBegunPayBacks(ctx context.Context, limit int) (begun []PayBack, err error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT b.order_id, o.tenant_id, b.requested_by, b.reason, b.requested_at, `+changeOf+`
		   FROM order_pay_backs b JOIN orders o ON o.id = b.order_id
		  WHERE b.paid_at IS NULL ORDER BY b.attempts, b.requested_at LIMIT $1`, limit)
	if err != nil {
		return nil, fmt.Errorf("store: list begun pay-backs: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var p PayBack
		if err := rows.Scan(&p.OrderID, &p.TenantID, &p.RequestedBy, &p.Reason, &p.RequestedAt, &p.Change); err != nil {
			return nil, fmt.Errorf("store: list begun pay-backs: %w", err)
		}
		begun = append(begun, p)
	}
	return begun, rows.Err()
}

// TryPayBack counts one more question to the organizations service and returns
// its number. ok is false when the pay-back is not open any more.
func (s *Store) TryPayBack(ctx context.Context, orderID string) (attempt int, ok bool, err error) {
	err = s.db.QueryRowContext(ctx,
		`UPDATE order_pay_backs SET attempts = attempts + 1 WHERE order_id = $1 AND paid_at IS NULL RETURNING attempts`, orderID).Scan(&attempt)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, fmt.Errorf("store: try the pay-back of order %s: %w", orderID, err)
	}
	return attempt, true, nil
}

// WithdrawPayBack takes a begun pay-back away, because the Organization runs:
// the order stays paid. Only the newest attempt may do it: an older one does not
// know what the newer was told. It waits for the customer's row: the record is
// never taken away under a transaction that is moving the money.
func (s *Store) WithdrawPayBack(ctx context.Context, orderID string, attempt int) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("store: withdraw the pay-back of order %s: %w", orderID, err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := lockCustomerOfOrder(ctx, tx, orderID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx,
		`DELETE FROM order_pay_backs WHERE order_id = $1 AND attempts = $2 AND paid_at IS NULL`, orderID, attempt); err != nil {
		return fmt.Errorf("store: withdraw the pay-back of order %s: %w", orderID, err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("store: withdraw the pay-back of order %s: %w", orderID, err)
	}
	return nil
}

// OrganizationDeleted: billing was told that the Organization was deleted
// (MarkOrganizationDeleted).
func (s *Store) OrganizationDeleted(ctx context.Context, tenantID string) (deleted bool, err error) {
	if err := s.db.QueryRowContext(ctx,
		`SELECT EXISTS (SELECT 1 FROM deleted_organizations WHERE tenant_id = $1)`, tenantID).Scan(&deleted); err != nil {
		return false, fmt.Errorf("store: is %s deleted: %w", tenantID, err)
	}
	return deleted, nil
}

// PayOrderBack moves the money of p, whose Organization is closed for good or
// whose change is withdrawn, and
// ends the order. However often it is called, the money moves once. The record
// is written again when an older attempt withdrew it: the closure is what counts.
func (s *Store) PayOrderBack(ctx context.Context, p *PayBack) (*PayBack, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("store: pay order %s back: %w", p.OrderID, err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := lockCustomerOfOrder(ctx, tx, p.OrderID); err != nil {
		return nil, err
	}
	paid, err := payBackTx(ctx, tx, p.OrderID, p.RequestedBy, p.Reason)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("store: pay order %s back: %w", p.OrderID, err)
	}
	return paid, nil
}

// payBackTx is the one place where the money of an order goes back. The caller
// holds the row of the customer.
func payBackTx(ctx context.Context, tx *sql.Tx, orderID, by, reason string) (*PayBack, error) {
	fail := func(step string, err error) (*PayBack, error) {
		return nil, fmt.Errorf("store: pay order %s back: %s: %w", orderID, step, err)
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO order_pay_backs (order_id, requested_by, reason) VALUES ($1, $2, $3) ON CONFLICT DO NOTHING`, orderID, by, reason); err != nil {
		return fail("record", err)
	}
	p, err := payBackOf(ctx, tx, orderID)
	if err != nil {
		return nil, err
	}
	if p == nil {
		return fail("record", errNoPayBack)
	}
	if p.PaidAt != nil {
		return p, nil
	}
	ended, err := tx.ExecContext(ctx,
		`UPDATE orders SET status = $2 WHERE id = $1 AND status = 'completed'`, orderID, OrderPaidBack)
	if err != nil {
		return fail("end the order", err)
	}
	n, err := ended.RowsAffected()
	if err != nil {
		return fail("end the order", err)
	}
	if n == 1 {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO credit_ledger (customer_id, amount_omr, amount_micro_omr, reason, order_id, external_ref, metadata)
			 SELECT o.customer_id, 0, p.paid, 'order-paid-back', o.id::text, 'pay-back:' || o.id,
			        jsonb_build_object('reverses', (SELECT jsonb_agg(id)`+orderPayments+`))
			   FROM orders o, (`+orderPaidMicro+`) AS p WHERE o.id = $1::text::uuid AND p.paid > 0`, p.OrderID); err != nil {
			return fail("credit", err)
		}
		if p.VoucherCode, p.VoucherMicroOMR, err = returnVoucherTx(ctx, tx, p.OrderID); err != nil {
			return fail("voucher", err)
		}
	} // else a billing of the release before paid it back meanwhile
	if err := tx.QueryRowContext(ctx,
		`UPDATE order_pay_backs SET paid_at = now(), voucher_code = $2, voucher_micro_omr = $3,
		        amount_micro_omr = (SELECT COALESCE(SUM(amount_micro_omr), 0) FROM credit_ledger WHERE order_id = $1::text AND reason = 'order-paid-back')
		  WHERE order_id = $1::uuid RETURNING paid_at, amount_micro_omr`, p.OrderID, p.VoucherCode, p.VoucherMicroOMR).
		Scan(&p.PaidAt, &p.AmountMicroOMR); err != nil {
		return fail("record", err)
	}
	return p, nil
}

// returnVoucherTx gives the credit of the voucher that was redeemed with the
// order back to the voucher: it can be redeemed again. How much that is says the
// entry the redemption wrote, not the voucher of today. Only a voucher that is
// still valid gets it, and only when the wallet covers it whole. Otherwise the
// credit stays with the customer, because a returned one would be lost to him or
// leave the wallet below zero, and the voucher stays redeemed.
func returnVoucherTx(ctx context.Context, tx *sql.Tx, orderID string) (code string, micro int64, err error) {
	var customerID, entry, currency string
	err = tx.QueryRowContext(ctx,
		`SELECT v.code, o.customer_id
		   FROM orders o JOIN promo_codes v ON v.code = o.promo_code
		  WHERE o.id = $1 AND v.active AND v.deleted_at IS NULL
		    AND EXISTS (SELECT 1 FROM promo_redemptions r WHERE r.customer_id = o.customer_id AND r.code = v.code)
		    FOR UPDATE OF v`, orderID).Scan(&code, &customerID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", 0, nil
	}
	if err != nil {
		return "", 0, err
	}
	// A customer holds one redemption of a code at a time, so its entry is the
	// one that no return reversed yet.
	err = tx.QueryRowContext(ctx,
		`SELECT l.id, l.currency, l.amount_omr::bigint * 1000000 + l.amount_micro_omr FROM credit_ledger l
		  WHERE l.customer_id = $1 AND l.reason = 'promo:' || $2::text
		    AND NOT EXISTS (SELECT 1 FROM credit_ledger r WHERE r.customer_id = l.customer_id
		                       AND r.reason = 'voucher-returned' AND r.metadata->'reverses' ? l.id::text)
		  ORDER BY l.created_at DESC LIMIT 1`, customerID, code).Scan(&entry, &currency, &micro)
	if errors.Is(err, sql.ErrNoRows) {
		return "", 0, nil
	}
	if err != nil {
		return "", 0, err
	}
	balance, err := walletBalance(ctx, tx, customerID, currency)
	if err != nil {
		return "", 0, err
	}
	if balance < micro {
		return "", 0, nil
	}
	if _, err := tx.ExecContext(ctx,
		`DELETE FROM promo_redemptions WHERE customer_id = $1 AND code = $2`, customerID, code); err != nil {
		return "", 0, err
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE promo_codes SET times_redeemed = times_redeemed - 1 WHERE code = $1`, code); err != nil {
		return "", 0, err
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO credit_ledger (customer_id, amount_omr, amount_micro_omr, reason, order_id, external_ref, metadata)
		 VALUES ($1, 0, $2, 'voucher-returned', $3::text, 'voucher-back:' || $3::text, jsonb_build_object('reverses', jsonb_build_array($4::text)))`,
		customerID, -micro, orderID, entry); err != nil {
		return "", 0, err
	}
	return code, micro, nil
}
