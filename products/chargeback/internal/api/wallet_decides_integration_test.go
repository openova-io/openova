package api

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/openova-io/openova/products/chargeback/internal/config"
	"github.com/openova-io/openova/products/chargeback/internal/settle"
	"github.com/openova-io/openova/products/chargeback/internal/store"
	"github.com/openova-io/openova/products/chargeback/internal/testdb"
)

// noLedgerRowWallet answers the way billing's wallet debit does, settled,
// but without the ledger row of its debit.
type noLedgerRowWallet struct{ recGateway }

func (g *noLedgerRowWallet) RequestSettlement(_ context.Context, _ settle.Request) (settle.Result, error) {
	return settle.Result{Outcome: settle.Settled, Gateway: settle.GatewayWallet}, nil
}

// The booking function alone decides what a settled answer books. Billing's
// answer without the ledger row of its debit is NO answer: nothing is booked
// on the issue route, the trail says statement.hook.error in the store's own
// words, the attempt stays requested and holds the statement, and an intent
// asks again under the same attempt (asks 2), still booking nothing.
func TestIntegrationWalletSettledWithoutAReferenceBooksNothing(t *testing.T) {
	env := setupWalletAPI(t, config.WalletCommerce, testdb.Open(t))
	env.reg.Register(settle.GatewayStripe, &noLedgerRowWallet{})
	ctx := context.Background()
	c := walletOrg(t, env.st, "acme", "acme")
	d := draftFor(t, env.st, c.ID, "2026-08-01", "5.000000")
	if got := issueAt(t, env, d.ID); got["status"] != store.StatusIssued {
		t.Fatalf("statement = %+v, want issued", got)
	}
	he := auditDetail(t, env.st, c.ID, "statement.hook.error")
	if he == nil || fmt.Sprint(he["detail"]) != "billing answered settled without the ledger row of its debit; it is recorded as no answer" {
		t.Fatalf("hook error audit = %+v", he)
	}
	if nb := auditDetail(t, env.st, c.ID, "statement.settlement.mismatch"); nb != nil {
		t.Fatalf("mismatch audit = %+v; a settled answer without a ledger row is no answer, not a mismatch", nb)
	}
	a, open, err := env.st.OpenWalletAttempt(ctx, d.ID)
	if err != nil || !open || a.State != store.AttemptRequested || a.Asks != 1 || a.LedgerRow != "" {
		t.Fatalf("attempt = %+v open=%v, %v; want requested, asked once, no ledger row", a, open, err)
	}

	rec := do(t, env.h, operatorSession(), "POST", "/api/v1/customers/"+c.ID+"/payment-intents", fmt.Sprintf(`{"purpose":"collection","statement_id":%q}`, d.ID))
	if rec.Code >= 300 {
		t.Fatalf("intent = %d %s, want the open attempt returned as it is", rec.Code, rec.Body.String())
	}
	again, open, err := env.st.OpenWalletAttempt(ctx, d.ID)
	if err != nil || !open || again.ID != a.ID || again.State != store.AttemptRequested || again.Asks != 2 {
		t.Fatalf("attempt after the intent = %+v open=%v, %v; want the same attempt, requested, asked twice", again, open, err)
	}
	intents, err := env.st.ListPaymentIntents(ctx, store.OperatorScope, c.ID)
	if err != nil || len(intents) != 1 || intents[0].ID != a.ID || intents[0].Status != store.IntentRequested {
		t.Fatalf("intents = %+v, %v; want one, still requested: the attempt of the issue", intents, err)
	}
	if pays := customerPayments(t, env.h, c.ID); len(pays) != 0 {
		t.Fatalf("payments = %+v; want none", pays)
	}
}

// The wallet holds OMR: an invoice in another currency is refused by the
// booking's precondition on issue and on the intent route, each with the same
// sentence and before billing is asked for anything.
func TestIntegrationWalletRefusesAnotherCurrencyBeforeAskingBilling(t *testing.T) {
	env := setupWalletAPI(t, config.WalletCommerce, testdb.Open(t))
	ctx := context.Background()
	c := walletOrg(t, env.st, "acme", "acme")
	start := time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC)
	d, err := env.st.WriteDraftStatement(ctx, store.StatementDraft{CustomerID: c.ID, PeriodStart: start, PeriodEnd: start.AddDate(0, 1, -1),
		Currency: "USD", Subtotal: "10", TaxRate: "0", Tax: "0", Total: "10"})
	if err != nil {
		t.Fatal(err)
	}
	const sentence = "the wallet holds OMR; this invoice is in USD"
	if got := issueAt(t, env, d.ID); got["status"] != store.StatusIssued {
		t.Fatalf("statement = %+v, want issued", got)
	}
	if dec := auditDetail(t, env.st, c.ID, "statement.settlement.refused"); dec == nil || !strings.Contains(fmt.Sprint(dec["reason"]), sentence) {
		t.Fatalf("refused audit = %+v, want the currency sentence", dec)
	}
	if _, debits := env.port.state(); len(debits) != 0 {
		t.Fatalf("debits = %v; billing was asked for a USD invoice", debits)
	}
	rec := do(t, env.h, operatorSession(), "POST", "/api/v1/customers/"+c.ID+"/payment-intents", fmt.Sprintf(`{"purpose":"collection","statement_id":%q}`, d.ID))
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), sentence) {
		t.Fatalf("intent = %d %s, want 409 with the currency sentence", rec.Code, rec.Body.String())
	}
	if intents, err := env.st.ListPaymentIntents(ctx, store.OperatorScope, c.ID); err != nil || len(intents) != 0 {
		t.Fatalf("intents = %+v, %v; a refused intent was written", intents, err)
	}
	if _, debits := env.port.state(); len(debits) != 0 || len(customerPayments(t, env.h, c.ID)) != 0 {
		t.Fatalf("debits = %v; billing was asked or a payment booked", debits)
	}
}

// The counter-case of the review: an Organization held engine credit before
// its wallet moved to billing. Issuing its invoice asks billing for nothing,
// the invoice stays issued and the trail says why; a collection intent is
// refused the same way. The sovereign-admin applies the old credit to the
// invoice; the wallet then collects what is left, and only the whole of it.
func TestIntegrationWalletLegacyCreditIsDrainedBeforeTheWalletCollects(t *testing.T) {
	env := setupWalletAPI(t, config.WalletCommerce, testdb.Open(t))
	ctx := context.Background()
	c := walletOrg(t, env.st, "acme", "acme")
	env.st.SetWalletOwnedByCommerce(false)
	if _, err := env.st.RecordCustomerPayment(ctx, store.CustomerPaymentInput{CustomerID: c.ID, Payment: store.PaymentInput{Amount: "3",
		PaidAt: time.Date(2026, 7, 20, 0, 0, 0, 0, time.UTC), Reference: "TOP-OLD", Actor: "ops@example"}}); err != nil {
		t.Fatal(err)
	}
	env.st.SetWalletOwnedByCommerce(true)
	d := draftFor(t, env.st, c.ID, "2026-08-01", "10.000000")
	const sentence = "credit in the engine from before its wallet moved to billing: apply it to its statements first"
	if got := issueAt(t, env, d.ID); got["status"] != store.StatusIssued {
		t.Fatalf("statement = %+v, want issued", got)
	}
	if ref := auditDetail(t, env.st, c.ID, "statement.settlement.refused"); ref == nil || !strings.Contains(fmt.Sprint(ref["reason"]), "this Organization still holds 3") ||
		!strings.Contains(fmt.Sprint(ref["reason"]), sentence) {
		t.Fatalf("refused audit = %+v, want the sentence of the old credit", ref)
	}
	rec := do(t, env.h, operatorSession(), "POST", "/api/v1/customers/"+c.ID+"/payment-intents", fmt.Sprintf(`{"purpose":"collection","statement_id":%q}`, d.ID))
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), sentence) {
		t.Fatalf("intent = %d %s, want 409 with the sentence", rec.Code, rec.Body.String())
	}
	if _, debits := env.port.state(); len(debits) != 0 {
		t.Fatalf("debits = %v; billing was asked while old credit was held", debits)
	}

	mustJSONDo(t, env.h, operatorSession(), "POST", "/api/v1/customers/"+c.ID+"/account/apply-credit", map[string]any{"statement_ids": []string{d.ID}}, http.StatusOK)
	if b, err := env.st.GetAccountBalance(ctx, store.OperatorScope, c.ID); err != nil || store.CompareDecimal(b.AvailableCredit, "0") != 0 {
		t.Fatalf("balance = %+v, %v; want the old credit at zero", b, err)
	}
	rec = do(t, env.h, operatorSession(), "POST", "/api/v1/customers/"+c.ID+"/payment-intents", fmt.Sprintf(`{"purpose":"collection","statement_id":%q,"amount":"3"}`, d.ID))
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "its open amount is 7") {
		t.Fatalf("part intent = %d %s, want 409: the wallet takes only the whole open amount", rec.Code, rec.Body.String())
	}
	if _, debits := env.port.state(); len(debits) != 0 {
		t.Fatalf("debits = %v; billing was asked for a part", debits)
	}
	if got := issueAt(t, env, d.ID); got["status"] != store.StatusPaid {
		t.Fatalf("statement = %+v, want paid from the wallet", got)
	}
	if _, debits := env.port.state(); len(debits) != 1 || debits[0] != -7_000_000 {
		t.Fatalf("debits = %v; want one of the 7 left", debits)
	}
}

// After billing answers settled, the booking can fail only for a technical
// reason, and that heals: the booking's own transaction fails (a database
// error injected into its trail entry), the money is taken and nothing is
// booked; the attempt keeps what billing took (taken), so the re-issue books
// it without asking billing again: exactly one payment, no second debit. The
// trail shows both.
func TestIntegrationWalletFailedBookingHealsOnTheNextCall(t *testing.T) {
	env := setupWalletAPI(t, config.WalletCommerce, testdb.Open(t))
	c := walletOrg(t, env.st, "acme", "acme")
	db := env.st.DB()
	drop := func() {
		_, _ = db.Exec(`DROP TRIGGER IF EXISTS heal_once_fail ON audit_log`)
		_, _ = db.Exec(`DROP FUNCTION IF EXISTS heal_once_fail()`)
		_, _ = db.Exec(`DROP SEQUENCE IF EXISTS heal_once`)
	}
	drop()
	t.Cleanup(drop)
	for _, q := range []string{
		`CREATE SEQUENCE heal_once`,
		`CREATE FUNCTION heal_once_fail() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN
		   IF NEW.action = 'statement.settlement.booked' AND nextval('heal_once') = 1 THEN RAISE EXCEPTION 'injected database error'; END IF;
		   RETURN NEW; END $$`,
		`CREATE TRIGGER heal_once_fail BEFORE INSERT ON audit_log FOR EACH ROW EXECUTE FUNCTION heal_once_fail()`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	d := draftFor(t, env.st, c.ID, "2026-08-01", "4.000000")
	if got := issueAt(t, env, d.ID); got["status"] != store.StatusIssued {
		t.Fatalf("statement = %+v, want issued: the booking failed", got)
	}
	if e := auditDetail(t, env.st, c.ID, "statement.settlement.error"); e == nil || !strings.Contains(fmt.Sprint(e), "injected database error") {
		t.Fatalf("error audit = %+v, want the failed booking", e)
	}
	if _, debits := env.port.state(); len(debits) != 1 || len(customerPayments(t, env.h, c.ID)) != 0 {
		t.Fatalf("debits = %v; want the one debit and no payment", debits)
	}
	if got := issueAt(t, env, d.ID); got["status"] != store.StatusPaid {
		t.Fatalf("statement = %+v, want paid by the healing booking", got)
	}
	if _, debits := env.port.state(); len(debits) != 1 || debits[0] != -4_000_000 {
		t.Fatalf("debits = %v; the retry asked billing for a second debit", debits)
	}
	if pays := customerPayments(t, env.h, c.ID); len(pays) != 1 {
		t.Fatalf("payments = %+v; want exactly one", pays)
	}
	if auditDetail(t, env.st, c.ID, "statement.settlement.booked") == nil || auditDetail(t, env.st, c.ID, "statement.settlement.error") == nil {
		t.Fatal("the trail does not show both the failed booking and the later one")
	}
}
