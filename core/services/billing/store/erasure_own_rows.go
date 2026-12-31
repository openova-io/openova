package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/openova-io/openova/core/services/shared/outbox"
)

// Billing's own part in the erasure of a customer (BSS-622). Billing answers
// the request it published itself, on the same path as every other service:
// it erases its rows and writes its answer into the outbox in one transaction,
// so an erasure cut in the middle leaves nothing done and is done again whole.

// ErasureServiceBilling is the name under which billing answers.
const ErasureServiceBilling = "billing"

// erasureOwnAnswer keeps billing's answer beside the erasure. A repeated
// request sends it again and changes nothing else. It names no person.
const erasureOwnAnswer = `ALTER TABLE customer_erasures ADD COLUMN IF NOT EXISTS billing_answer JSONB`

const (
	erasureLawReason = "The law on invoices asks to keep the records of a purchase."

	erasureUnpaidReason = "An Organization may have been set up from it, and its bill is settled by the order's id. It names the customer only by the row's number."

	erasureUserIDReason = "By the user id a repeated request finds this report, and a session that is still open cannot write the address again. It names no person by itself." + erasureDigestReason

	erasureUserIDAddressReason = "The user id of this account is a mail address, so it names the person. It stays because by it a repeated request finds this report, and a session that is still open finds the erased account." + erasureDigestReason

	erasureDigestReason = " The digest does not show the address, but an address somebody already knows can be compared with it."

	erasureOtherAccountReason = "The same mail address belongs to another account, which this request does not name; erase that account too to remove it."
)

// erasureMention is a column of a record that stays but may name the person:
// the address inside it becomes the pseudonym of the erasure.
type erasureMention struct {
	table, column string
	json          bool
}

var erasureMentions = []erasureMention{
	{"promo_codes", "description", false},
	{"promo_codes", "revoked_by", false},
	{"credit_ledger", "reason", false},
	{"credit_ledger", "metadata", true},
	{"customer_erasures", "requested_by", false},
	{"order_pay_backs", "requested_by", false},
	{"order_pay_backs", "reason", false},
	{"event_outbox", "ce_subject", false},
	{"event_outbox", "payload", true},
	{"event_outbox", "last_error", false},
}

// erasurePaidOrder selects the orders d that were paid, also one whose payment
// went back to the wallet since: both are the record of a purchase.
const erasurePaidOrder = `d.status IN ('completed', '` + OrderPaidBack + `')`

// erasureRecords are the records of a purchase, which stay for the keeping
// time of the Sovereign. d is the record and at the date the keeping time
// counts from. The optional tables are those of the former card checkout:
// only an older database has them.
var erasureRecords = []struct {
	what, table, at, only string
	optional              bool
}{
	{"paid orders", "orders", "d.created_at", " AND " + erasurePaidOrder, false},
	{"entries of the credit account", "credit_ledger", "d.created_at", "", false},
	{"redeemed vouchers", "promo_redemptions", "d.created_at", "", false},
	{"invoices of the former card checkout", "invoices", "d.created_at", "", true},
	{"subscriptions of the former card checkout", "subscriptions", "d.updated_at", "", true},
}

// EraseCustomer erases the person of a recorded erasure from billing's rows
// and writes billing's answer into the outbox, in one transaction. An erasure
// that billing answered before sends the same answer again and changes nothing.
// Whom to erase and how long to keep is read from billing's own record, never
// from the event. ErrErasureUnknown when no erasure has this id.
func (s *Store) EraseCustomer(ctx context.Context, erasureID string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("store: erase: begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	e := ownErasure{tx: tx, id: erasureID, out: ErasureAnswer{
		ErasureID: erasureID, Service: ErasureServiceBilling, Removed: []ErasureRemoved{}, Kept: []ErasureKept{}}}
	err = tx.QueryRowContext(ctx,
		`SELECT user_id, keep_months FROM customer_erasures WHERE id = $1`, erasureID).Scan(&e.userID, &e.keepMonths)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrErasureUnknown
	}
	if err != nil {
		return fmt.Errorf("store: erase: read erasure: %w", err)
	}
	// The customer's row first, then the erasure's: the order of
	// RequestErasure. A checkout of the customer waits for the first lock.
	err = tx.QueryRowContext(ctx,
		`SELECT id, btrim(email) FROM customers WHERE user_id = $1 FOR UPDATE`, e.userID).Scan(&e.customerID, &e.address)
	if err != nil {
		// Billing deletes no customer: a missing row is a fault, not an end.
		return fmt.Errorf("store: erase: read customer: %w", err)
	}
	var answer []byte
	if err := tx.QueryRowContext(ctx,
		`SELECT billing_answer FROM customer_erasures WHERE id = $1 FOR UPDATE`, erasureID).Scan(&answer); err != nil {
		return fmt.Errorf("store: erase: read answer: %w", err)
	}
	if answer == nil {
		if err := e.run(ctx); err != nil {
			return err
		}
		if answer, err = json.Marshal(e.out); err != nil {
			return fmt.Errorf("store: erase: marshal answer: %w", err)
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE customer_erasures SET billing_answer = $2 WHERE id = $1`, erasureID, answer); err != nil {
			return fmt.Errorf("store: erase: keep answer: %w", err)
		}
	}
	if _, err := outbox.InsertTx(ctx, tx, ErasureAnsweredSubject, answer); err != nil {
		return fmt.Errorf("store: erase: write outbox: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("store: erase: commit: %w", err)
	}
	return nil
}

// ownErasure is one run over billing's rows inside tx.
type ownErasure struct {
	tx                              *sql.Tx
	id, userID, customerID, address string
	keepMonths                      int
	out                             ErasureAnswer
}

func (e *ownErasure) run(ctx context.Context) error {
	for _, step := range []func(context.Context) error{e.personalFields, e.mentions, e.records, e.identifiers} {
		if err := step(ctx); err != nil {
			return err
		}
	}
	return nil
}

// personalFields blanks the address and the card processor's identifiers and
// deletes the stored keys of the customer's checkouts.
func (e *ownErasure) personalFields(ctx context.Context) error {
	const card = "identifiers and invoice links at the former card processor"
	changes := []struct{ what, query string }{
		{"mail address", `UPDATE customers SET email = '' WHERE id = $1 AND email <> ''`},
		{"stored keys of purchases", `DELETE FROM checkout_keys WHERE customer_id = $1`},
		{card, `UPDATE customers SET stripe_customer_id = NULL WHERE id = $1 AND stripe_customer_id IS NOT NULL`},
		{card, `UPDATE orders SET stripe_session_id = NULL WHERE customer_id = $1 AND stripe_session_id IS NOT NULL`},
	}
	// The invoice's amount, period and date stay as the record of the purchase;
	// its number at the processor and the link to its document lead to the person.
	for _, old := range []struct{ table, query string }{
		{"subscriptions", `UPDATE subscriptions SET stripe_subscription_id = NULL WHERE customer_id = $1 AND stripe_subscription_id IS NOT NULL`},
		{"invoices", `UPDATE invoices SET stripe_invoice_id = NULL, pdf_url = NULL
			WHERE customer_id = $1 AND (stripe_invoice_id IS NOT NULL OR pdf_url IS NOT NULL)`},
	} {
		has, err := e.hasTable(ctx, old.table)
		if err != nil {
			return err
		}
		if has {
			changes = append(changes, struct{ what, query string }{card, old.query})
		}
	}
	for _, q := range changes {
		if err := e.remove(ctx, q.what, q.query, e.customerID); err != nil {
			return err
		}
	}
	return nil
}

// mentions replaces the address in the records that stay by the pseudonym of
// the erasure: what was done stays readable, not who did it. Who retired a
// voucher, requested an erasure or paid an order back may be written as the user id instead.
func (e *ownErasure) mentions(ctx context.Context) error {
	if _, err := e.tx.ExecContext(ctx, erasureTakesTheGate); err != nil {
		return fmt.Errorf("store: erase: wait for the writers under way: %w", err)
	}
	alias := "erased:" + e.id
	const what = "mentions in the history, now a pseudonym"
	// The user id may be the address that another account has now.
	const otherAccount = ` AND NOT EXISTS (SELECT 1 FROM customers WHERE lower(btrim(email)) = lower(btrim($1)))`
	for _, query := range []string{
		`UPDATE promo_codes SET revoked_by = $2 WHERE revoked_by = $1` + otherAccount,
		`UPDATE customer_erasures SET requested_by = $2 WHERE requested_by = $1` + otherAccount,
		`UPDATE order_pay_backs SET requested_by = $2 WHERE requested_by = $1` + otherAccount,
	} {
		if err := e.remove(ctx, what, query, e.userID, alias); err != nil {
			return err
		}
	}
	if e.address == "" {
		return nil
	}
	for _, m := range erasureMentions {
		cast := ""
		if m.json {
			cast = "::jsonb"
		}
		text := m.column + `::text`
		clean := fmt.Sprintf(`billing_erase_address(%s, $1, %t, $2)`, text, m.json)
		if err := e.remove(ctx, what, `UPDATE `+m.table+` SET `+m.column+` = `+clean+cast+`
			WHERE `+text+fmt.Sprintf(` ~ (SELECT billing_address_pattern($1, %t))`, m.json)+` AND `+clean+` <> `+text,
			e.address, alias); err != nil {
			return err
		}
	}
	// Last: with the digest there the triggers judge every column of a row, and
	// the report counts each mention. The address may be a newer one than the
	// request was made for.
	if _, err := e.tx.ExecContext(ctx, `INSERT INTO erased_addresses (erasure_id, address_digest) VALUES ($1, $2) ON CONFLICT DO NOTHING`,
		e.id, ErasureAddressDigest(e.id, e.address)); err != nil {
		return fmt.Errorf("store: erase: remember the digest: %w", err)
	}
	return nil
}

// records reports the records of a purchase, with the day their keeping ends.
func (e *ownErasure) records(ctx context.Context) error {
	for _, r := range erasureRecords {
		if r.optional {
			has, err := e.hasTable(ctx, r.table)
			if err != nil {
				return err
			}
			if !has {
				continue
			}
		}
		var n int64
		var last sql.NullTime
		if err := e.tx.QueryRowContext(ctx, `SELECT count(*), max(`+r.at+`) FROM `+r.table+` d
			WHERE d.customer_id = $1`+r.only, e.customerID).Scan(&n, &last); err != nil {
			return fmt.Errorf("store: erase: %s: %w", r.what, err)
		}
		if n > 0 {
			until := last.Time.UTC().AddDate(0, e.keepMonths, 0).Format(time.DateOnly)
			e.keep(r.what, n, erasureLawReason, &until)
		}
	}
	var unpaid int64
	if err := e.tx.QueryRowContext(ctx,
		`SELECT count(*) FROM orders d WHERE d.customer_id = $1 AND NOT `+erasurePaidOrder, e.customerID).Scan(&unpaid); err != nil {
		return fmt.Errorf("store: erase: unpaid orders: %w", err)
	}
	e.keep("orders without a payment", unpaid, erasureUnpaidReason, nil)
	return nil
}

// identifiers reports what still points to the person: the user id, and the
// address where another account has it too.
func (e *ownErasure) identifiers(ctx context.Context) error {
	reason := erasureUserIDReason
	if strings.Contains(e.userID, "@") {
		reason = erasureUserIDAddressReason
	}
	e.keep("user id on the customer's row, with the digest of the erased address", 1, reason, nil)
	if e.address == "" {
		return nil
	}
	var others int64
	if err := e.tx.QueryRowContext(ctx,
		`SELECT count(*) FROM customers WHERE id <> $1 AND lower(btrim(email)) = lower($2)`,
		e.customerID, e.address).Scan(&others); err != nil {
		return fmt.Errorf("store: erase: other accounts: %w", err)
	}
	e.keep("mail address of another account", others, erasureOtherAccountReason, nil)
	return nil
}

func (e *ownErasure) hasTable(ctx context.Context, table string) (has bool, err error) {
	if err := e.tx.QueryRowContext(ctx, `SELECT to_regclass($1) IS NOT NULL`, table).Scan(&has); err != nil {
		return false, fmt.Errorf("store: erase: look for table %s: %w", table, err)
	}
	return has, nil
}

// remove runs one change and adds its rows to the answer's line of what.
func (e *ownErasure) remove(ctx context.Context, what, query string, args ...any) error {
	res, err := e.tx.ExecContext(ctx, query, args...)
	if err != nil {
		return fmt.Errorf("store: erase: %s: %w", what, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("store: erase: %s: %w", what, err)
	}
	if n == 0 {
		return nil
	}
	if last := len(e.out.Removed) - 1; last >= 0 && e.out.Removed[last].What == what {
		e.out.Removed[last].Count += n
		return nil
	}
	e.out.Removed = append(e.out.Removed, ErasureRemoved{What: what, Count: n})
	return nil
}

func (e *ownErasure) keep(what string, n int64, reason string, until *string) {
	if n > 0 {
		e.out.Kept = append(e.out.Kept, ErasureKept{What: what, Count: n, Reason: reason, Until: until})
	}
}
