package api

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/openova-io/openova/products/chargeback/internal/commercial"
	"github.com/openova-io/openova/products/chargeback/internal/store"
)

// TestIntegrationIssueRefusedWhileWaiting: while the engine waits for the
// committed offer, the API refuses to issue a statement with the outcome's
// sentence (409), and the statement stays a draft.
func TestIntegrationIssueRefusedWhileWaiting(t *testing.T) {
	h, st, _, _ := setupInvoicingAPI(t)
	ctx := context.Background()
	corp, err := st.CreateCustomer(ctx, store.CustomerInput{Slug: "corp", Name: "Corporate", AdminEmail: "ap@corp.example",
		Kind: "organization", OrgSlug: "corp", PORef: "PO-1201",
		Commercial: store.Commercial{Charging: store.ChargingBilled, PaymentModel: store.PaymentModelPostpaid, PaymentMethod: store.PaymentMethodTransfer}})
	if err != nil {
		t.Fatal(err)
	}
	d := draftFor(t, st, corp.ID, "2026-01-01", "100.000000")
	if waits, err := st.NoteOfferNotImported(ctx, "the cluster holds no committed offer"); err != nil || !waits {
		t.Fatalf("NoteOfferNotImported = %v, %v; want the engine waiting", waits, err)
	}
	rec := do(t, h, operatorSession(), "POST", "/api/v1/statements/"+d.ID+"/issue", `{"notify":false}`)
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "not imported: the cluster holds no committed offer") {
		t.Fatalf("issue while the engine waits = %d %s; want 409 with the outcome's sentence", rec.Code, rec.Body.String())
	}
	var issued int
	if err := st.DB().QueryRowContext(ctx, `SELECT count(*) FROM statements WHERE status <> 'draft'`).Scan(&issued); err != nil || issued != 0 {
		t.Fatalf("statements past draft = %d, %v; want 0", issued, err)
	}
}

// TestIntegrationPaymentBookedWholeWhileWaiting: while the engine waits for
// the committed offer a customer's money is booked whole. A checkout the
// gateway settles is an intent marked settled, a payment and its account
// entry, and credit on the account; a payment against a statement issued
// before the wait is booked and settles it. No step refuses after an
// earlier step moved money.
func TestIntegrationPaymentBookedWholeWhileWaiting(t *testing.T) {
	env := setupAccountAPI(t)
	ctx := context.Background()
	op := operatorSession()
	c, err := env.st.CreateCustomer(ctx, store.CustomerInput{Slug: "sme", Name: "SME", AdminEmail: "ap@sme.example", ExternalAccountID: "BA-77",
		Commercial: store.Commercial{Charging: store.ChargingBilled, PaymentModel: store.PaymentModelPostpaid, PaymentMethod: store.PaymentMethodGateway, GatewayName: "omantel"}})
	if err != nil {
		t.Fatal(err)
	}
	d := draftFor(t, env.st, c.ID, "2026-01-01", "120.000000")
	mustJSONDo(t, env.h, op, "POST", "/api/v1/statements/"+d.ID+"/issue", map[string]any{"notify": false}, 200)
	if waits, err := env.st.NoteOfferNotImported(ctx, "the cluster holds no committed offer"); err != nil || !waits {
		t.Fatalf("NoteOfferNotImported = %v, %v; want the engine waiting", waits, err)
	}

	chk := mustJSONDo(t, env.h, op, "POST", "/api/v1/customers/"+c.ID+"/payment-intents", map[string]any{"purpose": "checkout", "amount": "50.000000"}, 201)
	if chk["status"] != store.IntentSettled || num(chk["payment_id"]) == 0 {
		t.Fatalf("a checkout while the engine waits = %+v; want settled with its payment", chk)
	}
	acct := mustDo(t, env.h, op, "GET", "/api/v1/customers/"+c.ID+"/account", 200)
	if num(acct["available_credit"]) != 50 {
		t.Fatalf("the settled checkout is not credit on the account: %+v", acct)
	}
	paid := mustJSONDo(t, env.h, op, "POST", "/api/v1/statements/"+d.ID+"/payments", map[string]any{"amount": "120.000000", "paid_at": "2026-01-20", "reference": "TRF-9"}, 200)
	if doc, _ := paid["statement"].(map[string]any); doc["status"] != store.StatusPaid {
		t.Fatalf("a payment of a statement issued before the wait did not settle it: %+v", paid["statement"])
	}

	var payments, entries, settled int
	db := env.st.DB()
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM payments WHERE customer_id = $1`, c.ID).Scan(&payments); err != nil || payments != 2 {
		t.Fatalf("payments = %d, %v; want the checkout's and the statement's", payments, err)
	}
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM account_entries WHERE customer_id = $1 AND kind IN ('payment', 'top_up')`, c.ID).Scan(&entries); err != nil || entries != 2 {
		t.Fatalf("account entries of a payment = %d, %v; want one per payment", entries, err)
	}
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM payment_intents WHERE customer_id = $1 AND status = 'settled' AND payment_id IS NOT NULL`, c.ID).Scan(&settled); err != nil || settled != 1 {
		t.Fatalf("settled intents with their payment = %d, %v; want the checkout", settled, err)
	}
}

// TestIntegrationGatewayConfirmationBookedWholeWhileWaiting: while the engine
// waits for the committed offer, the gateway's own confirmation is booked
// whole on both of its paths. A confirmation of a collection settles the
// statement issued before the wait and marks its intent settled; a
// confirmation of a checkout is a payment, its account entry and credit on
// the account, and its intent settled with the payment. The gateway already
// moved the money, so nothing on either path refuses.
func TestIntegrationGatewayConfirmationBookedWholeWhileWaiting(t *testing.T) {
	env := setupAccountAPI(t)
	ctx := context.Background()
	op := operatorSession()
	c, err := env.st.CreateCustomer(ctx, store.CustomerInput{Slug: "sme-gw", Name: "SME on the gateway", AdminEmail: "ap@smegw.example",
		Commercial: store.Commercial{Charging: store.ChargingBilled, PaymentModel: store.PaymentModelPostpaid, PaymentMethod: store.PaymentMethodGateway, GatewayName: "omantel"}})
	if err != nil {
		t.Fatal(err)
	}
	d := draftFor(t, env.st, c.ID, "2026-01-01", "120.000000")
	mustJSONDo(t, env.h, op, "POST", "/api/v1/statements/"+d.ID+"/issue", map[string]any{"notify": false}, 200)
	col := mustJSONDo(t, env.h, op, "POST", "/api/v1/customers/"+c.ID+"/payment-intents", map[string]any{"purpose": "collection", "statement_id": d.ID}, 201)
	colID, _ := col["id"].(string)
	if col["status"] != store.IntentPending || colID == "" {
		t.Fatalf("collection intent = %+v; want pending at the gateway", col)
	}
	chk, err := env.st.CreatePaymentIntent(ctx, store.PaymentIntent{CustomerID: c.ID, Purpose: store.PurposeCheckout, Amount: "40.000000", Gateway: "omantel", Status: store.IntentPending})
	if err != nil {
		t.Fatal(err)
	}
	if waits, err := env.st.NoteOfferNotImported(ctx, "the cluster holds no committed offer"); err != nil || !waits {
		t.Fatalf("NoteOfferNotImported = %v, %v; want the engine waiting", waits, err)
	}

	// The statement path: the provider books the payment, the intent settles.
	rec := postCallback(t, env.h, "omantel", map[string]any{"intent_id": colID, "amount": "120.000000", "paid_at": "2026-02-01", "reference": "OMT-TXN-W1", "status": "settled"}, callbackSecret)
	if rec.Code != http.StatusOK {
		t.Fatalf("collection confirmation while the engine waits = %d %s; want 200", rec.Code, rec.Body.String())
	}
	if doc := mustDo(t, env.h, op, "GET", "/api/v1/statements/"+d.ID, 200); doc["status"] != store.StatusPaid || num(doc["paid_total"]) != 120 || num(doc["balance"]) != 0 {
		t.Fatalf("statement after the confirmation = %+v; want paid, 120 paid, nothing due", doc)
	}
	if got, err := env.st.GetPaymentIntent(ctx, store.OperatorScope, colID); err != nil || got.Status != store.IntentSettled {
		t.Fatalf("collection intent = %+v, %v; want settled", got, err)
	}

	// The checkout path: a payment, its account entry, the intent settled with it.
	rec = postCallback(t, env.h, "omantel", map[string]any{"intent_id": chk.ID, "amount": "40.000000", "reference": "OMT-TOPUP-W1", "status": "settled"}, callbackSecret)
	if rec.Code != http.StatusOK {
		t.Fatalf("checkout confirmation while the engine waits = %d %s; want 200", rec.Code, rec.Body.String())
	}
	if got, err := env.st.GetPaymentIntent(ctx, store.OperatorScope, chk.ID); err != nil || got.Status != store.IntentSettled || got.PaymentID == 0 {
		t.Fatalf("checkout intent = %+v, %v; want settled with its payment", got, err)
	}

	var payments, entries int
	db := env.st.DB()
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM payments WHERE customer_id = $1`, c.ID).Scan(&payments); err != nil || payments != 2 {
		t.Fatalf("payments = %d, %v; want the collection's and the checkout's", payments, err)
	}
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM account_entries WHERE customer_id = $1 AND kind IN ('payment', 'top_up')`, c.ID).Scan(&entries); err != nil || entries != 2 {
		t.Fatalf("account entries of a payment = %d, %v; want one per payment", entries, err)
	}
	if cust := mustDo(t, env.h, op, "GET", "/api/v1/customers/"+c.ID, 200); num(cust["balance"]) != -40 || num(cust["available_credit"]) != 40 {
		t.Fatalf("customer balance = %v / %v, want -40 / 40", cust["balance"], cust["available_credit"])
	}
}

// TestIntegrationExternalInvoiceStatusAppliedWhileWaiting: while the engine
// waits for the committed offer, the external billing system still marks its
// statements sent, paid or cancelled. The status is that system's to decide, so the
// import is never refused for the wait, and each state writes its own columns: a
// sent statement its sent time, a cancelled one its cancel time and reason, and a
// paid one reported with no amount the day the system says it was paid. The
// store refuses a state outside those three itself, whoever calls it.
func TestIntegrationExternalInvoiceStatusAppliedWhileWaiting(t *testing.T) {
	env := setupAccountAPI(t)
	ctx := context.Background()
	op := operatorSession()
	setProvider(t, env.st, store.ProviderExternal)
	c, err := env.st.CreateCustomer(ctx, store.CustomerInput{Slug: "sme-ext", Name: "SME billed outside", AdminEmail: "ap@smeext.example", ExternalAccountID: "BA-78",
		Commercial: store.Commercial{Charging: store.ChargingBilled, PaymentModel: store.PaymentModelPostpaid, PaymentMethod: store.PaymentMethodGateway, GatewayName: "omantel"}})
	if err != nil {
		t.Fatal(err)
	}
	paid := draftFor(t, env.st, c.ID, "2026-01-01", "80.000000")
	cancelled := draftFor(t, env.st, c.ID, "2026-02-01", "30.000000")
	paidOn := draftFor(t, env.st, c.ID, "2026-03-01", "50.000000")
	for _, d := range []store.Statement{paid, cancelled, paidOn} {
		mustJSONDo(t, env.h, op, "POST", "/api/v1/statements/"+d.ID+"/issue", map[string]any{"notify": false}, 200)
	}
	if _, err := env.deliver.DeliverDue(ctx); err != nil {
		t.Fatal(err)
	}
	refs := map[string]string{}
	for _, e := range env.exporter.Docs() {
		refs[e.ID] = commercial.ExportRef(e)
	}
	if refs[paid.ID] == "" || refs[cancelled.ID] == "" || refs[paidOn.ID] == "" {
		t.Fatalf("the external issue must have exported all three bills: %v", refs)
	}
	if waits, err := env.st.NoteOfferNotImported(ctx, "the cluster holds no committed offer"); err != nil || !waits {
		t.Fatalf("NoteOfferNotImported = %v, %v; want the engine waiting", waits, err)
	}

	stmt := func(id string) store.Statement {
		t.Helper()
		s, err := env.st.GetStatement(ctx, store.OperatorScope, id)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}

	rec := postSignedTo(t, env.h, "/api/v1/commercial/import/invoice-status", map[string]any{"external_ref": refs[paid.ID], "state": "paid", "paid_amount": "80.000000", "reference": "BSS-W1"})
	if rec.Code != http.StatusOK {
		t.Fatalf("paid import while the engine waits = %d %s; want 200", rec.Code, rec.Body.String())
	}
	if doc := mustDo(t, env.h, op, "GET", "/api/v1/statements/"+paid.ID, 200); doc["status"] != store.StatusPaid || num(doc["paid_total"]) != 80 {
		t.Fatalf("statement marked paid outside = %+v", doc)
	}
	if before := stmt(cancelled.ID); before.SentAt != nil {
		t.Fatalf("an issued statement the system has not sent has sent_at %v", before.SentAt)
	}
	rec = postSignedTo(t, env.h, "/api/v1/commercial/import/invoice-status", map[string]any{"external_ref": refs[cancelled.ID], "state": "sent"})
	if rec.Code != http.StatusOK {
		t.Fatalf("sent import while the engine waits = %d %s; want 200", rec.Code, rec.Body.String())
	}
	if doc := mustDo(t, env.h, op, "GET", "/api/v1/statements/"+cancelled.ID, 200); doc["status"] != store.StatusSent {
		t.Fatalf("statement sent outside = %+v", doc)
	}
	sent := stmt(cancelled.ID)
	if sent.SentAt == nil || sent.CancelledAt != nil || sent.CancelReason != "" || sent.PaidAt != nil {
		t.Fatalf("statement sent outside: sent_at %v, cancelled_at %v, cancel reason %q, paid_at %v; want its sent time only", sent.SentAt, sent.CancelledAt, sent.CancelReason, sent.PaidAt)
	}
	rec = postSignedTo(t, env.h, "/api/v1/commercial/import/invoice-status", map[string]any{"external_ref": refs[cancelled.ID], "state": "cancelled"})
	if rec.Code != http.StatusOK {
		t.Fatalf("cancelled import while the engine waits = %d %s; want 200", rec.Code, rec.Body.String())
	}
	if doc := mustDo(t, env.h, op, "GET", "/api/v1/statements/"+cancelled.ID, 200); doc["status"] != store.StatusCancelled {
		t.Fatalf("statement cancelled outside = %+v", doc)
	}
	gone := stmt(cancelled.ID)
	if gone.CancelledAt == nil || gone.CancelReason != "cancelled in the billing system" || gone.SentAt == nil || !gone.SentAt.Equal(*sent.SentAt) || gone.PaidAt != nil {
		t.Fatalf("statement cancelled outside: cancelled_at %v, cancel reason %q, sent_at %v (was %v), paid_at %v", gone.CancelledAt, gone.CancelReason, gone.SentAt, sent.SentAt, gone.PaidAt)
	}

	// The store itself refuses a state outside sent, paid and cancelled, and writes nothing.
	if _, err := env.st.ApplyExternalInvoiceStatus(ctx, store.ExternalInvoiceStatus{Ref: refs[paidOn.ID], Status: "overdue", Actor: "test"}); !errors.Is(err, store.ErrInvalid) {
		t.Fatalf("an unknown state = %v; want the store's refusal as invalid", err)
	}
	if s := stmt(paidOn.ID); s.Status != store.StatusIssued || s.PaidAt != nil {
		t.Fatalf("statement after a refused state = %s, paid_at %v; want it untouched", s.Status, s.PaidAt)
	}

	// Paid with no amount: the system's word and its day.
	rec = postSignedTo(t, env.h, "/api/v1/commercial/import/invoice-status", map[string]any{"external_ref": refs[paidOn.ID], "state": "paid", "paid_at": "2026-03-15"})
	if rec.Code != http.StatusOK {
		t.Fatalf("paid import with no amount while the engine waits = %d %s; want 200", rec.Code, rec.Body.String())
	}
	if s := stmt(paidOn.ID); s.Status != store.StatusPaid || s.PaidAt == nil || s.PaidAt.UTC().Format("2006-01-02") != "2026-03-15" || s.SentAt != nil || s.CancelledAt != nil || s.CancelReason != "" {
		t.Fatalf("statement paid outside with no amount: %s, paid_at %v, sent_at %v, cancelled_at %v, cancel reason %q; want paid on 2026-03-15 and nothing else", s.Status, s.PaidAt, s.SentAt, s.CancelledAt, s.CancelReason)
	}
}
