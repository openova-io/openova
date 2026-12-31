package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// checkoutKeysTable holds one row per paid checkout: the key the request came
// with and the answer it got. The row is written in the transaction of the
// order and the debit: an attempt that was refused or failed leaves no key and
// may run again. The primary key is scoped to the customer and the
// Organization, so the key of one can never find the answer of another.
//
// A row without an order is a closed key (CloseCheckout): it has paid nothing
// and never will.
//
// A row goes with its order and with its customer, so it never stands in the
// way of an erasure.
//
// answer is TEXT, not JSONB: a repeat gets the same bytes, and JSONB would
// reorder them.
const checkoutKeysTable = `CREATE TABLE IF NOT EXISTS checkout_keys (
	customer_id UUID NOT NULL REFERENCES customers(id) ON DELETE CASCADE,
	tenant_id TEXT NOT NULL,
	key TEXT NOT NULL,
	fingerprint TEXT NOT NULL,
	order_id UUID REFERENCES orders(id) ON DELETE CASCADE,
	answer TEXT NOT NULL,
	created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
	expires_at TIMESTAMPTZ NOT NULL,
	PRIMARY KEY (customer_id, tenant_id, key)
)`

// CheckoutKey makes a checkout happen once for one key.
type CheckoutKey struct {
	// Key names the attempt, within the customer and the Organization.
	Key string
	// Fingerprint identifies the content of the request.
	Fingerprint string
	// Keep is how long a repeat is recognised.
	Keep time.Duration
	// BesidesOrder is the order the customer was shown and wants one more of
	// (refuseSamePurchase).
	BesidesOrder string
	// Gone holds the Organizations that the tenant service confirmed as deleted
	// for this request (refuseSamePurchase).
	Gone []string
	// Answer builds the response of the paid order. It runs inside the
	// transaction; its bytes are kept with the key.
	Answer func(orderID string, balanceAfterMicro int64) ([]byte, error)
}

// RepeatedCheckoutError reports a request whose key already paid an order.
// Nothing was written; Answer is what the first request was answered.
type RepeatedCheckoutError struct{ Answer []byte }

func (e *RepeatedCheckoutError) Error() string { return "checkout already done under this key" }

// ErrCheckoutKeyReused reports a key that already paid an order with another
// content. Nothing was written.
var ErrCheckoutKeyReused = errors.New("checkout key was used for another order")

// ErrCheckoutKeyClosed reports a key that paid nothing before it was closed. No
// request under it ever pays.
var ErrCheckoutKeyClosed = errors.New("checkout key was closed without an order")

// FindCheckout looks a key up for the caller and the Organization before
// anything is priced: a repeat is answered also when the offer has changed or
// cannot be read. It returns nil when the key is unknown or has expired,
// *RepeatedCheckoutError for a repeat, ErrCheckoutKeyReused for another content
// and ErrCheckoutKeyClosed for a closed key. CreditOnlyCheckout looks again
// under the customer lock.
func (s *Store) FindCheckout(ctx context.Context, userID, tenantID string, key *CheckoutKey) error {
	return judgeCheckoutKey(key, s.db.QueryRowContext(ctx,
		`SELECT k.fingerprint, k.answer, k.order_id IS NULL
		   FROM checkout_keys k JOIN customers c ON c.id = k.customer_id
		  WHERE c.user_id = $1 AND k.tenant_id = $2 AND k.key = $3 AND k.expires_at > now()`,
		userID, tenantID, key.Key))
}

// findCheckoutTx is FindCheckout under the customer row lock, where it is
// final: a request that arrived while the first one still ran waited for the
// lock and reads the first one's row here.
func findCheckoutTx(ctx context.Context, tx *sql.Tx, customerID, tenantID string, key *CheckoutKey) error {
	return judgeCheckoutKey(key, tx.QueryRowContext(ctx,
		`SELECT fingerprint, answer, order_id IS NULL FROM checkout_keys
		  WHERE customer_id = $1 AND tenant_id = $2 AND key = $3 AND expires_at > now()`,
		customerID, tenantID, key.Key))
}

func judgeCheckoutKey(key *CheckoutKey, row *sql.Row) error {
	var fingerprint, answer string
	var closed bool
	err := row.Scan(&fingerprint, &answer, &closed)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return nil
	case err != nil:
		return fmt.Errorf("store: find checkout key: %w", err)
	case closed:
		return ErrCheckoutKeyClosed
	case fingerprint != key.Fingerprint:
		return ErrCheckoutKeyReused
	}
	return &RepeatedCheckoutError{Answer: []byte(answer)}
}

// CloseCheckout answers the question whether a key has paid, for good: a key
// that has not is closed, so a first request that is still on its way, or waits
// for the customer row, is refused when its turn comes. It takes the same
// customer row as CreditOnlyCheckout, so it waits for one that is running.
//
// It returns ErrCheckoutKeyClosed when the key has paid nothing,
// *RepeatedCheckoutError or ErrCheckoutKeyReused when it has paid,
// *AlreadyOrderedError when the customer paid for the Organization without a key
// (findUnkeyedOrderTx) or an older version of billing, which keeps no keys,
// placed the order of the Organization (findUnjudgedOrderTx), and any other
// error when the question could not be answered.
func (s *Store) CloseCheckout(ctx context.Context, customerID, tenantID string, key *CheckoutKey) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("store: begin close checkout: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	var locked string
	if err := tx.QueryRowContext(ctx,
		`SELECT id FROM customers WHERE id = $1 FOR UPDATE`, customerID,
	).Scan(&locked); err != nil {
		return fmt.Errorf("store: lock customer: %w", err)
	}
	kept := findCheckoutTx(ctx, tx, customerID, tenantID, key)
	if kept != nil && !errors.Is(kept, ErrCheckoutKeyClosed) {
		return kept
	}
	// Also for a closed key: a release that keeps no keys does not know that it
	// is closed, and may have paid the late first request since.
	if err := findUnkeyedOrderTx(ctx, tx, customerID, tenantID); err != nil {
		return err
	}
	if err := findUnjudgedOrderTx(ctx, tx, customerID, tenantID); err != nil {
		return err
	}
	if kept != nil {
		return kept
	}
	if err := writeCheckoutKeyTx(ctx, tx, customerID, tenantID, key, sql.NullString{}, ""); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("store: commit close checkout: %w", err)
	}
	return ErrCheckoutKeyClosed
}

// findUnkeyedOrderTx returns an *AlreadyOrderedError that names the customer's
// newest paid order for the Organization that no valid key answers for, or nil.
// A release that kept no keys left its orders so. Such an order may be the one a
// question is about, so "not placed" would be a guess. An order under another
// key is not, and another person's order is not looked at.
func findUnkeyedOrderTx(ctx context.Context, tx *sql.Tx, customerID, tenantID string) error {
	placed := PlacedOrder{TenantID: tenantID}
	err := tx.QueryRowContext(ctx,
		`SELECT id FROM orders o
		  WHERE customer_id = $1 AND tenant_id = $2 AND status = 'completed'
		    AND NOT EXISTS (SELECT 1 FROM checkout_keys k WHERE k.order_id = o.id AND k.expires_at > now())
		  ORDER BY created_at DESC, id LIMIT 1`, customerID, tenantID).Scan(&placed.OrderID)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return nil
	case err != nil:
		return fmt.Errorf("store: find an order without a key: %w", err)
	}
	return &AlreadyOrderedError{PlacedOrder: placed}
}

// keepCheckoutTx writes the key and the answer of the order just made.
func keepCheckoutTx(ctx context.Context, tx *sql.Tx, order *Order, balanceAfterMicro int64, key *CheckoutKey) error {
	answer, err := key.Answer(order.ID, balanceAfterMicro)
	if err != nil {
		return fmt.Errorf("store: build checkout answer: %w", err)
	}
	return writeCheckoutKeyTx(ctx, tx, order.CustomerID, order.TenantID, key,
		sql.NullString{String: order.ID, Valid: true}, string(answer))
}

// writeCheckoutKeyTx writes one row after removing the customer's expired keys.
// Both use the transaction's now(), as findCheckoutTx does, so an expired key
// is free to be written again.
func writeCheckoutKeyTx(ctx context.Context, tx *sql.Tx, customerID, tenantID string, key *CheckoutKey, orderID sql.NullString, answer string) error {
	if _, err := tx.ExecContext(ctx,
		`DELETE FROM checkout_keys WHERE customer_id = $1 AND expires_at <= now()`, customerID,
	); err != nil {
		return fmt.Errorf("store: remove expired checkout keys: %w", err)
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO checkout_keys (customer_id, tenant_id, key, fingerprint, order_id, answer, expires_at)
		 VALUES ($1, $2, $3, $4, $5, $6, now() + $7 * interval '1 second')`,
		customerID, tenantID, key.Key, key.Fingerprint, orderID, answer, int64(key.Keep/time.Second),
	); err != nil {
		return fmt.Errorf("store: keep checkout key: %w", err)
	}
	return nil
}
