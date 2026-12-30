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

func creditRows(t *testing.T, st *store.Store, q string, args ...any) int {
	t.Helper()
	var n int
	if err := st.DB().QueryRow(q, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// For an Organization whose wallet is in billing the engine never holds
// money: every writer of account credit goes through postAccountCreditTx,
// which refuses what would leave credit and writes nothing. A credit note up
// to the open amount settles the invoice and is accepted; one above it, the
// cancel of a part-paid invoice and an SLA credit on a paid invoice would
// leave credit and are refused; refunding engine money or allocating an old
// top-up is refused as well. Applying credit from before the switch to an
// open statement only lowers it, and is allowed.
func TestIntegrationWalletAccountCreditIsRefusedWhereItIsWritten(t *testing.T) {
	st := testdb.Open(t)
	ctx := context.Background()
	acme := walletOrganization(t, st, "acme")
	beta := walletOrganization(t, st, "beta")
	day := time.Date(2026, 8, 20, 0, 0, 0, 0, time.UTC)

	// Before the switch: an invoice of acme part-paid by transfer, and a
	// top-up of beta left unallocated.
	part := draft(t, st, acme.ID, "2026-07-01", "10.000000")
	if _, _, err := st.IssueStatementOnce(ctx, part.ID); err != nil {
		t.Fatal(err)
	}
	_, transfer, err := st.RecordStatementPayment(ctx, part.ID, store.PaymentInput{Amount: "3", PaidAt: day, Reference: "TRF-PART", Actor: "ops@example"})
	if err != nil {
		t.Fatal(err)
	}
	top, err := st.RecordCustomerPayment(ctx, store.CustomerPaymentInput{CustomerID: beta.ID, Payment: store.PaymentInput{Amount: "5", PaidAt: day, Reference: "TOP-OLD", Actor: "ops@example"}})
	if err != nil {
		t.Fatal(err)
	}
	st.SetWalletOwnedByCommerce(true)

	d := draft(t, st, acme.ID, "2026-08-01", "10.000000")
	if _, _, err := st.IssueStatementOnce(ctx, d.ID); err != nil {
		t.Fatal(err)
	}
	noteOn := func(id, amount string) error {
		_, err := st.CreateCreditNote(ctx, id, store.CreditNoteInput{Reason: "goodwill", Amount: store.Decimal(amount), Kind: store.CreditNotePartial, Actor: "ops@example"})
		return err
	}
	note := func(amount string) error { return noteOn(d.ID, amount) }
	// 3 of the part-paid invoice's 10 are paid: a note of 8 is within what
	// may be credited but above the 7 open, so it would leave credit.
	refusedForTheWallet(t, "a credit note above the open amount", noteOn(part.ID, "8"))
	if n := creditRows(t, st, `SELECT count(*) FROM credit_notes`); n != 0 {
		t.Fatalf("credit notes = %d; the refused note was written", n)
	}
	if err := note("4"); err != nil {
		t.Fatalf("a credit note below the open amount = %v, want accepted", err)
	}
	if err := note("6"); err != nil {
		t.Fatalf("a credit note of the whole open amount = %v, want accepted", err)
	}
	if got, err := st.GetStatement(ctx, store.OperatorScope, d.ID); err != nil || store.CompareDecimal(got.Balance, "0") != 0 {
		t.Fatalf("statement = %+v, %v; want nothing open after notes of its whole amount", got, err)
	}

	_, _, err = st.CancelStatementBy(ctx, part.ID, "wrong period", "ops@example")
	refusedForTheWallet(t, "the cancel of a part-paid invoice", err)
	if got, err := st.GetStatement(ctx, store.OperatorScope, part.ID); err != nil || got.Status != store.StatusIssued {
		t.Fatalf("statement = %+v, %v; want still issued after the refused cancel", got, err)
	}

	c, err := st.CreateContract(ctx, store.ContractInput{CustomerID: acme.ID, Name: strp("ACME 2026"), StartsOn: strp("2026-01-01"), TermMonths: intp(12),
		Currency: strp("OMR"), Status: strp(store.ContractActive)})
	if err != nil {
		t.Fatal(err)
	}
	_, err = st.IssueSLACredit(ctx, c.ID, store.SLACreditInput{StatementID: part.ID, Pct: "80", Availability: "99.2", Actor: "ops@example"})
	refusedForTheWallet(t, "an SLA credit of 8 on an invoice with 7 open", err)
	trail, err := st.ListAudit(ctx, store.OperatorScope, acme.ID, 50)
	if err != nil {
		t.Fatal(err)
	}
	recorded := false
	for _, e := range trail {
		if e.Action == "contract.sla_credit.refused" && strings.Contains(string(e.Details), part.ID) && strings.Contains(string(e.Details), store.WalletOwnedByCommerceMessage) {
			recorded = true
		}
	}
	if !recorded {
		t.Fatalf("trail = %+v; want the refused SLA credit recorded with the statement and the sentence", trail)
	}
	if n := creditRows(t, st, `SELECT count(*) FROM credit_notes`); n != 2 {
		t.Fatalf("credit notes = %d, want the two accepted ones only", n)
	}
	if b, err := st.GetAccountBalance(ctx, store.OperatorScope, acme.ID); err != nil || store.CompareDecimal(b.AvailableCredit, "0") != 0 {
		t.Fatalf("balance = %+v, %v; want available_credit 0", b, err)
	}

	_, err = st.RefundPayment(ctx, transfer.ID, "goodwill", "ops@example")
	refusedForTheWallet(t, "the refund of a transfer of a wallet Organization", err)

	bd := draft(t, st, beta.ID, "2026-08-01", "2.000000")
	if _, _, err := st.IssueStatementOnce(ctx, bd.ID); err != nil {
		t.Fatal(err)
	}
	_, err = st.AllocatePayment(ctx, top.ID, []store.AllocationInput{{StatementID: bd.ID, Amount: "2"}}, false, "ops@example")
	refusedForTheWallet(t, "allocating an old top-up", err)
	if n := creditRows(t, st, `SELECT count(*) FROM invoice_allocations WHERE payment_id = $1`, top.ID); n != 0 {
		t.Fatalf("allocations of the old top-up = %d; a refused allocation was written", n)
	}
	// Applying the credit from before the switch to an open statement only
	// lowers it: allowed, so a sovereign-admin can bring it to zero.
	if _, err = st.ApplyCredit(ctx, beta.ID, []string{bd.ID}, "ops@example"); err != nil {
		t.Fatalf("applying the old credit to an open statement = %v, want allowed", err)
	}
	if b, err := st.GetAccountBalance(ctx, store.OperatorScope, beta.ID); err != nil || store.CompareDecimal(b.AvailableCredit, "3") != 0 {
		t.Fatalf("balance = %+v, %v; want the 5 of credit lowered to 3", b, err)
	}
	if got, err := st.GetStatement(ctx, store.OperatorScope, bd.ID); err != nil || got.Status != store.StatusPaid {
		t.Fatalf("statement = %+v, %v; want paid from the old credit", got, err)
	}
}

// The one precondition both callers ask BEFORE billing is asked to debit the
// wallet: each rule the booking holds refuses here, writes nothing, and says
// that nothing was requested from billing; the whole open amount of an
// issued OMR statement with no credit from before the switch passes.
func TestIntegrationWalletAttemptRefusesBeforeTheDebit(t *testing.T) {
	st := testdb.Open(t)
	ctx := context.Background()
	acme := walletOrganization(t, st, "acme")
	beta := walletOrganization(t, st, "beta")
	if _, err := st.RecordCustomerPayment(ctx, store.CustomerPaymentInput{CustomerID: beta.ID, Payment: store.PaymentInput{Amount: "5",
		PaidAt: time.Date(2026, 8, 20, 0, 0, 0, 0, time.UTC), Reference: "TOP-OLD", Actor: "ops@example"}}); err != nil {
		t.Fatal(err)
	}
	st.SetWalletOwnedByCommerce(true)
	start := time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC)
	usd, err := st.WriteDraftStatement(ctx, store.StatementDraft{CustomerID: acme.ID, PeriodStart: start, PeriodEnd: start.AddDate(0, 1, -1),
		Currency: "USD", Subtotal: "10", TaxRate: "0", Tax: "0", Total: "10"})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.IssueStatementOnce(ctx, usd.ID); err != nil {
		t.Fatal(err)
	}
	open := draft(t, st, acme.ID, "2026-09-01", "10.000000")
	unissued := draft(t, st, acme.ID, "2026-10-01", "10.000000")
	if _, _, err := st.IssueStatementOnce(ctx, open.ID); err != nil {
		t.Fatal(err)
	}
	old := draft(t, st, beta.ID, "2026-09-01", "10.000000")
	if _, _, err := st.IssueStatementOnce(ctx, old.ID); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name, statement string
		amount          store.Decimal
		is              error
		says            string
	}{
		{"no amount", open.ID, "0", store.ErrInvalid, "above zero"},
		{"no such statement", "00000000-0000-0000-0000-000000000000", "10", store.ErrNotFound, ""},
		{"a draft", unissued.ID, "10", store.ErrConflict, "draft"},
		{"another currency", usd.ID, "10", store.ErrConflict, "the wallet holds OMR; this invoice is in USD"},
		{"a part of the open amount", open.ID, "4", store.ErrConflict, "its open amount is 10"},
		{"credit from before the switch", old.ID, "10", store.ErrWalletOwnedByCommerce, "OMR of credit in the engine from before its wallet moved to billing: apply it to its statements first"},
	} {
		_, _, err := st.WalletAttemptFor(ctx, c.statement, c.amount, "ops@example", "ord-acme")
		if !errors.Is(err, c.is) || !strings.Contains(err.Error(), c.says) {
			t.Errorf("%s = %v, want %v saying %q", c.name, err, c.is, c.says)
		}
		if c.statement != "00000000-0000-0000-0000-000000000000" && (err == nil || !strings.Contains(err.Error(), "nothing was requested from billing")) {
			t.Errorf("%s = %v, want it to say nothing was requested from billing", c.name, err)
		}
	}
	if a, _, err := st.WalletAttemptFor(ctx, open.ID, "10.000000", "ops@example", "ord-acme"); err != nil || a.State != store.AttemptRequested {
		t.Fatalf("the whole open amount = %v, want it to pass", err)
	}
	if n := creditRows(t, st, `SELECT count(*) FROM payments WHERE customer_id = $1`, acme.ID); n != 0 {
		t.Fatalf("payments = %d; the precondition wrote one", n)
	}
	if got, err := st.GetStatement(ctx, store.OperatorScope, open.ID); err != nil || got.Status != store.StatusIssued {
		t.Fatalf("statement = %+v, %v; want still issued after the precondition", got, err)
	}
}

// Engine credit from before the switch can only go DOWN: a transaction that
// leaves it above what it held before is refused at commit, also when the
// Organization held credit before (the read of the invariant is moved up by
// the test hook, the way a writer nobody thought of would raise it).
func TestIntegrationWalletLegacyCreditNeverRises(t *testing.T) {
	st := testdb.Open(t)
	ctx := context.Background()
	beta := walletOrganization(t, st, "beta")
	if _, err := st.RecordCustomerPayment(ctx, store.CustomerPaymentInput{CustomerID: beta.ID, Payment: store.PaymentInput{Amount: "5",
		PaidAt: time.Date(2026, 8, 20, 0, 0, 0, 0, time.UTC), Reference: "TOP-OLD", Actor: "ops@example"}}); err != nil {
		t.Fatal(err)
	}
	st.SetWalletOwnedByCommerce(true)
	bd := draft(t, st, beta.ID, "2026-08-01", "2.000000")
	if _, _, err := st.IssueStatementOnce(ctx, bd.ID); err != nil {
		t.Fatal(err)
	}
	defer store.SetWalletInvariantRead(func(ctx context.Context, tx *sql.Tx, customerID string) {
		if _, err := tx.ExecContext(ctx, `UPDATE payments SET amount = amount + 10 WHERE customer_id = $1`, customerID); err != nil {
			t.Error(err)
		}
	})()
	_, err := st.ApplyCredit(ctx, beta.ID, []string{bd.ID}, "ops@example")
	if !errors.Is(err, store.ErrWalletOwnedByCommerce) || !strings.Contains(err.Error(), store.WalletCreditInvariant) {
		t.Fatalf("a write that raises the old credit = %v, want the invariant refusal", err)
	}
	if b, err := st.GetAccountBalance(ctx, store.OperatorScope, beta.ID); err != nil || store.CompareDecimal(b.AvailableCredit, "5") != 0 {
		t.Fatalf("balance = %+v, %v; want the 5 of credit untouched", b, err)
	}
	if got, err := st.GetStatement(ctx, store.OperatorScope, bd.ID); err != nil || got.Status != store.StatusIssued {
		t.Fatalf("statement = %+v, %v; want still issued", got, err)
	}
}
