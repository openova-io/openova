package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"time"

	"github.com/lib/pq"
)

// GatewayWallet is the gateway label of a payment billing took from an
// Organization's wallet. BookWalletAttempt is the only code that writes it:
// the label says billing debited the wallet, and only billing's settled
// answer with the ledger row of its debit can say so. The record routes
// (RecordCustomerPayment and RecordStatementPayment) refuse it from any
// caller, in normalisePayment.
const GatewayWallet = "wallet"

// The two callers of BookWalletAttempt: the issue of a statement, and a
// collection intent whose gateway is the wallet.
const (
	WalletTriggerIssue  = "issue"
	WalletTriggerIntent = "intent"
)

// WalletCurrency is the one currency an Organization's wallet in billing
// holds. It is named here only: WalletAttemptFor writes no attempt for an
// invoice in another currency, so billing is asked nothing, and the refusal
// says WalletCurrencyRefusal.
const WalletCurrency = "OMR"

// WalletCurrencyRefusal is the one sentence a statement in another currency
// than the wallet's is refused with.
func WalletCurrencyRefusal(currency string) string {
	return fmt.Sprintf("the wallet holds %s; this invoice is in %s", WalletCurrency, currency)
}

// WalletCurrencyMatches says whether a statement in currency can be settled
// from the wallet.
func WalletCurrencyMatches(currency string) bool {
	return strings.EqualFold(strings.TrimSpace(currency), WalletCurrency)
}

// WalletMinorUnit is one minor unit of WalletCurrency, named beside it.
const WalletMinorUnit = "0.001"

// WalletMinorUnitRefusal is the one sentence an amount finer than one minor
// unit of the wallet's currency is refused with.
func WalletMinorUnitRefusal() string {
	return "an amount is a whole number of " + WalletMinorUnit + " " + WalletCurrency
}

// WalletWholeMinorUnits says whether amount is a whole number of
// WalletMinorUnit.
func WalletWholeMinorUnits(amount Decimal) bool {
	r, ok := new(big.Rat).SetString(strings.TrimSpace(string(amount)))
	if !ok {
		return false
	}
	unit, _ := new(big.Rat).SetString(WalletMinorUnit)
	return r.Quo(r, unit).IsInt()
}

// walletLockHeld, when a test sets it, runs while BookWalletAttempt holds the
// statement's row lock and the attempt's, so a test can keep one booking's
// transaction open while a second runs.
var walletLockHeld func(statementID string)

// outcomeSettled is the settle seam's Settled outcome (settle.Settled); the
// store cannot import settle, which imports the store.
const outcomeSettled = "settled"

// walletGatewayRefused is the sentence a record route answers to the
// gateway value wallet.
const walletGatewayRefused = "the gateway wallet is written only when billing has debited the Organization's wallet; record this payment with the gateway that took it"

// walletAskedNothing ends every sentence WalletAttemptFor refuses with: it
// runs before billing is asked, so nothing was taken.
const walletAskedNothing = "; nothing was requested from billing"

// The states of a wallet attempt (payment_intents.wallet_state). requested,
// taken and mismatch are OPEN: the partial unique index
// payment_intents_one_open_wallet_attempt allows one per statement, and an
// open attempt holds the statement (walletHoldTx).
const (
	AttemptRequested = "requested"
	AttemptTaken     = "taken"
	AttemptBooked    = "booked"
	AttemptDeclined  = "declined"
	AttemptMismatch  = "mismatch"
	AttemptReleased  = "released"
)

// The outcomes of billing's answer to a wallet attempt. AnswerDeclined is a
// refusal billing gave AFTER it looked the request id up (too little in the
// wallet): it proves nothing was taken. AnswerNotLooked is a refusal given
// before the lookup (an unknown order, a request the adapter refused): on
// the first ask it proves nothing was taken, on a retry it proves nothing.
// AnswerError is no answer (an error, a timeout).
const (
	AnswerSettled   = outcomeSettled
	AnswerDeclined  = "declined"
	AnswerNotLooked = "not-looked"
	AnswerError     = "error"
)

// WalletAttempt is the engine's durable record of a wallet debit it asks
// billing for: a payment intent (purpose collection, gateway wallet) with a
// wallet_state. Its ID is the request id billing is sent, so one request id
// names one amount.
type WalletAttempt struct {
	ID          string
	StatementID string
	CustomerID  string
	Amount      Decimal
	Currency    string
	State       string
	LedgerRow   string
	PaymentID   int64
	RequestedBy string
	Detail      string
	Asks        int
	// OrderID is the billing order the attempt asks to debit, looked up
	// once before the attempt was written; every ask sends it as written.
	OrderID string
}

// WalletAnswer is billing's answer to one wallet attempt as the settle seam
// carried it. Amount is billing's amount when its answer carries one (it
// carries none today); LedgerRow is the ledger row of its debit.
type WalletAnswer struct {
	Outcome   string
	Gateway   string
	LedgerRow string
	Duplicate bool
	Amount    Decimal
	Detail    string
}

// WalletBooked is what BookWalletAttempt came to. Booked is false when the
// attempt was already booked: nothing was written, and Detail says so.
type WalletBooked struct {
	Statement Statement
	Payment   StatementPayment
	Booked    bool
	Detail    string
}

// WalletHoldRefusal is the one sentence every writer that would change what
// is owed on a statement is refused with while a wallet attempt is open.
func WalletHoldRefusal(amount Decimal, currency string) string {
	return fmt.Sprintf("a wallet collection of %s %s is in progress for this statement", amount, currency)
}

// walletHeldError is the hold's refusal. It is a conflict (it unwraps to
// ErrConflict), and a caller that reads a conflict as a repeat of its own
// write (an imported payment's reference) must still pass it on: nothing was
// written.
type walletHeldError struct{ err error }

func (e walletHeldError) Error() string { return e.err.Error() }
func (e walletHeldError) Unwrap() error { return e.err }

// isWalletHeld says the error is the hold's refusal.
func isWalletHeld(err error) bool {
	var h walletHeldError
	return errors.As(err, &h)
}

const walletAttemptColumns = `id, COALESCE(statement_id::text, ''), customer_id, amount::text, currency, wallet_state, wallet_ledger_row, COALESCE(payment_id, 0), requested_by, detail, wallet_asks, wallet_order`

func scanWalletAttempt(row interface{ Scan(...any) error }) (WalletAttempt, error) {
	var a WalletAttempt
	err := row.Scan(&a.ID, &a.StatementID, &a.CustomerID, &a.Amount, &a.Currency, &a.State, &a.LedgerRow, &a.PaymentID, &a.RequestedBy, &a.Detail, &a.Asks, &a.OrderID)
	return a, err
}

// openWalletAttemptTx reads the statement's open attempt without locking it:
// a writer that only needs to know whether one is open never waits on the
// attempt billing is being asked for.
func openWalletAttemptTx(ctx context.Context, tx *sql.Tx, statementID string) (WalletAttempt, error) {
	return scanWalletAttempt(tx.QueryRowContext(ctx, `SELECT `+walletAttemptColumns+` FROM payment_intents
		WHERE statement_id = $1 AND wallet_state IN ('requested','taken','mismatch') LIMIT 1`, statementID))
}

// walletHoldTx is THE HOLD: every writer that would change what is owed on a
// statement (a credit note, a recorded payment, an allocation, applied
// credit, a cancel, a void, a re-rate, a refund, an upheld dispute, a state
// imported from the billing system) calls it in its own
// transaction before it writes, and it refuses with WalletHoldRefusal while
// the statement has an open wallet attempt. It takes the statement's row
// lock first, the lock WalletAttemptFor writes an attempt under, so a writer
// and an attempt never pass each other. The booking does not call it: it is
// the attempt's own closing.
func walletHoldTx(ctx context.Context, tx *sql.Tx, statementID string) error {
	if _, err := tx.ExecContext(ctx, `SELECT 1 FROM statements WHERE id = $1 FOR UPDATE`, statementID); err != nil {
		return mapErr(err)
	}
	a, err := openWalletAttemptTx(ctx, tx, statementID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return mapErr(err)
	}
	return walletHeldError{fmt.Errorf("%w: %s", ErrConflict, WalletHoldRefusal(a.Amount, a.Currency))}
}

// WalletAttemptFor returns the statement's open wallet attempt, or writes
// one and COMMITS it before the caller asks billing for anything: the
// statement, the exact amount (the whole open amount; amount when given,
// which must equal it), the currency and the state requested, under the
// request id that is the attempt's id. created says it was written now.
//
// An open requested or taken attempt is returned as it is (the heal reads
// it; it never asks anew). An open mismatch is refused: a sovereign-admin
// resolves it. Every rule the booking would judge is judged here, before the
// money is asked for: the statement's customer, state and currency, the
// Organization's legacy credit, the whole open amount, and the booking's own
// statementPaymentTx and invariant in a dry run rolled back to a savepoint.
// Every refusal ends walletAskedNothing. A second open attempt is refused by
// the partial unique index, not by this code.
func (s *Store) WalletAttemptFor(ctx context.Context, statementID string, amount Decimal, actor, orderID string) (WalletAttempt, bool, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return WalletAttempt{}, false, err
	}
	defer func() { _ = tx.Rollback() }()
	l, err := lockStatement(ctx, tx, statementID)
	if err != nil {
		return WalletAttempt{}, false, err
	}
	open, err := openWalletAttemptTx(ctx, tx, statementID)
	switch {
	case err == nil:
		if open.State == AttemptMismatch {
			return open, false, fmt.Errorf("%w: billing's answer disagreed with the wallet collection of %s %s under request %s (%s); a sovereign-admin resolves it, so nothing is asked or booked", ErrConflict, open.Amount, open.Currency, open.ID, open.Detail)
		}
		if strings.TrimSpace(string(amount)) != "" && ratOf(amount).Cmp(ratOf(open.Amount)) != 0 {
			return open, false, fmt.Errorf("%w: %s", ErrConflict, WalletHoldRefusal(open.Amount, open.Currency))
		}
		return open, false, nil
	case !errors.Is(err, sql.ErrNoRows):
		return WalletAttempt{}, false, mapErr(err)
	}
	// The order is decided before an attempt exists (no order: no attempt);
	// an attempt never carries a blank one.
	if strings.TrimSpace(orderID) == "" {
		return WalletAttempt{}, false, fmt.Errorf("%w: the wallet attempt names no billing order%s", ErrInvalid, walletAskedNothing)
	}
	openAmt := new(big.Rat).Sub(ratOf(l.total), ratOf(l.paid))
	if strings.TrimSpace(string(amount)) == "" {
		amount = decOf(openAmt)
	}
	amt := ratOf(amount)
	if amt.Sign() <= 0 {
		return WalletAttempt{}, false, fmt.Errorf("%w: a payment amount must be above zero%s", ErrInvalid, walletAskedNothing)
	}
	if l.customerID == "" {
		return WalletAttempt{}, false, fmt.Errorf("%w: statement %s has no customer%s", ErrInvalid, statementID, walletAskedNothing)
	}
	if cur := effectiveStatus(l, time.Now().UTC()); !LegalStatementTransition(cur, StatusPaid) {
		return WalletAttempt{}, false, fmt.Errorf("%w%s", refuseTransition(cur, StatusPaid), walletAskedNothing)
	}
	if l.status != StatusIssued && l.status != StatusSent {
		return WalletAttempt{}, false, fmt.Errorf("%w: a %s invoice cannot be settled%s", ErrConflict, l.status, walletAskedNothing)
	}
	if !WalletCurrencyMatches(l.currency) {
		return WalletAttempt{}, false, fmt.Errorf("%w: %s%s", ErrConflict, WalletCurrencyRefusal(l.currency), walletAskedNothing)
	}
	inBilling, err := s.walletInBillingTx(ctx, tx, l.customerID)
	if err != nil {
		return WalletAttempt{}, false, err
	}
	if inBilling {
		b, err := accountBalance(ctx, tx, l.customerID)
		if err != nil {
			return WalletAttempt{}, false, err
		}
		if ratOf(b.AvailableCredit).Sign() != 0 {
			return WalletAttempt{}, false, fmt.Errorf("%w: %s%s", ErrWalletOwnedByCommerce, WalletLegacyCreditRefusal(b.AvailableCredit, l.currency), walletAskedNothing)
		}
	}
	if amt.Cmp(openAmt) != 0 {
		var number string
		if err := tx.QueryRowContext(ctx, `SELECT COALESCE(invoice_number, '') FROM statements WHERE id = $1`, statementID).Scan(&number); err != nil {
			return WalletAttempt{}, false, mapErr(err)
		}
		if number == "" {
			number = statementID
		}
		return WalletAttempt{}, false, fmt.Errorf("%w: the wallet settles invoice %s whole: its open amount is %s %s, not %s%s",
			ErrConflict, number, decOf(openAmt), l.currency, amount, walletAskedNothing)
	}
	if _, err := tx.ExecContext(ctx, `SAVEPOINT wallet_dry`); err != nil {
		return WalletAttempt{}, false, mapErr(err)
	}
	dry := PaymentInput{Amount: decOf(amt), PaidAt: time.Now().UTC(), Method: PaymentMethodGateway, Reference: "wallet-precondition:" + statementID,
		Status: PaymentReceived, Gateway: GatewayWallet, Actor: "gateway:" + GatewayWallet}
	if _, err := s.statementPaymentTx(ctx, tx, statementID, l, dry, amt); err != nil {
		return WalletAttempt{}, false, fmt.Errorf("%w%s", err, walletAskedNothing)
	}
	breach, err := walletInvariantTx(ctx, tx)
	if err != nil {
		return WalletAttempt{}, false, err
	}
	if breach != nil {
		return WalletAttempt{}, false, fmt.Errorf("%w%s", breach.err(), walletAskedNothing)
	}
	if _, err := tx.ExecContext(ctx, `ROLLBACK TO SAVEPOINT wallet_dry`); err != nil {
		return WalletAttempt{}, false, mapErr(err)
	}
	a, err := scanWalletAttempt(tx.QueryRowContext(ctx, `INSERT INTO payment_intents
		(customer_id, purpose, statement_id, amount, currency, gateway, status, requested_by, wallet_state, wallet_order)
		VALUES ($1, 'collection', $2, $3, $4, $5, 'requested', $6, 'requested', $7)
		RETURNING `+walletAttemptColumns, l.customerID, statementID, decOf(amt), strings.ToUpper(strings.TrimSpace(l.currency)), GatewayWallet, actor, strings.TrimSpace(orderID)))
	if err != nil {
		return WalletAttempt{}, false, walletAttemptErr(err, decOf(amt), l.currency)
	}
	// the dry run passed the credit writer: the commit reads the invariant
	if err := s.commitTx(ctx, tx); err != nil {
		return WalletAttempt{}, false, walletAttemptErr(err, decOf(amt), l.currency)
	}
	return a, true, nil
}

// walletAttemptErr turns the partial unique index's refusal of a second open
// attempt into the hold's sentence.
func walletAttemptErr(err error, amount Decimal, currency string) error {
	if isUniqueViolation(err) {
		return fmt.Errorf("%w: %s", ErrConflict, WalletHoldRefusal(amount, currency))
	}
	return mapErr(err)
}

// OpenWalletAttempt reads the statement's open attempt, if one is open. The
// engine asks it before it looks an order up: an open attempt is asked again
// as written, and only a statement without one has its order decided.
func (s *Store) OpenWalletAttempt(ctx context.Context, statementID string) (WalletAttempt, bool, error) {
	a, err := scanWalletAttempt(s.db.QueryRowContext(ctx, `SELECT `+walletAttemptColumns+` FROM payment_intents
		WHERE statement_id = $1 AND wallet_state IN ('requested','taken','mismatch') LIMIT 1`, statementID))
	if errors.Is(err, sql.ErrNoRows) {
		return WalletAttempt{}, false, nil
	}
	if err != nil {
		return WalletAttempt{}, false, mapErr(err)
	}
	return a, true, nil
}

// GetWalletAttempt reads one wallet attempt by its id.
func (s *Store) GetWalletAttempt(ctx context.Context, id string) (WalletAttempt, error) {
	a, err := scanWalletAttempt(s.db.QueryRowContext(ctx, `SELECT `+walletAttemptColumns+` FROM payment_intents WHERE id = $1 AND wallet_state IS NOT NULL`, id))
	return a, mapErr(err)
}

// AskWallet asks billing for a requested attempt and records its answer
// BEFORE anything is booked. It holds the attempt's row lock from the
// request until the answer is committed, so one attempt is asked by one
// caller at a time; it never holds the statement's lock, so a writer refused
// by the hold meanwhile never waits on billing. An attempt in another state
// is returned as it is and billing is not asked. ask's error is billing's
// error or timeout: the attempt stays requested and the next call asks again
// with the same request id and amount.
func (s *Store) AskWallet(ctx context.Context, attemptID, actor string, ask func(WalletAttempt) (WalletAnswer, error)) (WalletAttempt, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return WalletAttempt{}, err
	}
	defer func() { _ = tx.Rollback() }()
	a, err := scanWalletAttempt(tx.QueryRowContext(ctx, `SELECT `+walletAttemptColumns+` FROM payment_intents WHERE id = $1 AND wallet_state IS NOT NULL FOR UPDATE`, attemptID))
	if err != nil {
		return WalletAttempt{}, mapErr(err)
	}
	if a.State != AttemptRequested {
		return a, nil
	}
	// the count is COMMITTED before billing is asked: a crash or a lost
	// answer never leaves an ask uncounted. The row lock is taken again and
	// the count read back: a caller that finds another count than its own
	// leaves the ask to the caller that wrote it.
	if err := tx.Rollback(); err != nil {
		return a, mapErr(err)
	}
	var asks int
	if err := s.db.QueryRowContext(ctx, `UPDATE payment_intents SET wallet_asks = wallet_asks + 1, updated_at = now()
		WHERE id = $1 AND wallet_state = 'requested' RETURNING wallet_asks`, attemptID).Scan(&asks); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return s.GetWalletAttempt(ctx, attemptID)
		}
		return a, mapErr(err)
	}
	tx, err = s.db.BeginTx(ctx, nil)
	if err != nil {
		return a, err
	}
	defer func() { _ = tx.Rollback() }()
	a, err = scanWalletAttempt(tx.QueryRowContext(ctx, `SELECT `+walletAttemptColumns+` FROM payment_intents WHERE id = $1 AND wallet_state IS NOT NULL FOR UPDATE`, attemptID))
	if err != nil {
		return WalletAttempt{}, mapErr(err)
	}
	if a.State != AttemptRequested || a.Asks != asks {
		return a, nil
	}
	ans, err := ask(a)
	if err != nil {
		ans = WalletAnswer{Outcome: AnswerError, Detail: err.Error()}
	}
	a, err = recordWalletAnswerTx(ctx, tx, a, actor, ans)
	if err != nil {
		return a, err
	}
	return a, tx.Commit()
}

// RecordWalletAnswer records an answer billing gave for an open requested or
// taken attempt (a late answer is recorded the same way): what it records is
// recordWalletAnswerTx's.
func (s *Store) RecordWalletAnswer(ctx context.Context, attemptID, actor string, ans WalletAnswer) (WalletAttempt, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return WalletAttempt{}, err
	}
	defer func() { _ = tx.Rollback() }()
	a, err := scanWalletAttempt(tx.QueryRowContext(ctx, `SELECT `+walletAttemptColumns+` FROM payment_intents WHERE id = $1 AND wallet_state IS NOT NULL FOR UPDATE`, attemptID))
	if err != nil {
		return WalletAttempt{}, mapErr(err)
	}
	if a.State != AttemptRequested && a.State != AttemptTaken {
		return a, fmt.Errorf("%w: the wallet attempt %s is %s; billing's answer is recorded only on an attempt that is asked or taken", ErrConflict, a.ID, a.State)
	}
	a, err = recordWalletAnswerTx(ctx, tx, a, actor, ans)
	if err != nil {
		return a, err
	}
	return a, tx.Commit()
}

// recordWalletAnswerTx records billing's answer on the attempt:
//   - an error or timeout changes nothing (the trail says statement.hook.error);
//   - declined closes a requested attempt (declined; the hold ends) and
//     contradicts a taken one (mismatch);
//   - settled, first or duplicate, makes a requested attempt taken with
//     billing's ledger row, and leaves a taken one taken, ONLY when it agrees
//     with the attempt: the wallet's gateway, a ledger row, the row recorded
//     when one was, the amount asked when the answer carries one, and a row
//     no wallet payment carries yet (a manual payment's reference does not
//     count). Any disagreement books nothing, sets mismatch,
//     keeps the hold and names both sides in the trail.
func recordWalletAnswerTx(ctx context.Context, tx *sql.Tx, a WalletAttempt, actor string, ans WalletAnswer) (WalletAttempt, error) {
	details := map[string]any{"statement_id": a.StatementID, "request_id": a.ID, "amount": a.Amount, "currency": a.Currency,
		"gateway": ans.Gateway, "reference": ans.LedgerRow, "duplicate": ans.Duplicate, "detail": ans.Detail}
	details["asks"] = a.Asks
	switch ans.Outcome {
	case AnswerError:
		return a, auditTx(ctx, tx, &a.CustomerID, actor, "statement.hook.error", details)
	case AnswerSettled:
		// a settled or duplicate answer without a ledger row proves nothing:
		// it is no answer, and the attempt stays as it is (E1 needs the row)
		if strings.TrimSpace(ans.LedgerRow) == "" {
			details["detail"] = "billing answered settled without the ledger row of its debit; it is recorded as no answer"
			return a, auditTx(ctx, tx, &a.CustomerID, actor, "statement.hook.error", details)
		}
	case AnswerDeclined, AnswerNotLooked:
		if a.State != AttemptRequested {
			return walletMismatchTx(ctx, tx, a, actor, "billing answered declined ("+ans.Detail+")", details)
		}
		// E2: a refusal after billing looked the request id up proves nothing
		// was taken; a refusal before the lookup proves it only on the first
		// ask. On a retry it proves nothing: the hold stays.
		if ans.Outcome == AnswerNotLooked && a.Asks > 1 {
			return walletMismatchTx(ctx, tx, a, actor, fmt.Sprintf("billing was asked %d times and can no longer find the order; whether it took the amount is not known (%s)", a.Asks, ans.Detail), details)
		}
		if _, err := tx.ExecContext(ctx, `UPDATE payment_intents SET status = 'failed', wallet_state = 'declined', detail = $2, updated_at = now() WHERE id = $1`, a.ID, ans.Detail); err != nil {
			return a, mapErr(err)
		}
		a.State, a.Detail = AttemptDeclined, ans.Detail
		return a, auditTx(ctx, tx, &a.CustomerID, actor, "statement.settlement.declined", details)
	default:
		return a, fmt.Errorf("%w: billing's answer %q is not settled, declined or an error", ErrInvalid, ans.Outcome)
	}
	row := strings.TrimSpace(ans.LedgerRow)
	answered := "billing answered " + row
	if strings.TrimSpace(string(ans.Amount)) != "" {
		answered += " for " + string(ans.Amount)
	}
	switch {
	case !strings.EqualFold(strings.TrimSpace(ans.Gateway), GatewayWallet):
		return walletMismatchTx(ctx, tx, a, actor, fmt.Sprintf("billing answered settled from the gateway %s", ans.Gateway), details)
	case strings.TrimSpace(string(ans.Amount)) != "" && ratOf(ans.Amount).Cmp(ratOf(a.Amount)) != 0:
		return walletMismatchTx(ctx, tx, a, actor, answered, details)
	case a.LedgerRow != "" && a.LedgerRow != row:
		return walletMismatchTx(ctx, tx, a, actor, answered+" (recorded "+a.LedgerRow+")", details)
	}
	// only a WALLET payment under the row means it is already booked; a
	// manual payment's reference is free text in its own name space.
	dupID, err := paymentUnderRowTx(ctx, tx, a.CustomerID, row)
	switch {
	case err != nil:
		return a, err
	case dupID != 0:
		return walletMismatchTx(ctx, tx, a, actor, fmt.Sprintf("%s, already booked as payment %d", answered, dupID), details)
	}
	if a.State == AttemptTaken {
		return a, nil
	}
	if _, err := tx.ExecContext(ctx, `UPDATE payment_intents SET status = 'pending', wallet_state = 'taken', wallet_ledger_row = $2, reference = $2, detail = $3, updated_at = now() WHERE id = $1`, a.ID, row, ans.Detail); err != nil {
		return a, mapErr(err)
	}
	a.State, a.LedgerRow, a.Detail = AttemptTaken, row, ans.Detail
	return a, nil
}

// walletMismatchTx sets the attempt to mismatch: nothing is booked, the hold
// stays, and the trail names both sides for a sovereign-admin.
func walletMismatchTx(ctx context.Context, tx *sql.Tx, a WalletAttempt, actor, answered string, details map[string]any) (WalletAttempt, error) {
	detail := fmt.Sprintf("%s; the engine asked %s %s under %s", answered, a.Amount, a.Currency, a.ID)
	if _, err := tx.ExecContext(ctx, `UPDATE payment_intents SET status = 'pending', wallet_state = 'mismatch', detail = $2, updated_at = now() WHERE id = $1`, a.ID, detail); err != nil {
		return a, mapErr(err)
	}
	a.State, a.Detail = AttemptMismatch, detail
	details["detail"] = detail
	details["recorded_reference"] = a.LedgerRow
	return a, auditTx(ctx, tx, &a.CustomerID, actor, "statement.settlement.mismatch", details)
}

// BookWalletAttempt books a taken attempt: ONE payment with the gateway
// wallet, the method gateway, EXACTLY the attempt's amount and EXACTLY its
// recorded ledger row as the reference, allocated to the statement, its
// ledger credit, the attempt closed (booked) and the trail entry
// statement.settlement.booked naming the trigger and its actor, all in ONE
// transaction. It never reads the statement's open amount to decide what to
// book: the hold kept it equal to the attempt's. A booked attempt is
// answered with its payment and nothing is written; an attempt in any other
// state is refused. When the booking fails after it began (the database),
// nothing of it stays, the attempt stays taken and held, the trail says
// statement.settlement.error, and the next call books it.
//
// THE LOCKS: the statement's row (lockStatement) first, then the attempt's;
// a second booking waits on the first and then finds the attempt booked.
func (s *Store) BookWalletAttempt(ctx context.Context, attemptID, trigger, triggeredBy, actor string) (WalletBooked, error) {
	if trigger != WalletTriggerIssue && trigger != WalletTriggerIntent {
		return WalletBooked{}, fmt.Errorf("%w: a wallet payment is booked by the issue or by an intent", ErrInvalid)
	}
	if strings.TrimSpace(triggeredBy) == "" {
		triggeredBy = actor
	}
	first, err := s.GetWalletAttempt(ctx, attemptID)
	if err != nil {
		return WalletBooked{}, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return WalletBooked{}, err
	}
	defer func() { _ = tx.Rollback() }()
	l, err := lockStatement(ctx, tx, first.StatementID)
	if err != nil {
		return WalletBooked{}, err
	}
	a, err := scanWalletAttempt(tx.QueryRowContext(ctx, `SELECT `+walletAttemptColumns+` FROM payment_intents WHERE id = $1 FOR UPDATE`, attemptID))
	if err != nil {
		return WalletBooked{}, mapErr(err)
	}
	if walletLockHeld != nil {
		walletLockHeld(a.StatementID)
	}
	switch a.State {
	case AttemptTaken:
	case AttemptBooked:
		_ = tx.Rollback()
		p, err := s.GetPayment(ctx, OperatorScope, a.PaymentID)
		if err != nil {
			return WalletBooked{}, err
		}
		st, err := s.GetStatement(ctx, OperatorScope, a.StatementID)
		return WalletBooked{Statement: st, Payment: p, Detail: fmt.Sprintf("the wallet attempt %s is already booked as payment %d", a.ID, a.PaymentID)}, err
	default:
		return WalletBooked{}, fmt.Errorf("%w: the wallet attempt %s is %s; only an attempt billing has taken is booked", ErrConflict, a.ID, a.State)
	}
	paymentID, err := s.bookWalletAttemptTx(ctx, tx, l, a, trigger, triggeredBy, actor)
	if err == nil {
		err = s.commitTx(ctx, tx)
	}
	if err != nil {
		_ = tx.Rollback()
		_ = s.Audit(ctx, &a.CustomerID, triggeredBy, "statement.settlement.error", map[string]any{
			"gateway": GatewayWallet, "trigger": trigger, "statement_id": a.StatementID, "request_id": a.ID,
			"amount": a.Amount, "reference": a.LedgerRow, "detail": err.Error(),
		})
		return WalletBooked{}, err
	}
	p, err := s.GetPayment(ctx, OperatorScope, paymentID)
	if err != nil {
		return WalletBooked{}, err
	}
	st, err := s.GetStatement(ctx, OperatorScope, a.StatementID)
	return WalletBooked{Statement: st, Payment: p, Booked: true}, err
}

// bookWalletAttemptTx writes the booking inside BookWalletAttempt's
// transaction; the attempt is closed in that same transaction.
func (s *Store) bookWalletAttemptTx(ctx context.Context, tx *sql.Tx, l lockedStatement, a WalletAttempt, trigger, triggeredBy, actor string) (int64, error) {
	amt := ratOf(a.Amount)
	pay := PaymentInput{Amount: decOf(amt), PaidAt: time.Now().UTC(), Method: PaymentMethodGateway, Reference: a.LedgerRow,
		Status: PaymentReceived, Gateway: GatewayWallet, Actor: actor}
	paymentID, err := s.statementPaymentTx(ctx, tx, a.StatementID, l, pay, amt)
	if err != nil {
		return 0, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE payments SET intent_id = $2 WHERE id = $1`, paymentID, a.ID); err != nil {
		return 0, mapErr(err)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE payment_intents SET status = 'settled', wallet_state = 'booked', payment_id = $2, updated_at = now() WHERE id = $1`, a.ID, paymentID); err != nil {
		return 0, mapErr(err)
	}
	after, err := lockStatement(ctx, tx, a.StatementID)
	if err != nil {
		return 0, err
	}
	var number string
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(invoice_number, '') FROM statements WHERE id = $1`, a.StatementID).Scan(&number); err != nil {
		return 0, mapErr(err)
	}
	return paymentID, auditTx(ctx, tx, &a.CustomerID, triggeredBy, "statement.settlement.booked", map[string]any{
		"gateway": GatewayWallet, "trigger": trigger, "intent_id": a.ID, "request_id": a.ID, "triggered_by": triggeredBy, "recorded_by": actor,
		"statement_id": a.StatementID, "invoice_number": number, "payment_id": paymentID, "amount": decOf(amt), "reference": a.LedgerRow,
		"paid_total": after.paid, "balance": Statement{Total: after.total, Paid: after.paid}.OutstandingAt(), "status": after.status,
	})
}

// isUniqueViolation says whether err is PostgreSQL's unique_violation.
func isUniqueViolation(err error) bool {
	var pqErr *pq.Error
	return errors.As(err, &pqErr) && pqErr.Code.Name() == "unique_violation"
}

// auditTx is Audit inside a transaction: the entry commits with the change
// it records, or neither does.
func auditTx(ctx context.Context, tx *sql.Tx, customerID *string, actor, action string, details any) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO audit_log (customer_id, actor, action, details) VALUES ($1, $2, $3, $4)`, nullStr(customerID), actor, action, jsonOrEmpty(details))
	return mapErr(err)
}
