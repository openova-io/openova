package store

import (
	"context"
	"database/sql"
	"fmt"
	"math/big"
	"strings"
	"time"
)

// walletInBilling is THE predicate of the one-store-of-credit rule: an
// Organization (kind organization) whose wallet lives in billing
// (WALLET_PROVIDER=commerce) keeps no money in the engine. For such a
// customer the engine never holds credit and never returns money; billing
// does both, on the Organization's wallet. Every check of the rule asks this
// function, so the rule has one definition.
func (s *Store) walletInBilling(kind string) bool {
	return s.WalletOwnedByCommerce() && kind == "organization"
}

// walletInBillingTx is walletInBilling for a customer named by id, read
// inside tx.
func (s *Store) walletInBillingTx(ctx context.Context, tx *sql.Tx, customerID string) (bool, error) {
	if !s.WalletOwnedByCommerce() {
		return false, nil
	}
	var kind string
	if err := tx.QueryRowContext(ctx, `SELECT kind FROM customers WHERE id = $1`, customerID).Scan(&kind); err != nil {
		return false, mapErr(err)
	}
	return s.walletInBilling(kind), nil
}

// accountCredit is one write that puts money on a customer's account in the
// engine: a payment row or a credit-note row. Amount is the credit it
// creates and Allocs how much of it settles which open invoice in the same
// transaction; whatever is not allocated stays as available credit. With
// neither row set it is a question only: would the rule accept it.
type accountCredit struct {
	CustomerID string
	Amount     *big.Rat
	Allocs     []AllocationInput
	Payment    *paymentRow
	Note       *creditNoteRow
}

// paymentRow is the payments row of an accountCredit.
type paymentRow struct {
	StatementID any
	PaidAt      time.Time
	Method      string
	Reference   string
	Status      string
	Gateway     string
	Actor       string
	Purpose     string
	IntentID    any
	Note        string
}

// creditNoteRow is the credit_notes row of an accountCredit.
type creditNoteRow struct {
	StatementID string
	Number      string
	Kind        string
	Reason      string
	Currency    string
	Subtotal    Decimal
	TaxRate     Decimal
	Tax         Decimal
	Lines       any
	IssuedAt    time.Time
	IssuedBy    string
}

// postAccountCreditTx is the ONE function that writes account credit: every
// INSERT into payments or credit_notes of the store is here, and a guard
// test (accountcredit_guard_test.go) fails when another function of the
// module writes either table. Its callers are RecordCustomerPayment (the
// account route, the top-up, the gateway callback, the payment intent, the
// import), statementPaymentTx (RecordStatementPayment and BookWalletAttempt),
// createCreditNoteTx (CreateCreditNote, the SLA credit, the cancel of an
// issued invoice, an upheld dispute) and WalletGuard, which asks before a
// gateway is reached.
//
// It holds the rule: for an Organization whose wallet is in billing
// (walletInBilling), a write is accepted only when its whole amount settles
// open issued invoices of that Organization in the same transaction — the
// allocations sum to the amount, each names an issued or sent invoice of the
// Organization, and none exceeds what that invoice still owes by any
// fraction: the judgement is exact, with no tolerance, and nothing is
// clipped for such a customer, since a clipped rest would stay as credit.
// Anything else would leave credit in the engine beside the wallet, or hand
// money back, and is refused with ErrWalletOwnedByCommerce before a row is
// written. Every other customer passes untouched. An accepted write marks
// the transaction, so that commitTx reads the customer's available credit
// before the transaction commits.
func (s *Store) postAccountCreditTx(ctx context.Context, tx *sql.Tx, c accountCredit) (paymentID int64, noteID string, err error) {
	inBilling, err := s.walletInBillingTx(ctx, tx, c.CustomerID)
	if err != nil {
		return 0, "", err
	}
	if inBilling {
		if err := markWalletCreditTx(ctx, tx, c.CustomerID); err != nil {
			return 0, "", err
		}
		if err := judgeWalletCreditTx(ctx, tx, c); err != nil {
			return 0, "", err
		}
	}
	switch {
	case c.Payment != nil && c.Note != nil:
		return 0, "", fmt.Errorf("%w: one account credit is a payment or a credit note, not both", ErrInvalid)
	case c.Payment != nil:
		p := c.Payment
		if err := tx.QueryRowContext(ctx, `INSERT INTO payments (customer_id, statement_id, amount, paid_at, method, reference, status, gateway, recorded_by, purpose, intent_id, note)
			VALUES ($1, $2, $3::numeric, $4, $5, $6, $7, $8, $9, $10, $11, $12) RETURNING id`,
			c.CustomerID, p.StatementID, string(decOf(c.Amount)), p.PaidAt.UTC(), p.Method, strings.TrimSpace(p.Reference), p.Status, p.Gateway, p.Actor, p.Purpose, p.IntentID, strings.TrimSpace(p.Note)).Scan(&paymentID); err != nil {
			return 0, "", mapErr(err)
		}
	case c.Note != nil:
		n := c.Note
		if err := tx.QueryRowContext(ctx, `INSERT INTO credit_notes (customer_id, statement_id, number, kind, reason, currency, subtotal, tax_rate, tax, total, lines, issued_at, issued_by)
			VALUES ($1, $2, $3, $4, $5, $6, $7::numeric, $8::numeric, $9::numeric, $10::numeric, $11, $12, $13) RETURNING id`,
			c.CustomerID, n.StatementID, n.Number, n.Kind, strings.TrimSpace(n.Reason), n.Currency, string(n.Subtotal), string(n.TaxRate), string(n.Tax), string(decOf(c.Amount)), n.Lines, n.IssuedAt, n.IssuedBy).Scan(&noteID); err != nil {
			return 0, "", mapErr(err)
		}
	}
	return paymentID, noteID, nil
}

// judgeWalletCreditTx is the judgement of postAccountCreditTx for an
// Organization whose wallet is in billing; it is called from there alone.
func judgeWalletCreditTx(ctx context.Context, tx *sql.Tx, c accountCredit) error {
	what := "the payment of " + string(decOf(c.Amount))
	if c.Note != nil {
		what = "a credit note of " + string(decOf(c.Amount))
	}
	sum := new(big.Rat)
	taken := map[string]*big.Rat{}
	for _, a := range c.Allocs {
		amt := ratOf(a.Amount)
		owner, status, _, outstanding, err := invoiceOutstandingTx(ctx, tx, a.StatementID)
		if err != nil {
			return err
		}
		if owner != c.CustomerID || (status != StatusIssued && status != StatusSent) {
			return fmt.Errorf("%w: %s names statement %s, which is not an open issued invoice of this Organization", ErrWalletOwnedByCommerce, what, a.StatementID)
		}
		if taken[a.StatementID] == nil {
			taken[a.StatementID] = new(big.Rat)
		}
		taken[a.StatementID].Add(taken[a.StatementID], amt)
		if taken[a.StatementID].Cmp(outstanding) > 0 {
			return fmt.Errorf("%w: %s puts %s on statement %s, which exceeds the %s it still owes", ErrWalletOwnedByCommerce, what, decOf(taken[a.StatementID]), a.StatementID, decOf(outstanding))
		}
		sum.Add(sum, amt)
	}
	if sum.Cmp(c.Amount) != 0 {
		return fmt.Errorf("%w: %s settles %s of open invoices; the rest would stay as credit in the engine", ErrWalletOwnedByCommerce, what, decOf(sum))
	}
	return nil
}

// refuseForTheWalletTx refuses an operation on a customer's engine credit —
// applying it, allocating a payment's remainder — when the customer is an
// Organization whose wallet is in billing: such a customer has no engine
// credit to move, and every movement of its money is billing's.
func (s *Store) refuseForTheWalletTx(ctx context.Context, tx *sql.Tx, customerID, what string) error {
	inBilling, err := s.walletInBillingTx(ctx, tx, customerID)
	if err != nil {
		return err
	}
	if inBilling {
		if err := markWalletCreditTx(ctx, tx, customerID); err != nil {
			return err
		}
		return fmt.Errorf("%w: %s; this Organization keeps no credit in the engine", ErrWalletOwnedByCommerce, what)
	}
	return nil
}

// allocationFor is how much of amount an allocation puts on an invoice that
// still owes outstanding. For an Organization whose wallet is in billing
// (exact) it is amount itself, or a refusal when amount exceeds what is owed
// by any fraction: nothing is clipped for such a customer, since the clipped
// rest would stay as credit in the engine. Every other customer keeps the
// minor-unit tolerance (DESIGN.md §8.6): an overshoot below half a unit is
// the settlement the dialog offered and is clipped to the balance, so
// allocations never exceed the invoice; half a unit or more is refused.
func allocationFor(outstanding, amount *big.Rat, currency string, exact bool) (*big.Rat, error) {
	over := new(big.Rat).Sub(outstanding, amount)
	if exact {
		if over.Sign() < 0 {
			return nil, fmt.Errorf("%w: an allocation of %s exceeds the %s the invoice still owes; nothing is clipped for this Organization", ErrWalletOwnedByCommerce, decOf(amount), decOf(outstanding))
		}
		return amount, nil
	}
	if overpaysAt(over, currency) {
		return nil, fmt.Errorf("%w: allocation of %s exceeds the outstanding balance of %s", ErrConflict, decOf(amount), decOf(outstanding))
	}
	if over.Sign() < 0 {
		return new(big.Rat).Set(outstanding), nil
	}
	return amount, nil
}

// noteApplied is how much of a credit note of noteTotal settles an invoice
// that still owes outstanding. Every other customer has the rest as credit
// on the account; for an Organization whose wallet is in billing (exact) a
// note above what is owed is refused, and nothing is clipped.
func noteApplied(noteTotal, outstanding *big.Rat, exact bool) (*big.Rat, error) {
	if noteTotal.Cmp(outstanding) <= 0 {
		return noteTotal, nil
	}
	if exact {
		return nil, fmt.Errorf("%w: a credit note of %s exceeds the %s the invoice still owes; nothing is clipped for this Organization", ErrWalletOwnedByCommerce, decOf(noteTotal), decOf(outstanding))
	}
	return new(big.Rat).Set(outstanding), nil
}

// WalletCreditInvariant is the invariant commitTx holds.
const WalletCreditInvariant = "an Organization whose wallet is in billing never gains available credit in the engine: after a write it holds no more than before, and exactly zero unless it held some from before its wallet moved to billing"

// WalletLegacyCreditRefusal is the sentence of the wallet path while an
// Organization still holds engine credit from before its wallet moved to
// billing: nothing is asked of billing until that credit is applied.
func WalletLegacyCreditRefusal(amount Decimal, currency string) string {
	return fmt.Sprintf("this Organization still holds %s %s of credit in the engine from before its wallet moved to billing: apply it to its statements first", amount, currency)
}

// walletInvariantRead, set by tests only, runs inside the transaction just
// before commitTx reads a marked customer's available credit.
var walletInvariantRead func(ctx context.Context, tx *sql.Tx, customerID string)

// markWalletCreditTx records in tx, transaction-locally, that a write on the
// credit of customerID, an Organization whose wallet is in billing, passed
// postAccountCreditTx, refuseForTheWalletTx or ApplyCredit, together with
// the customer's available credit at that moment, before the write. The
// first mark of a customer in a transaction is its credit before.
func markWalletCreditTx(ctx context.Context, tx *sql.Tx, customerID string) error {
	b, err := accountBalance(ctx, tx, customerID)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `SELECT set_config('chargeback.wallet_credit', coalesce(current_setting('chargeback.wallet_credit', true), '') || $1::text || '=' || $2::text || ',', true)`, customerID, string(b.AvailableCredit))
	return mapErr(err)
}

// walletCreditBreach is a marked customer whose available credit after the
// transaction's writes breaks WalletCreditInvariant.
type walletCreditBreach struct {
	customerID    string
	before, after Decimal
}

func (b *walletCreditBreach) err() error {
	return fmt.Errorf("%w: %s; the available credit would be %s where it was %s, so nothing was written", ErrWalletOwnedByCommerce, WalletCreditInvariant, b.after, b.before)
}

// walletInvariantTx reads, in tx, the available credit of every customer
// markWalletCreditTx marked and compares it with the credit before: after
// may not be above before, and must be zero unless before was above zero.
// It returns the first breach, or nil.
func walletInvariantTx(ctx context.Context, tx *sql.Tx) (*walletCreditBreach, error) {
	var marked string
	if err := tx.QueryRowContext(ctx, `SELECT coalesce(current_setting('chargeback.wallet_credit', true), '')`).Scan(&marked); err != nil {
		return nil, mapErr(err)
	}
	before := map[string]*big.Rat{}
	var order []string
	for _, entry := range strings.Split(marked, ",") {
		id, credit, ok := strings.Cut(entry, "=")
		if !ok || id == "" || before[id] != nil {
			continue
		}
		before[id] = ratOf(Decimal(credit))
		order = append(order, id)
	}
	for _, id := range order {
		if walletInvariantRead != nil {
			walletInvariantRead(ctx, tx, id)
		}
		b, err := accountBalance(ctx, tx, id)
		if err != nil {
			return nil, err
		}
		after := ratOf(b.AvailableCredit)
		if after.Cmp(before[id]) > 0 || (before[id].Sign() <= 0 && after.Sign() != 0) {
			return &walletCreditBreach{customerID: id, before: decOf(before[id]), after: b.AvailableCredit}, nil
		}
	}
	return nil, nil
}

// commitTx commits a transaction of the store that may have written credit.
// Before it commits it reads, in the same transaction, the available credit
// of every customer markWalletCreditTx marked (walletInvariantTx): credit
// after the writes above the credit before, or any credit after where there
// was none before, rolls the transaction back with an error naming
// WalletCreditInvariant, and the refusal is written to the audit trail. It
// sees what a write of a marking writer leaves, whatever that writer did in
// the transaction; a writer that does not mark is the guard tests' concern
// (accountcredit_guard_test.go). Engine credit from before an Organization's
// wallet moved to billing can therefore only go down: ApplyCredit drains it
// onto open issued statements, and nothing raises it.
func (s *Store) commitTx(ctx context.Context, tx *sql.Tx) error {
	breach, err := walletInvariantTx(ctx, tx)
	if err != nil {
		_ = tx.Rollback()
		return err
	}
	if breach != nil {
		_ = tx.Rollback()
		customerID := breach.customerID
		_ = s.Audit(ctx, &customerID, "engine", "wallet.credit_invariant.refused", map[string]any{"invariant": WalletCreditInvariant, "available_credit": string(breach.after), "credit_before": string(breach.before)})
		return breach.err()
	}
	if err := tx.Commit(); err != nil {
		return mapErr(err)
	}
	return nil
}

// wholeMinorUnits is the door of an amount a caller asks for on a recorded
// payment, a credit note or a collection intent: for an Organization whose
// wallet is in billing an amount finer than one minor unit of the wallet's
// currency is refused (ErrInvalid, WalletMinorUnitRefusal) before anything is
// written, so a rest below one unit cannot be asked for at all.
func (s *Store) wholeMinorUnits(ctx context.Context, q querier, customerID string, amount Decimal) error {
	if !s.WalletOwnedByCommerce() || WalletWholeMinorUnits(amount) {
		return nil
	}
	var kind string
	if err := q.QueryRowContext(ctx, `SELECT kind FROM customers WHERE id = $1`, customerID).Scan(&kind); err != nil {
		return mapErr(err)
	}
	if !s.walletInBilling(kind) {
		return nil
	}
	return fmt.Errorf("%w: %s", ErrInvalid, WalletMinorUnitRefusal())
}

// WholeMinorUnits is wholeMinorUnits for a caller outside the store (the
// collection intent).
func (s *Store) WholeMinorUnits(ctx context.Context, customerID string, amount Decimal) error {
	return s.wholeMinorUnits(ctx, s.db, customerID, amount)
}
