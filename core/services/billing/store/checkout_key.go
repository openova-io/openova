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
// order and the debit, so a key exists exactly when its order does: an attempt
// that was refused or failed leaves no key and may run again. The primary key
// is scoped to the customer and the Organization, so the key of one can never
// find the answer of another.
//
// answer is TEXT, not JSONB: a repeat gets the same bytes, and JSONB would
// reorder them.
const checkoutKeysTable = `CREATE TABLE IF NOT EXISTS checkout_keys (
	customer_id UUID NOT NULL REFERENCES customers(id),
	tenant_id TEXT NOT NULL,
	key TEXT NOT NULL,
	fingerprint TEXT NOT NULL,
	order_id UUID NOT NULL REFERENCES orders(id),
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

// FindCheckout looks a key up for the caller and the Organization before
// anything is priced: a repeat is answered also when the offer has changed or
// cannot be read. It returns nil when the key is unknown or has expired,
// *RepeatedCheckoutError for a repeat and ErrCheckoutKeyReused for another
// content. CreditOnlyCheckout looks again under the customer lock.
func (s *Store) FindCheckout(ctx context.Context, userID, tenantID string, key *CheckoutKey) error {
	return judgeCheckoutKey(key, s.db.QueryRowContext(ctx,
		`SELECT k.fingerprint, k.answer
		   FROM checkout_keys k JOIN customers c ON c.id = k.customer_id
		  WHERE c.user_id = $1 AND k.tenant_id = $2 AND k.key = $3 AND k.expires_at > now()`,
		userID, tenantID, key.Key))
}

// findCheckoutTx is FindCheckout under the customer row lock, where it is
// final: a request that arrived while the first one still ran waited for the
// lock and reads the first one's row here.
func findCheckoutTx(ctx context.Context, tx *sql.Tx, customerID, tenantID string, key *CheckoutKey) error {
	return judgeCheckoutKey(key, tx.QueryRowContext(ctx,
		`SELECT fingerprint, answer FROM checkout_keys
		  WHERE customer_id = $1 AND tenant_id = $2 AND key = $3 AND expires_at > now()`,
		customerID, tenantID, key.Key))
}

func judgeCheckoutKey(key *CheckoutKey, row *sql.Row) error {
	var fingerprint, answer string
	err := row.Scan(&fingerprint, &answer)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return nil
	case err != nil:
		return fmt.Errorf("store: find checkout key: %w", err)
	case fingerprint != key.Fingerprint:
		return ErrCheckoutKeyReused
	}
	return &RepeatedCheckoutError{Answer: []byte(answer)}
}

// keepCheckoutTx writes the key and the answer of the order just made, after
// removing the customer's expired keys. Both use the transaction's now(), as
// findCheckoutTx does, so an expired key is free to be written again.
func keepCheckoutTx(ctx context.Context, tx *sql.Tx, order *Order, balanceAfterMicro int64, key *CheckoutKey) error {
	answer, err := key.Answer(order.ID, balanceAfterMicro)
	if err != nil {
		return fmt.Errorf("store: build checkout answer: %w", err)
	}
	if _, err := tx.ExecContext(ctx,
		`DELETE FROM checkout_keys WHERE customer_id = $1 AND expires_at <= now()`, order.CustomerID,
	); err != nil {
		return fmt.Errorf("store: remove expired checkout keys: %w", err)
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO checkout_keys (customer_id, tenant_id, key, fingerprint, order_id, answer, expires_at)
		 VALUES ($1, $2, $3, $4, $5, $6, now() + $7 * interval '1 second')`,
		order.CustomerID, order.TenantID, key.Key, key.Fingerprint, order.ID, string(answer), int64(key.Keep/time.Second),
	); err != nil {
		return fmt.Errorf("store: keep checkout key: %w", err)
	}
	return nil
}
