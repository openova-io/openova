package store_test

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"testing"

	"github.com/openova-io/openova/products/chargeback/internal/store"
)

// tableDebit is one debit billing holds in its ledger under a request id: the
// row it wrote and the amount it took.
type tableDebit struct {
	row    string
	amount store.Decimal
}

// walletOpen is an attempt that has not ended: the hold must be on.
func walletOpen(state string) bool {
	return state == store.AttemptRequested || state == store.AttemptTaken || state == store.AttemptMismatch
}

func sameDecimal(a, b store.Decimal) bool {
	x, ok1 := new(big.Rat).SetString(strings.TrimSpace(string(a)))
	y, ok2 := new(big.Rat).SetString(strings.TrimSpace(string(b)))
	return ok1 && ok2 && x.Cmp(y) == 0
}

// moneyProblems is the money invariant, read against billing's own ledger:
// for every request id billing holds a debit under, and for every attempt of
// the statement, either what billing took equals what the engine booked
// (both nothing, or one debit and one wallet payment of the same amount under
// the same ledger row), or the attempt is open and the hold is on. Every
// sentence it returns is one way the engine and billing disagree about money.
func moneyProblems(t *testing.T, st *store.Store, statementID string, ledger map[string][]tableDebit) []string {
	t.Helper()
	ctx := context.Background()
	rows, err := st.DB().QueryContext(ctx, `SELECT id::text, wallet_state, amount::text, currency FROM payment_intents
		WHERE statement_id = $1 AND wallet_state IS NOT NULL ORDER BY created_at, id`, statementID)
	if err != nil {
		t.Fatal(err)
	}
	type attempt struct{ id, state, amount, currency string }
	var attempts []attempt
	for rows.Next() {
		var a attempt
		if err := rows.Scan(&a.id, &a.state, &a.amount, &a.currency); err != nil {
			t.Fatal(err)
		}
		attempts = append(attempts, a)
	}
	if err := rows.Close(); err != nil {
		t.Fatal(err)
	}
	var problems []string
	named := map[string]bool{}
	for _, a := range attempts {
		named[a.id] = true
		took := ledger[a.id]
		var booked []tableDebit
		prow, err := st.DB().QueryContext(ctx, `SELECT reference, amount::text FROM payments WHERE intent_id::text = $1 AND gateway = 'wallet' ORDER BY id`, a.id)
		if err != nil {
			t.Fatal(err)
		}
		for prow.Next() {
			var d tableDebit
			if err := prow.Scan(&d.row, &d.amount); err != nil {
				t.Fatal(err)
			}
			booked = append(booked, d)
		}
		if err := prow.Close(); err != nil {
			t.Fatal(err)
		}
		if len(took) == 0 && len(booked) == 0 {
			continue
		}
		if len(took) == 1 && len(booked) == 1 && took[0].row == booked[0].row && took[0].row != "" && sameDecimal(took[0].amount, booked[0].amount) {
			continue
		}
		if walletOpen(a.state) && walletHoldIsOn(ctx, st, statementID, store.Decimal(a.amount), a.currency) {
			continue
		}
		problems = append(problems, fmt.Sprintf("attempt %s is %s: billing took %v under it, the engine booked %v, and the hold is off", a.id, a.state, took, booked))
	}
	for id, took := range ledger {
		if len(took) > 0 && !named[id] {
			problems = append(problems, fmt.Sprintf("billing took %v under %s, which no attempt of the statement names", took, id))
		}
	}
	return problems
}

// walletHoldIsOn asks the store's own writer: a credit note of the smallest
// amount is refused with the hold's sentence naming the open attempt.
func walletHoldIsOn(ctx context.Context, st *store.Store, statementID string, amount store.Decimal, currency string) bool {
	_, err := st.CreateCreditNote(ctx, statementID, store.CreditNoteInput{Reason: "the money invariant's probe", Amount: "0.000001", Kind: store.CreditNotePartial, Actor: "probe@example"})
	return errors.Is(err, store.ErrConflict) && strings.Contains(err.Error(), store.WalletHoldRefusal(amount, currency))
}

// The invariant's own test: it passes on balanced money and on an open,
// held attempt, and fails on a debit nothing booked while the statement is
// free, and on a debit under a request id no attempt names.
func TestIntegrationMoneyInvariantCatches(t *testing.T) {
	ctx := context.Background()
	st, _, d := walletStatement(t, "4.000000")
	a := attemptIn(t, st, d.ID, store.AttemptRequested)
	took := map[string][]tableDebit{a.ID: {{"led-1", a.Amount}}}
	if p := moneyProblems(t, st, d.ID, took); len(p) != 0 {
		t.Fatalf("an open attempt under the hold = %v, want no problem", p)
	}
	if _, err := st.RecordWalletAnswer(ctx, a.ID, "gateway:wallet", store.WalletAnswer{Outcome: store.AnswerDeclined, Gateway: "wallet"}); err != nil {
		t.Fatal(err)
	}
	if p := moneyProblems(t, st, d.ID, map[string][]tableDebit{}); len(p) != 0 {
		t.Fatalf("a declined attempt billing took nothing for = %v, want no problem", p)
	}
	if p := moneyProblems(t, st, d.ID, took); len(p) != 1 || !strings.Contains(p[0], "the hold is off") {
		t.Fatalf("an unbooked debit with a free statement = %v, want the one problem", p)
	}
	stray := map[string][]tableDebit{"00000000-0000-0000-0000-000000000000": {{"led-9", "1"}}}
	if p := moneyProblems(t, st, d.ID, stray); len(p) != 1 || !strings.Contains(p[0], "no attempt of the statement names") {
		t.Fatalf("a debit under an unknown request id = %v, want the one problem", p)
	}
}
