package store_test

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/openova-io/openova/products/chargeback/internal/store"
	"github.com/openova-io/openova/products/chargeback/internal/testdb"
)

func availableCredit(t *testing.T, st *store.Store, customerID string) store.Decimal {
	t.Helper()
	b, err := st.GetAccountBalance(context.Background(), store.OperatorScope, customerID)
	if err != nil {
		t.Fatal(err)
	}
	return b.AvailableCredit
}

func creditWrites(t *testing.T, st *store.Store) int {
	t.Helper()
	return creditRows(t, st, `SELECT (SELECT count(*) FROM payments) + (SELECT count(*) FROM credit_notes)`)
}

// For an Organization whose wallet is in billing an amount finer than one
// minor unit cannot be asked for: a credit note and a transfer of 7.0004
// against 7.000 open are each refused at the door with one sentence and
// write nothing, three times in a row, and the engine holds no credit.
func TestIntegrationWalletAmountIsAWholeMinorUnit(t *testing.T) {
	st := testdb.Open(t)
	ctx := context.Background()
	org := walletOrganization(t, st, "subunit")
	st.SetWalletOwnedByCommerce(true)
	d := draft(t, st, org.ID, "2026-08-01", "7.000000")
	if _, _, err := st.IssueStatementOnce(ctx, d.ID); err != nil {
		t.Fatal(err)
	}
	day := time.Date(2026, 8, 20, 0, 0, 0, 0, time.UTC)
	before := creditWrites(t, st)
	door := func(what string, err error) {
		t.Helper()
		if !errors.Is(err, store.ErrInvalid) || !strings.Contains(err.Error(), store.WalletMinorUnitRefusal()) {
			t.Fatalf("%s = %v; want 400 with %q", what, err, store.WalletMinorUnitRefusal())
		}
		if n := creditWrites(t, st); n != before {
			t.Fatalf("%s wrote %d payment or credit-note rows", what, n-before)
		}
		if got := availableCredit(t, st, org.ID); store.CompareDecimal(got, "0") != 0 {
			t.Fatalf("%s left available credit %s; want 0", what, got)
		}
	}
	for i := 0; i < 3; i++ {
		_, err := st.CreateCreditNote(ctx, d.ID, store.CreditNoteInput{Reason: "goodwill", Amount: "7.0004", Kind: store.CreditNotePartial, Actor: "ops@example"})
		door("a credit note of 7.0004 against 7.000 open", err)
		_, _, err = st.RecordStatementPayment(ctx, d.ID, store.PaymentInput{Amount: "7.0004", PaidAt: day, Reference: "TRF-SUB", Actor: "ops@example"})
		door("a transfer of 7.0004 against 7.000 open", err)
		_, err = st.RecordCustomerPayment(ctx, store.CustomerPaymentInput{CustomerID: org.ID,
			Allocations: []store.AllocationInput{{StatementID: d.ID, Amount: "7.0004"}},
			Payment:     store.PaymentInput{Amount: "7.0004", PaidAt: day, Reference: "TRF-SUB-2", Actor: "ops@example"}})
		door("a recorded payment of 7.0004 against 7.000 open", err)
	}
	if err := st.WholeMinorUnits(ctx, org.ID, "7.0004"); !errors.Is(err, store.ErrInvalid) {
		t.Fatalf("the door for a collection intent of 7.0004 = %v, want ErrInvalid", err)
	}
	// The exact amount passes the door and settles the invoice.
	if _, err := st.CreateCreditNote(ctx, d.ID, store.CreditNoteInput{Reason: "goodwill", Amount: "7.000", Kind: store.CreditNotePartial, Actor: "ops@example"}); err != nil {
		t.Fatalf("a credit note of the exact 7.000 open = %v, want accepted", err)
	}
	if got := availableCredit(t, st, org.ID); store.CompareDecimal(got, "0") != 0 {
		t.Fatalf("available credit %s after the exact note; want 0", got)
	}
	// An external customer is not at the door.
	st.SetWalletOwnedByCommerce(false)
	if err := st.WholeMinorUnits(ctx, org.ID, "7.0004"); err != nil {
		t.Fatalf("the door with the wallet not in billing = %v, want open", err)
	}
}

// No tolerance and no clip: when the open amount itself is finer than the
// minor unit (an invoice part-paid by 3.0004 before the switch has 6.9996
// open), a whole 7.000 exceeds it and is refused, for a transfer by the
// judgement of the one writer, for a transfer and for a credit note alike.
func TestIntegrationWalletCreditIsJudgedExactly(t *testing.T) {
	st := testdb.Open(t)
	ctx := context.Background()
	org := walletOrganization(t, st, "exact")
	day := time.Date(2026, 8, 20, 0, 0, 0, 0, time.UTC)
	d := draft(t, st, org.ID, "2026-07-01", "10.000000")
	if _, _, err := st.IssueStatementOnce(ctx, d.ID); err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.RecordStatementPayment(ctx, d.ID, store.PaymentInput{Amount: "3.0004", PaidAt: day, Reference: "TRF-OLD", Actor: "ops@example"}); err != nil {
		t.Fatal(err)
	}
	st.SetWalletOwnedByCommerce(true)
	before := creditWrites(t, st)
	for i := 0; i < 3; i++ {
		_, _, err := st.RecordStatementPayment(ctx, d.ID, store.PaymentInput{Amount: "7.000", PaidAt: day, Reference: "TRF-OVER", Actor: "ops@example"})
		refusedForTheWallet(t, "a transfer of 7.000 against 6.9996 open", err)
		if !strings.Contains(err.Error(), "which exceeds the 6.999600 it still owes") {
			t.Fatalf("transfer refusal = %v; want the judgement's exact sentence", err)
		}
		_, err = st.CreateCreditNote(ctx, d.ID, store.CreditNoteInput{Reason: "goodwill", Amount: "7.000", Kind: store.CreditNotePartial, Actor: "ops@example"})
		refusedForTheWallet(t, "a credit note of 7.000 against 6.9996 open", err)
		if !strings.Contains(err.Error(), "which exceeds the 6.999600 it still owes") {
			t.Fatalf("note refusal = %v; want the judgement's exact sentence", err)
		}
	}
	if n := creditWrites(t, st); n != before {
		t.Fatalf("the refused writes added %d rows", n-before)
	}
	if got := availableCredit(t, st, org.ID); store.CompareDecimal(got, "0") != 0 {
		t.Fatalf("available credit %s; want 0", got)
	}
	got, err := st.GetStatement(ctx, store.OperatorScope, d.ID)
	if err != nil || store.CompareDecimal(got.Balance, "6.9996") != 0 {
		t.Fatalf("statement = %+v, %v; want 6.9996 still open", got, err)
	}
}

// The invariant is the database's own state: a writer nobody thought of,
// here one that frees 0.0004 of an accepted note's allocation inside the
// note's transaction, leaves available credit above zero, so the commit is
// refused with the invariant's sentence, nothing is written and the
// refusal is in the audit trail.
func TestIntegrationWalletCreditInvariantIsReadAtCommit(t *testing.T) {
	st := testdb.Open(t)
	ctx := context.Background()
	org := walletOrganization(t, st, "invariant")
	st.SetWalletOwnedByCommerce(true)
	d := draft(t, st, org.ID, "2026-08-01", "10.000000")
	if _, _, err := st.IssueStatementOnce(ctx, d.ID); err != nil {
		t.Fatal(err)
	}
	read := 0
	defer store.SetWalletInvariantRead(func(ctx context.Context, tx *sql.Tx, customerID string) {
		read++
		if _, err := tx.ExecContext(ctx, `UPDATE invoice_allocations SET amount = amount - 0.0004 WHERE credit_note_id IS NOT NULL AND statement_id = $1`, d.ID); err != nil {
			t.Error(err)
		}
	})()
	before := creditRows(t, st, `SELECT count(*) FROM credit_notes`)
	_, err := st.CreateCreditNote(ctx, d.ID, store.CreditNoteInput{Reason: "goodwill", Amount: "4", Kind: store.CreditNotePartial, Actor: "ops@example"})
	refusedForTheWallet(t, "a note whose transaction leaves credit", err)
	if !strings.Contains(err.Error(), store.WalletCreditInvariant) || read != 1 {
		t.Fatalf("refusal = %v (invariant read %d times); want the invariant named, read once", err, read)
	}
	if n := creditRows(t, st, `SELECT count(*) FROM credit_notes`); n != before {
		t.Fatalf("credit notes = %d, want %d: the refused transaction was written", n, before)
	}
	if got := availableCredit(t, st, org.ID); store.CompareDecimal(got, "0") != 0 {
		t.Fatalf("available credit %s; want 0", got)
	}
	trail, err := st.ListAudit(ctx, store.OperatorScope, org.ID, 50)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, e := range trail {
		if e.Action == "wallet.credit_invariant.refused" && strings.Contains(string(e.Details), store.WalletCreditInvariant) {
			found = true
		}
	}
	if !found {
		t.Fatalf("trail = %+v; want wallet.credit_invariant.refused with the invariant", trail)
	}
}
