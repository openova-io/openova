package api

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/openova-io/openova/products/chargeback/internal/config"
	"github.com/openova-io/openova/products/chargeback/internal/store"
	"github.com/openova-io/openova/products/chargeback/internal/testdb"
)

// A collection intent for an Organization whose wallet is in billing takes
// the invoice's whole open amount and nothing finer: 5.0004 against 5.000
// open is refused by the attempt with one sentence, no intent is written and
// billing is asked for nothing.
func TestIntegrationWalletIntentAmountIsAWholeMinorUnit(t *testing.T) {
	env := setupWalletAPI(t, config.WalletCommerce, testdb.Open(t))
	env.port.mu.Lock()
	env.port.balance = 1_000_000
	env.port.mu.Unlock()
	ctx := context.Background()
	c := walletOrg(t, env.st, "acme", "acme")
	d := draftFor(t, env.st, c.ID, "2026-08-01", "5.000000")
	if got := issueAt(t, env, d.ID); got["status"] != store.StatusIssued || auditDetail(t, env.st, c.ID, "statement.settlement.declined") == nil {
		t.Fatalf("statement = %+v, want issued and declined (the wallet holds 1)", got)
	}
	before, err := env.st.ListPaymentIntents(ctx, store.OperatorScope, c.ID)
	if err != nil {
		t.Fatal(err)
	}
	_, debits := env.port.state()
	rec := do(t, env.h, operatorSession(), "POST", "/api/v1/customers/"+c.ID+"/payment-intents",
		fmt.Sprintf(`{"purpose":"collection","statement_id":%q,"amount":"5.0004"}`, d.ID))
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "not 5.0004") || !strings.Contains(rec.Body.String(), "nothing was requested from billing") {
		t.Fatalf("intent = %d %s, want 409: the wallet takes only the whole open amount", rec.Code, rec.Body.String())
	}
	if after, err := env.st.ListPaymentIntents(ctx, store.OperatorScope, c.ID); err != nil || len(after) != len(before) {
		t.Fatalf("intents = %+v, %v; a refused intent was written", after, err)
	}
	if _, now := env.port.state(); len(now) != len(debits) || len(customerPayments(t, env.h, c.ID)) != 0 {
		t.Fatalf("debits = %v; billing was asked or a payment booked", now)
	}
}
