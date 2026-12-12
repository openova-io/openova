package api

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/openova-io/openova/products/chargeback/internal/config"
	"github.com/openova-io/openova/products/chargeback/internal/store"
	"github.com/openova-io/openova/products/chargeback/internal/testdb"
)

// mismatchOn issues a statement and brings its wallet attempt to mismatch the
// way the engine does: billing was asked once already (the count committed
// before the ask) and the second ask is refused before billing looked the
// request up, so whether it took the amount is not known.
func mismatchOn(t *testing.T, env walletEnv, statementID string) string {
	t.Helper()
	ctx := context.Background()
	a, _, err := env.st.WalletAttemptFor(ctx, statementID, "", "ops@example", "ord-acme")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := env.st.DB().Exec(`UPDATE payment_intents SET wallet_asks = 1 WHERE id = $1`, a.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := env.st.AskWallet(ctx, a.ID, "gateway:wallet", func(store.WalletAttempt) (store.WalletAnswer, error) {
		return store.WalletAnswer{Outcome: store.AnswerNotLooked, Gateway: "wallet"}, nil
	}); err != nil {
		t.Fatal(err)
	}
	if id, state, _ := lastWalletAttempt(t, env, statementID); id != a.ID || state != store.AttemptMismatch {
		t.Fatalf("the attempt %s is %s; want %s in mismatch", id, state, a.ID)
	}
	return a.ID
}

func issuedDraft(t *testing.T, env walletEnv, customerID, period, total string) store.Statement {
	t.Helper()
	d := draftFor(t, env.st, customerID, period, total)
	if _, _, err := env.st.IssueStatementOnce(context.Background(), d.ID); err != nil {
		t.Fatal(err)
	}
	return d
}

// The one sovereign-admin way out of a mismatch, at the route: book under the
// ledger row the sovereign-admin read in billing (refused when that row is
// already a wallet payment, and without a reason; a manual payment whose
// reference is the same text does not refuse it), and release, which books
// nothing and ends the hold. Every refusal writes nothing; only an attempt in
// mismatch accepts either.
func TestIntegrationWalletResolveMismatch(t *testing.T) {
	env := setupWalletAPI(t, config.WalletCommerce, testdb.Open(t))
	op := operatorSession()
	ctx := context.Background()
	c := walletOrg(t, env.st, "acme", "acme")

	// led-1 is a wallet payment: the July statement paid from the wallet.
	first := draftFor(t, env.st, c.ID, "2026-07-01", "2.000000")
	mustJSONDo(t, env.h, op, "POST", "/api/v1/statements/"+first.ID+"/issue", map[string]any{"notify": false}, 200)
	// B-9 is a payment recorded by hand on the August statement before its
	// attempt was written.
	d := issuedDraft(t, env, c.ID, "2026-08-01", "5.000000")
	env.st.SetWalletOwnedByCommerce(false)
	if _, _, err := env.st.RecordStatementPayment(ctx, d.ID, store.PaymentInput{Amount: "1", PaidAt: time.Now().UTC(), Method: store.PaymentMethodGateway,
		Reference: "B-9", Status: store.PaymentReceived, Gateway: "stripe", Actor: "ops@example"}); err != nil {
		t.Fatal(err)
	}
	env.st.SetWalletOwnedByCommerce(true)
	id := mismatchOn(t, env, d.ID)
	path := "/api/v1/statements/" + d.ID + "/wallet-attempt/resolve"

	for _, r := range []struct {
		name string
		body map[string]any
		code int
		says string
	}{
		{"a row already a wallet payment", map[string]any{"outcome": "book", "ledger_row": "led-1", "reason": "billing shows led-1"}, 409, "already booked as the wallet payment"},
		{"no reason", map[string]any{"outcome": "book", "ledger_row": "led-7"}, 400, "needs a reason"},
		{"book without a row", map[string]any{"outcome": "book", "reason": "billing took it"}, 400, "needs the ledger row"},
		{"release with a row", map[string]any{"outcome": "release", "ledger_row": "led-7", "reason": "billing took nothing"}, 400, "takes no ledger row"},
		{"another outcome", map[string]any{"outcome": "refund", "reason": "x"}, 400, "book or release"},
	} {
		got := mustJSONDo(t, env.h, op, "POST", path, r.body, r.code)
		if msg, _ := got["error"].(string); !strings.Contains(msg, r.says) {
			t.Errorf("%s: error = %q; want it to say %q", r.name, msg, r.says)
		}
		if pays := customerPayments(t, env.h, c.ID); len(pays) != 2 {
			t.Errorf("%s: payments = %+v; want led-1 and B-9 only", r.name, pays)
		}
		if _, state, _ := lastWalletAttempt(t, env, d.ID); state != store.AttemptMismatch {
			t.Errorf("%s: the attempt is %s; want it still in mismatch", r.name, state)
		}
	}

	// book under B-9, the text of the manual payment's reference: a manual
	// reference is no ledger row, so the row is booked beside it: the
	// attempt's amount, ONE wallet payment under the row, the statement paid,
	// the trail naming who, why and the request id.
	mustJSONDo(t, env.h, op, "POST", path, map[string]any{"outcome": "book", "ledger_row": "B-9", "reason": "billing's ledger holds B-9 for the request"}, 200)
	if aid, state, row := lastWalletAttempt(t, env, d.ID); aid != id || state != store.AttemptBooked || row != "B-9" {
		t.Fatalf("after book the attempt %s is %s under %q; want %s booked under B-9", aid, state, row, id)
	}
	var wallet, manual []map[string]any
	for _, p := range customerPayments(t, env.h, c.ID) {
		switch {
		case p["reference"] == "B-9" && p["gateway"] == "wallet":
			wallet = append(wallet, p)
		case p["reference"] == "B-9":
			manual = append(manual, p)
		}
	}
	if len(wallet) != 1 || num(wallet[0]["amount"]) != 4 || len(manual) != 1 || num(manual[0]["amount"]) != 1 {
		t.Fatalf("payments under B-9: wallet %+v, other %+v; want one wallet payment of 4 beside the manual payment of 1", wallet, manual)
	}
	if s, err := env.st.GetStatement(ctx, store.OperatorScope, d.ID); err != nil || s.Status != store.StatusPaid {
		t.Fatalf("after book the statement = %+v, %v; want paid", s, err)
	}
	if tr := auditDetail(t, env.st, c.ID, "statement.settlement.resolved"); tr == nil || tr["reason"] != "billing's ledger holds B-9 for the request" || tr["request_id"] != id || tr["reference"] != "B-9" || tr["outcome"] != "book" {
		t.Fatalf("resolved trail = %+v", tr)
	}
	if got := mustJSONDo(t, env.h, op, "POST", path, map[string]any{"outcome": "release", "reason": "again"}, 409); !strings.Contains(got["error"].(string), "no wallet attempt in mismatch") {
		t.Fatalf("a booked attempt resolved again = %+v; want 409", got)
	}

	// release: nothing booked, the attempt released, the hold ended.
	r := issuedDraft(t, env, c.ID, "2026-09-01", "3.000000")
	rid := mismatchOn(t, env, r.ID)
	rpath := "/api/v1/statements/" + r.ID + "/wallet-attempt/resolve"
	mustJSONDo(t, env.h, op, "POST", rpath, map[string]any{"outcome": "release", "reason": "billing's ledger holds nothing under the request"}, 200)
	if aid, state, _ := lastWalletAttempt(t, env, r.ID); aid != rid || state != store.AttemptReleased {
		t.Fatalf("after release the attempt %s is %s; want %s released", aid, state, rid)
	}
	var under int
	if err := env.st.DB().QueryRow(`SELECT count(*) FROM payments WHERE intent_id::text = $1`, rid).Scan(&under); err != nil || under != 0 {
		t.Fatalf("payments under the released attempt = %d, %v; want none", under, err)
	}
	if _, err := env.st.CreateCreditNote(ctx, r.ID, store.CreditNoteInput{Reason: "the hold has ended", Amount: "1.000000", Kind: store.CreditNotePartial, Actor: opEmail}); err != nil {
		t.Fatalf("after release a credit note is refused: %v; want the hold ended", err)
	}
	if tr := auditDetail(t, env.st, c.ID, "statement.settlement.released"); tr == nil || tr["reason"] != "billing's ledger holds nothing under the request" || tr["request_id"] != rid {
		t.Fatalf("released trail = %+v", tr)
	}
	if got := mustJSONDo(t, env.h, op, "POST", rpath, map[string]any{"outcome": "release", "reason": "again"}, 409); !strings.Contains(got["error"].(string), "no wallet attempt in mismatch") {
		t.Fatalf("a released attempt resolved again = %+v; want 409", got)
	}
}
