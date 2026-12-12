package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
)

// The two ways a sovereign-admin resolves a wallet attempt in mismatch.
const (
	ResolveBook    = "book"
	ResolveRelease = "release"
)

// WalletResolution is a sovereign-admin's resolution of a mismatch: book the
// attempt's amount under the ledger row billing holds the debit under (E1),
// or release it, nothing booked (E3). Reason is required for both.
type WalletResolution struct {
	Outcome   string
	LedgerRow string
	Reason    string
	Actor     string
}

// paymentUnderRowTx names the WALLET payment that already carries the ledger
// row as its reference: the row is already booked. Only a wallet payment
// counts: a manual payment's reference is a person's free text, never a
// ledger row, and it lives in its own name space (payments_reference_idx
// leaves wallet payments out; payments_wallet_row_idx holds them), so a
// manual payment under the same text never stops the booking.
func paymentUnderRowTx(ctx context.Context, tx *sql.Tx, customerID, row string) (int64, error) {
	var id int64
	err := tx.QueryRowContext(ctx, `SELECT id FROM payments WHERE customer_id = $1 AND reference = $2 AND gateway = 'wallet' ORDER BY id LIMIT 1`, customerID, row).Scan(&id)
	switch {
	case err == nil:
		return id, nil
	case errors.Is(err, sql.ErrNoRows):
		return 0, nil
	}
	return 0, mapErr(err)
}

// ResolveWalletMismatch is the one way out of a mismatch. Only an attempt in
// mismatch accepts it; every other state is refused and nothing is written.
//   - book (E1): the ledger row is recorded on the attempt, which becomes
//     taken, and the attempt's amount is booked under it as ONE wallet
//     payment; a row a wallet payment already carries is refused, and a
//     manual payment whose reference is the same text does not count;
//   - release (E3): the attempt becomes released, nothing is booked and the
//     hold ends.
//
// Billing offers no read of a debit by ledger row or request id, so nothing
// is verified against billing: the sovereign-admin's reason is recorded with
// who resolved it, when, and the attempt's request id, amount and currency.
func (s *Store) ResolveWalletMismatch(ctx context.Context, statementID string, in WalletResolution) (WalletAttempt, WalletBooked, error) {
	in.Outcome, in.LedgerRow, in.Reason = strings.TrimSpace(in.Outcome), strings.TrimSpace(in.LedgerRow), strings.TrimSpace(in.Reason)
	switch {
	case in.Outcome != ResolveBook && in.Outcome != ResolveRelease:
		return WalletAttempt{}, WalletBooked{}, fmt.Errorf("%w: a mismatch is resolved by book or release, not %q", ErrInvalid, in.Outcome)
	case in.Reason == "":
		return WalletAttempt{}, WalletBooked{}, fmt.Errorf("%w: a resolution of a mismatch needs a reason", ErrInvalid)
	case in.Outcome == ResolveBook && in.LedgerRow == "":
		return WalletAttempt{}, WalletBooked{}, fmt.Errorf("%w: book needs the ledger row billing holds the debit under", ErrInvalid)
	case in.Outcome == ResolveRelease && in.LedgerRow != "":
		return WalletAttempt{}, WalletBooked{}, fmt.Errorf("%w: release books nothing, so it takes no ledger row", ErrInvalid)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return WalletAttempt{}, WalletBooked{}, err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := lockStatement(ctx, tx, statementID); err != nil {
		return WalletAttempt{}, WalletBooked{}, err
	}
	a, err := scanWalletAttempt(tx.QueryRowContext(ctx, `SELECT `+walletAttemptColumns+` FROM payment_intents
		WHERE statement_id = $1 AND wallet_state IN ('requested','taken','mismatch') LIMIT 1 FOR UPDATE`, statementID))
	if errors.Is(err, sql.ErrNoRows) {
		return WalletAttempt{}, WalletBooked{}, fmt.Errorf("%w: statement %s has no wallet attempt in mismatch", ErrConflict, statementID)
	}
	if err != nil {
		return WalletAttempt{}, WalletBooked{}, mapErr(err)
	}
	if a.State != AttemptMismatch {
		return a, WalletBooked{}, fmt.Errorf("%w: the wallet attempt %s is %s; only an attempt in mismatch is resolved by a sovereign-admin", ErrConflict, a.ID, a.State)
	}
	details := map[string]any{"statement_id": a.StatementID, "request_id": a.ID, "amount": a.Amount, "currency": a.Currency,
		"outcome": in.Outcome, "reference": in.LedgerRow, "reason": in.Reason, "asks": a.Asks, "mismatch": a.Detail}
	if in.Outcome == ResolveRelease {
		if _, err := tx.ExecContext(ctx, `UPDATE payment_intents SET status = 'failed', wallet_state = 'released', detail = $2, updated_at = now() WHERE id = $1`, a.ID, "released by "+in.Actor+": "+in.Reason); err != nil {
			return a, WalletBooked{}, mapErr(err)
		}
		if err := auditTx(ctx, tx, &a.CustomerID, in.Actor, "statement.settlement.released", details); err != nil {
			return a, WalletBooked{}, err
		}
		a.State = AttemptReleased
		return a, WalletBooked{}, tx.Commit()
	}
	id, err := paymentUnderRowTx(ctx, tx, a.CustomerID, in.LedgerRow)
	switch {
	case err != nil:
		return a, WalletBooked{}, err
	case id != 0:
		return a, WalletBooked{}, fmt.Errorf("%w: the ledger row %s is already booked as the wallet payment %d; nothing was booked", ErrConflict, in.LedgerRow, id)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE payment_intents SET wallet_state = 'taken', wallet_ledger_row = $2, reference = $2, detail = $3, updated_at = now() WHERE id = $1`, a.ID, in.LedgerRow, "booked by "+in.Actor+": "+in.Reason); err != nil {
		return a, WalletBooked{}, mapErr(err)
	}
	if err := auditTx(ctx, tx, &a.CustomerID, in.Actor, "statement.settlement.resolved", details); err != nil {
		return a, WalletBooked{}, err
	}
	if err := tx.Commit(); err != nil {
		return a, WalletBooked{}, mapErr(err)
	}
	// taken is open: the hold stays until the booking below commits, and a
	// booking that fails leaves a taken attempt the next collection books.
	b, err := s.BookWalletAttempt(ctx, a.ID, WalletTriggerIssue, in.Actor, in.Actor)
	if err != nil {
		return a, b, err
	}
	a.State, a.LedgerRow, a.PaymentID = AttemptBooked, in.LedgerRow, b.Payment.ID
	return a, b, nil
}
