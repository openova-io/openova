package store_test

import (
	"context"
	"errors"
	"math/big"
	"strings"
	"testing"
	"time"

	"github.com/openova-io/openova/products/chargeback/internal/store"
	"github.com/openova-io/openova/products/chargeback/internal/testdb"
)

// The wallet attempt (README "The wallet attempt", the state table): the
// engine writes down what it asks billing for before it asks, holds the
// statement while the attempt is open, and books exactly what it wrote down.

// walletStatement is an issued statement of a wallet Organization owing total.
func walletStatement(t *testing.T, total string) (*store.Store, store.Customer, store.Statement) {
	t.Helper()
	st := testdb.Open(t)
	st.SetWalletOwnedByCommerce(true)
	org := walletOrganization(t, st, "acme")
	d := draft(t, st, org.ID, "2026-08-01", total)
	if _, _, err := st.IssueStatementOnce(context.Background(), d.ID); err != nil {
		t.Fatal(err)
	}
	return st, org, d
}

// attemptIn brings a fresh attempt for the whole open amount to state.
func attemptIn(t *testing.T, st *store.Store, statementID, state string) store.WalletAttempt {
	t.Helper()
	ctx := context.Background()
	a, _, err := st.WalletAttemptFor(ctx, statementID, "", "ops@example", "ord-acme")
	if err != nil || a.State != store.AttemptRequested {
		t.Fatalf("WalletAttemptFor = %+v, %v; want a requested attempt", a, err)
	}
	switch state {
	case store.AttemptTaken:
		a, err = st.RecordWalletAnswer(ctx, a.ID, "gateway:wallet", store.WalletAnswer{Outcome: store.AnswerSettled, Gateway: "wallet", LedgerRow: "led-1"})
	case store.AttemptMismatch:
		a, err = st.RecordWalletAnswer(ctx, a.ID, "gateway:wallet", store.WalletAnswer{Outcome: store.AnswerSettled, Gateway: "stripe", LedgerRow: "led-1"})
	}
	if err != nil || a.State != state {
		t.Fatalf("attempt = %+v, %v; want %s", a, err, state)
	}
	return a
}

func sameAmount(t *testing.T, what string, got, want store.Decimal) {
	t.Helper()
	g, ok1 := new(big.Rat).SetString(strings.TrimSpace(string(got)))
	w, ok2 := new(big.Rat).SetString(strings.TrimSpace(string(want)))
	if !ok1 || !ok2 || g.Cmp(w) != 0 {
		t.Fatalf("%s = %q, want %q", what, got, want)
	}
}

// heldBy fails unless err is the hold's 409 naming the open attempt.
func heldBy(t *testing.T, what string, err error, a store.WalletAttempt) {
	t.Helper()
	if !errors.Is(err, store.ErrConflict) || !strings.Contains(err.Error(), store.WalletHoldRefusal(a.Amount, a.Currency)) {
		t.Fatalf("%s = %v; want 409 %q", what, err, store.WalletHoldRefusal(a.Amount, a.Currency))
	}
}

func paymentsOf(t *testing.T, st *store.Store, customerID string) int {
	t.Helper()
	return creditRows(t, st, `SELECT count(*) FROM payments WHERE customer_id = $1`, customerID)
}

// One open attempt per statement: asking again returns the same attempt, a
// different amount is the hold, and the database's unique index refuses a
// second open attempt written past the store.
func TestIntegrationWalletAttemptOneOpen(t *testing.T) {
	st, org, d := walletStatement(t, "4.000000")
	ctx := context.Background()
	a := attemptIn(t, st, d.ID, store.AttemptRequested)
	sameAmount(t, "the attempt's amount", a.Amount, "4")
	again, _, err := st.WalletAttemptFor(ctx, d.ID, "", "ops@example", "ord-acme")
	if err != nil || again.ID != a.ID {
		t.Fatalf("second WalletAttemptFor = %+v, %v; want the open attempt %s", again, err, a.ID)
	}
	_, _, err = st.WalletAttemptFor(ctx, d.ID, "1.000000", "ops@example", "ord-acme")
	heldBy(t, "WalletAttemptFor(another amount)", err, a)
	_, err = st.DB().Exec(`INSERT INTO payment_intents (id, customer_id, purpose, statement_id, amount, currency, gateway, status, requested_by, wallet_state)
		SELECT gen_random_uuid(), customer_id, purpose, statement_id, amount, currency, gateway, status, requested_by, 'requested' FROM payment_intents WHERE id = $1`, a.ID)
	if err == nil || !strings.Contains(err.Error(), "payment_intents_one_open_wallet_attempt") {
		t.Fatalf("a second open attempt = %v; want the unique index payment_intents_one_open_wallet_attempt", err)
	}
	if n := creditRows(t, st, `SELECT count(*) FROM payment_intents WHERE statement_id = $1 AND wallet_state IN ('requested','taken','mismatch')`, d.ID); n != 1 {
		t.Fatalf("open attempts = %d, want 1", n)
	}
	if n := paymentsOf(t, st, org.ID); n != 0 {
		t.Fatalf("payments = %d, want 0", n)
	}
}

// The review's first case: billing took 4 and the booking had not happened;
// a credit note of 1 is refused by the hold, and the booking books 4 under
// the row billing named — never the open amount at the retry.
func TestIntegrationWalletReviewAmountOpenAtTheRetry(t *testing.T) {
	st, org, d := walletStatement(t, "4.000000")
	ctx := context.Background()
	a := attemptIn(t, st, d.ID, store.AttemptTaken)
	_, err := st.CreateCreditNote(ctx, d.ID, store.CreditNoteInput{Reason: "goodwill", Amount: "1.000000", Kind: store.CreditNotePartial, Actor: "ops@example"})
	heldBy(t, "CreateCreditNote while taken", err, a)
	again, _, err := st.WalletAttemptFor(ctx, d.ID, "", "ops@example", "ord-acme")
	if err != nil || again.ID != a.ID || again.State != store.AttemptTaken {
		t.Fatalf("the retry's attempt = %+v, %v; want the taken attempt %s", again, err, a.ID)
	}
	// The open amount changed past every writer (straight in the database):
	// the booking still books what the attempt wrote down, never the open
	// amount it would read at the retry.
	if _, err := st.DB().Exec(`UPDATE statements SET total = total + 1 WHERE id = $1`, d.ID); err != nil {
		t.Fatal(err)
	}
	b, err := st.BookWalletAttempt(ctx, a.ID, store.WalletTriggerIssue, "ops@example", "gateway:wallet")
	if err != nil || !b.Booked {
		t.Fatalf("BookWalletAttempt = %+v, %v", b, err)
	}
	sameAmount(t, "the booked amount", b.Payment.Amount, "4")
	if b.Payment.Reference != "led-1" {
		t.Fatalf("booked under %q, want led-1", b.Payment.Reference)
	}
	sameAmount(t, "the statement's balance", b.Statement.Balance, "1")
	if n := paymentsOf(t, st, org.ID); n != 1 {
		t.Fatalf("payments = %d, want 1", n)
	}
}

// The review's second case: a duplicate answer naming another ledger row
// books nothing; the attempt is mismatch, keeps the hold, and the trail says
// both sides.
func TestIntegrationWalletReviewDuplicateNamingAnotherRow(t *testing.T) {
	st, org, d := walletStatement(t, "4.000000")
	ctx := context.Background()
	a := attemptIn(t, st, d.ID, store.AttemptTaken)
	m, err := st.RecordWalletAnswer(ctx, a.ID, "gateway:wallet", store.WalletAnswer{Outcome: store.AnswerSettled, Gateway: "wallet", LedgerRow: "led-other", Duplicate: true})
	if err != nil || m.State != store.AttemptMismatch {
		t.Fatalf("RecordWalletAnswer(another row) = %+v, %v; want mismatch", m, err)
	}
	if !strings.Contains(m.Detail, "billing answered led-other") || !strings.Contains(m.Detail, "the engine asked") || !strings.Contains(m.Detail, "under "+a.ID) {
		t.Fatalf("the trail %q does not say both sides", m.Detail)
	}
	if _, err := st.BookWalletAttempt(ctx, a.ID, store.WalletTriggerIssue, "ops@example", "gateway:wallet"); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("BookWalletAttempt(mismatch) = %v, want ErrConflict", err)
	}
	_, err = st.CreateCreditNote(ctx, d.ID, store.CreditNoteInput{Reason: "goodwill", Amount: "1.000000", Kind: store.CreditNotePartial, Actor: "ops@example"})
	heldBy(t, "CreateCreditNote while mismatch", err, a)
	if n := paymentsOf(t, st, org.ID); n != 0 {
		t.Fatalf("payments = %d, want 0", n)
	}
	if n := creditRows(t, st, `SELECT count(*) FROM audit_log WHERE action = 'statement.settlement.mismatch'`); n != 1 {
		t.Fatalf("mismatch trail entries = %d, want 1", n)
	}
}

// The review's third case: a writer committing while billing is asked is
// refused by the hold (never blocked behind the call), and the booking then
// books what billing took.
func TestIntegrationWalletReviewWriterDuringTheBillingCall(t *testing.T) {
	writers := map[string]func(ctx context.Context, st *store.Store, id string) error{
		"CreditNote": func(ctx context.Context, st *store.Store, id string) error {
			_, err := st.CreateCreditNote(ctx, id, store.CreditNoteInput{Reason: "goodwill", Amount: "1.000000", Kind: store.CreditNotePartial, Actor: "ops@example"})
			return err
		},
		"Void": func(ctx context.Context, st *store.Store, id string) error {
			_, err := st.CreateCreditNote(ctx, id, store.CreditNoteInput{Reason: "void", Kind: store.CreditNoteFull, Actor: "ops@example"})
			return err
		},
		"Payment": func(ctx context.Context, st *store.Store, id string) error {
			_, _, err := st.RecordStatementPayment(ctx, id, store.PaymentInput{Amount: "1", PaidAt: time.Now(), Method: store.PaymentMethodGateway, Reference: "B-1", Status: store.PaymentReceived, Gateway: "stripe", Actor: "ops@example"})
			return err
		},
		"Cancel": func(ctx context.Context, st *store.Store, id string) error {
			_, _, err := st.CancelStatementBy(ctx, id, "raised in error", "ops@example")
			return err
		},
	}
	for name, write := range writers {
		t.Run(name, func(t *testing.T) {
			st, org, d := walletStatement(t, "4.000000")
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			a := attemptIn(t, st, d.ID, store.AttemptRequested)
			got, err := st.AskWallet(ctx, a.ID, "gateway:wallet", func(asked store.WalletAttempt) (store.WalletAnswer, error) {
				heldBy(t, name+" during the billing call", write(ctx, st, d.ID), asked)
				return store.WalletAnswer{Outcome: store.AnswerSettled, Gateway: "wallet", LedgerRow: "led-1"}, nil
			})
			if err != nil || got.State != store.AttemptTaken {
				t.Fatalf("AskWallet = %+v, %v; want taken", got, err)
			}
			b, err := st.BookWalletAttempt(ctx, a.ID, store.WalletTriggerIssue, "ops@example", "gateway:wallet")
			if err != nil || !b.Booked || b.Payment.Reference != "led-1" {
				t.Fatalf("BookWalletAttempt = %+v, %v; want 4 booked under led-1", b, err)
			}
			sameAmount(t, "the booked amount", b.Payment.Amount, "4")
			if n := paymentsOf(t, st, org.ID); n != 1 {
				t.Fatalf("payments = %d, want 1", n)
			}
		})
	}
}
