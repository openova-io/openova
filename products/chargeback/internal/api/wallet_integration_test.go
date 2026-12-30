package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/openova-io/openova/products/chargeback/internal/adapter/openova"
	"github.com/openova-io/openova/products/chargeback/internal/collections"
	"github.com/openova-io/openova/products/chargeback/internal/config"
	"github.com/openova-io/openova/products/chargeback/internal/crypto"
	"github.com/openova-io/openova/products/chargeback/internal/metrics"
	"github.com/openova-io/openova/products/chargeback/internal/platform"
	"github.com/openova-io/openova/products/chargeback/internal/settle"
	"github.com/openova-io/openova/products/chargeback/internal/store"
	"github.com/openova-io/openova/products/chargeback/internal/testdb"
)

// walletPort is the billing service's debit port as the wallet debit sees
// it: one order's wallet in micro-OMR, answering the way the port answers
// (200 with the ledger row, the same row again for a repeated request id,
// 409 insufficient-funds, 404 unknown-order).
type walletPort struct {
	mu      sync.Mutex
	order   string
	balance int64
	entries map[string]string
	debits  []int64
	fail    int    // a status every request is answered with, when set
	onDebit func() // runs just before a new debit is taken
}

func (p *walletPort) serve(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method != http.MethodPost || r.URL.Path != "/billing/metering/record" || r.Header.Get("Authorization") != "Bearer wallet-token" {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":"unauthorized"}`))
			return
		}
		var in struct {
			OrderID        string `json:"order_id"`
			AmountMicroOMR int64  `json:"amount_micro_omr"`
			Metadata       struct {
				RequestID string `json:"request_id"`
			} `json:"metadata"`
		}
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		p.mu.Lock()
		defer p.mu.Unlock()
		if p.fail != 0 {
			w.WriteHeader(p.fail)
			_, _ = w.Write([]byte(`{"error":"boom"}`))
			return
		}
		if in.OrderID != p.order {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":"unknown-order"}`))
			return
		}
		if id, ok := p.entries[in.Metadata.RequestID]; ok {
			_, _ = fmt.Fprintf(w, `{"ledger_entry_id":%q,"balance_after_micro_omr":%d,"duplicate":true}`, id, p.balance)
			return
		}
		if p.balance+in.AmountMicroOMR < 0 {
			w.WriteHeader(http.StatusConflict)
			_, _ = fmt.Fprintf(w, `{"error":"insufficient-funds","balance_micro_omr":%d}`, p.balance)
			return
		}
		if p.onDebit != nil {
			p.onDebit()
		}
		p.balance += in.AmountMicroOMR
		id := fmt.Sprintf("led-%d", len(p.entries)+1)
		p.entries[in.Metadata.RequestID] = id
		p.debits = append(p.debits, in.AmountMicroOMR)
		_, _ = fmt.Fprintf(w, `{"ledger_entry_id":%q,"balance_after_micro_omr":%d,"duplicate":false}`, id, p.balance)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func (p *walletPort) state() (int64, []int64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.balance, append([]int64{}, p.debits...)
}

// orderOf answers each Organization's order the way the Organization CR does.
type orderOf map[string]string

func (o orderOf) OrderID(_ context.Context, slug string) (string, error) { return o[slug], nil }

type walletEnv struct {
	h    http.Handler
	st   *store.Store
	port *walletPort
	reg  *settle.Registry
}

// setupWalletAPI wires the API the way cmd/chargeback does for the given
// WALLET_PROVIDER: under commerce the wallet debit registers itself under its
// own name and under stripe, which every billing_mode=real customer carries,
// and the store holds an Organization's payments to the one-store-of-credit
// rule. One store per provider: the rule is the store's switch.
func setupWalletAPI(t *testing.T, provider string, st *store.Store) walletEnv {
	t.Helper()
	port := &walletPort{order: "ord-acme", balance: 50_000_000, entries: map[string]string{}}
	srv := port.serve(t)
	tokenFile := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(tokenFile, []byte("wallet-token\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	keys, _ := crypto.NewKeyringFromBytes(bytes.Repeat([]byte{9}, 32))
	m := metrics.New()
	reg := settle.NewRegistry()
	cfg := config.Config{PublicURL: "https://billing.t99.omani.works", Profile: "operator-central", OperatorEmails: []string{opEmail}, WalletProvider: provider}
	if provider == config.WalletCommerce {
		cfg.BillingHookURL, cfg.BillingHookBearerFile = srv.URL, tokenFile
		wallet := &openova.BillingHook{URL: srv.URL, BearerFile: tokenFile, Orders: orderOf{"acme": "ord-acme"}, Metrics: m}
		wallet.Register(reg)
	}
	st.SetWalletOwnedByCommerce(provider == config.WalletCommerce)
	// A fake platform takes the suspensions, so a suspension at zero is
	// recorded and a booked payment can resume it.
	enf := &collections.Enforcer{Store: st, Platform: &platform.Fake{}}
	h := New(Deps{Store: st, Keys: keys, Mail: &recMail{}, Config: cfg, Metrics: m, Version: "test", Settlement: reg, Enforcer: enf})
	return walletEnv{h: h, st: st, port: port, reg: reg}
}

func walletOrg(t *testing.T, st *store.Store, slug, org string) store.Customer {
	t.Helper()
	c, err := st.CreateCustomer(context.Background(), store.CustomerInput{Slug: slug, Name: "Org " + slug, AdminEmail: "ap@" + slug + ".example", Kind: "organization", OrgSlug: org,
		Commercial: store.Commercial{Charging: store.ChargingBilled, PaymentModel: store.PaymentModelPrepaid, PaymentMethod: store.PaymentMethodGateway, GatewayName: "stripe"}})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func auditDetail(t *testing.T, st *store.Store, customerID, action string) map[string]any {
	t.Helper()
	entries, err := st.ListAudit(context.Background(), store.OperatorScope, customerID, 200)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if e.Action == action {
			out := map[string]any{}
			if err := json.Unmarshal(e.Details, &out); err != nil {
				t.Fatal(err)
			}
			return out
		}
	}
	return nil
}

func customerPayments(t *testing.T, h http.Handler, customerID string) []map[string]any {
	t.Helper()
	out := []map[string]any{}
	for _, p := range mustDo(t, h, operatorSession(), "GET", "/api/v1/customers/"+customerID+"/payments", 200)["payments"].([]any) {
		out = append(out, p.(map[string]any))
	}
	return out
}

// An issued invoice of an Organization on a Sovereign where commerce owns
// the wallet is paid from that wallet at issue: billing debits the whole
// open balance once, the payment is booked against the invoice under the
// ledger row's id, and a second issue debits and books nothing more.
func TestIntegrationWalletSettlesTheIssuedInvoice(t *testing.T) {
	env := setupWalletAPI(t, config.WalletCommerce, testdb.Open(t))
	op := operatorSession()
	c := walletOrg(t, env.st, "acme", "acme")
	d := draftFor(t, env.st, c.ID, "2026-08-01", "12.345000")

	got := mustJSONDo(t, env.h, op, "POST", "/api/v1/statements/"+d.ID+"/issue", map[string]any{"notify": false}, 200)
	if got["status"] != store.StatusPaid || num(got["paid_total"]) != 12.345 || num(got["balance"]) != 0 {
		t.Fatalf("issued statement = %+v, want paid 12.345 with nothing open", got)
	}
	balance, debits := env.port.state()
	if balance != 37_655_000 || len(debits) != 1 || debits[0] != -12_345_000 {
		t.Fatalf("wallet = %d after %v, want 37655000 after one debit of -12345000", balance, debits)
	}
	pays := customerPayments(t, env.h, c.ID)
	if len(pays) != 1 || pays[0]["reference"] != "led-1" || pays[0]["gateway"] != "wallet" || pays[0]["recorded_by"] != "gateway:wallet" || num(pays[0]["amount"]) != 12.345 {
		t.Fatalf("payments = %+v", pays)
	}
	booked := auditDetail(t, env.st, c.ID, "statement.settlement.booked")
	if booked == nil || booked["reference"] != "led-1" || booked["statement_id"] != d.ID || booked["trigger"] != store.WalletTriggerIssue || booked["triggered_by"] != opEmail {
		t.Fatalf("booked audit = %+v", booked)
	}

	// Issued again: a paid statement is final, so the issue is refused and
	// nothing is asked of the wallet again.
	again := mustJSONDo(t, env.h, op, "POST", "/api/v1/statements/"+d.ID+"/issue", map[string]any{"notify": false}, 409)
	if again["error"] != "a paid statement is final; it cannot become issued" {
		t.Fatalf("second issue = %+v", again)
	}
	if _, debits := env.port.state(); len(debits) != 1 {
		t.Fatalf("a re-issue debited again: %v", debits)
	}
	if pays := customerPayments(t, env.h, c.ID); len(pays) != 1 {
		t.Fatalf("a re-issue booked again: %+v", pays)
	}
}

// lastWalletAttempt reads the newest wallet attempt of a statement: its id,
// its state and the ledger row recorded on it.
func lastWalletAttempt(t *testing.T, env walletEnv, statementID string) (id, state, row string) {
	t.Helper()
	if err := env.st.DB().QueryRow(`SELECT id, wallet_state, COALESCE(wallet_ledger_row, '') FROM payment_intents
		WHERE statement_id = $1 AND wallet_state IS NOT NULL ORDER BY created_at DESC LIMIT 1`, statementID).Scan(&id, &state, &row); err != nil {
		t.Fatalf("the wallet attempt of %s: %v", statementID, err)
	}
	return id, state, row
}

// The NOT YET APPLIED window: billing debited the wallet but its answer never
// reached the engine (the call failed on the way back). The attempt stays
// requested and held; the re-issue asks again under the same request id,
// billing answers the same ledger row as a duplicate and the engine books it
// then: once, without a second debit.
func TestIntegrationWalletBooksADebitBillingAlreadyTook(t *testing.T) {
	env := setupWalletAPI(t, config.WalletCommerce, testdb.Open(t))
	c := walletOrg(t, env.st, "acme", "acme")
	d := draftFor(t, env.st, c.ID, "2026-08-01", "4.000000")
	env.port.fail = http.StatusBadGateway
	if got := issueAt(t, env, d.ID); got["status"] != store.StatusIssued {
		t.Fatalf("statement = %+v, want issued while billing's answer is lost", got)
	}
	id, state, _ := lastWalletAttempt(t, env, d.ID)
	if state != store.AttemptRequested {
		t.Fatalf("attempt = %s, want requested: a lost answer keeps the hold", state)
	}
	env.port.mu.Lock()
	env.port.fail = 0
	env.port.entries[id] = "led-earlier"
	env.port.balance = 46_000_000
	env.port.mu.Unlock()

	got := issueAt(t, env, d.ID)
	if got["status"] != store.StatusPaid {
		t.Fatalf("statement = %+v, want paid from the earlier debit", got)
	}
	balance, debits := env.port.state()
	if balance != 46_000_000 || len(debits) != 0 {
		t.Fatalf("wallet = %d after %v: the earlier debit must not be taken twice", balance, debits)
	}
	if pays := customerPayments(t, env.h, c.ID); len(pays) != 1 || pays[0]["reference"] != "led-earlier" || num(pays[0]["amount"]) != 4 {
		t.Fatalf("payments = %+v", pays)
	}
}

// Too little credit: nothing is debited, the invoice stays open with its
// whole balance, and the trail carries the sentence that says why.
func TestIntegrationWalletShortOfCreditLeavesTheInvoiceOpen(t *testing.T) {
	env := setupWalletAPI(t, config.WalletCommerce, testdb.Open(t))
	c := walletOrg(t, env.st, "acme", "acme")
	d := draftFor(t, env.st, c.ID, "2026-08-01", "60.000000")

	got := mustJSONDo(t, env.h, operatorSession(), "POST", "/api/v1/statements/"+d.ID+"/issue", map[string]any{"notify": false}, 200)
	if got["status"] != store.StatusIssued || num(got["balance"]) != 60 {
		t.Fatalf("statement = %+v, want issued with 60 open", got)
	}
	if balance, debits := env.port.state(); balance != 50_000_000 || len(debits) != 0 {
		t.Fatalf("wallet = %d after %v, want untouched", balance, debits)
	}
	if pays := customerPayments(t, env.h, c.ID); len(pays) != 0 {
		t.Fatalf("payments = %+v, want none", pays)
	}
	declined := auditDetail(t, env.st, c.ID, "statement.settlement.declined")
	want := "the wallet holds 50.000000 OMR, less than the open balance of 60.000000 OMR; nothing was debited and the invoice stays open"
	if declined == nil || declined["detail"] != want || declined["gateway"] != "wallet" {
		t.Fatalf("declined audit = %+v, want detail %q", declined, want)
	}
}

// An Organization no order created has no wallet: that is decided locally,
// before an attempt exists, so no attempt is written and billing is asked
// nothing; the invoice stays open and the trail says so (refused).
func TestIntegrationWalletOrganizationWithoutAnOrderStaysOpen(t *testing.T) {
	env := setupWalletAPI(t, config.WalletCommerce, testdb.Open(t))
	c := walletOrg(t, env.st, "bespoke", "bespoke")
	d := draftFor(t, env.st, c.ID, "2026-08-01", "3.000000")

	got := mustJSONDo(t, env.h, operatorSession(), "POST", "/api/v1/statements/"+d.ID+"/issue", map[string]any{"notify": false}, 200)
	if got["status"] != store.StatusIssued {
		t.Fatalf("statement = %+v, want issued", got)
	}
	refused := auditDetail(t, env.st, c.ID, "statement.settlement.refused")
	want := "Organization bespoke was not created by an order, so it has no wallet; the invoice stays open; nothing was asked of billing"
	if refused == nil || !strings.Contains(fmt.Sprint(refused["reason"]), want) {
		t.Fatalf("refused audit = %+v, want reason %q", refused, want)
	}
	if declined := auditDetail(t, env.st, c.ID, "statement.settlement.declined"); declined != nil {
		t.Fatalf("declined audit = %+v; no attempt was written, so nothing was declined", declined)
	}
	if _, open, err := env.st.OpenWalletAttempt(context.Background(), d.ID); err != nil || open {
		t.Fatalf("open attempt = %v, %v; want none", open, err)
	}
	if _, debits := env.port.state(); len(debits) != 0 {
		t.Fatalf("debits = %v, want none", debits)
	}
}

// transferCustomer is an external customer paying by bank transfer: it has no
// order and no wallet in billing.
func transferCustomer(t *testing.T, st *store.Store) store.Customer {
	t.Helper()
	c, err := st.CreateCustomer(context.Background(), store.CustomerInput{Slug: "sme-tr", Name: "SME by transfer", AdminEmail: "ap@smetr.example",
		Commercial: store.Commercial{Charging: store.ChargingBilled, PaymentModel: store.PaymentModelPrepaid, PaymentMethod: store.PaymentMethodTransfer}})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// While commerce owns the wallet an Organization's top-up is the order
// service's: the chargeback API refuses one, by intent and by a recorded
// payment. An external customer has no order, so its top-up lands under
// commerce as it does with the internal wallet; under the internal wallet an
// Organization's top-up lands as it always did. The provider is the engine's
// (the store's switch), so the two engines here are two stores over one
// database.
func TestIntegrationWalletTopUpBelongsToCommerce(t *testing.T) {
	commerce := setupWalletAPI(t, config.WalletCommerce, testdb.Open(t))
	internal := setupWalletAPI(t, config.WalletInternal, testdb.Open(t))
	op := operatorSession()
	org := walletOrg(t, commerce.st, "acme", "acme")
	c := transferCustomer(t, commerce.st)
	cases := []struct {
		name     string
		env      walletEnv
		customer string
		path     string
		body     string
		want     int
	}{
		{"commerce refuses an Organization's checkout intent", commerce, org.ID, "/payment-intents", `{"purpose":"checkout","amount":"5"}`, http.StatusConflict},
		{"commerce refuses an Organization's intent with no invoice", commerce, org.ID, "/payment-intents", `{"amount":"5"}`, http.StatusConflict},
		{"commerce refuses an Organization's checkout intent naming an invoice", commerce, org.ID, "/payment-intents", `{"purpose":"checkout","statement_id":"x","amount":"5"}`, http.StatusConflict},
		{"commerce refuses an Organization's recorded top-up", commerce, org.ID, "/payments", `{"amount":"5","reference":"TOP-1"}`, http.StatusConflict},
		{"commerce refuses an Organization's explicit checkout payment", commerce, org.ID, "/payments", `{"purpose":"checkout","amount":"5","reference":"TOP-2"}`, http.StatusConflict},
		{"internal records the top-up", internal, c.ID, "/payments", `{"amount":"5","reference":"TOP-3"}`, http.StatusCreated},
		{"internal takes a checkout intent", internal, c.ID, "/payment-intents", `{"purpose":"checkout","amount":"5"}`, http.StatusCreated},
		{"internal records an Organization's top-up", internal, org.ID, "/payments", `{"amount":"5","reference":"TOP-5"}`, http.StatusCreated},
		{"commerce records an external customer's top-up", commerce, c.ID, "/payments", `{"amount":"5","reference":"TOP-4"}`, http.StatusCreated},
		{"commerce takes an external customer's checkout intent", commerce, c.ID, "/payment-intents", `{"purpose":"checkout","amount":"5"}`, http.StatusCreated},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := do(t, tc.env.h, op, "POST", "/api/v1/customers/"+tc.customer+tc.path, tc.body)
			if rec.Code != tc.want {
				t.Fatalf("POST %s = %d %s, want %d", tc.path, rec.Code, rec.Body.String(), tc.want)
			}
			refused := strings.Contains(rec.Body.String(), `"wallet-owned-by-commerce"`)
			if refused != (tc.want == http.StatusConflict) {
				t.Fatalf("body = %s: the refusal names the owner only when it refuses", rec.Body.String())
			}
		})
	}
	// The Organization holds only what the internal engine recorded by hand,
	// labelled as recorded; commerce wrote neither a payment nor an intent.
	if pays := customerPayments(t, commerce.h, org.ID); len(pays) != 1 || pays[0]["reference"] != "TOP-5" || pays[0]["gateway"] != "manual" {
		t.Fatalf("Organization payments = %+v, want only TOP-5 recorded by hand", pays)
	}
	if intents, err := commerce.st.ListPaymentIntents(context.Background(), store.OperatorScope, org.ID); err != nil || len(intents) != 0 {
		t.Fatalf("Organization intents = %+v, %v; want none written", intents, err)
	}
	refs := map[any]bool{}
	for _, p := range customerPayments(t, commerce.h, c.ID) {
		refs[p["reference"]] = true
	}
	if len(refs) != 2 || !refs["TOP-3"] || !refs["TOP-4"] {
		t.Fatalf("payments = %v, want TOP-3 and TOP-4", refs)
	}
}

// Under commerce an Organization's one store of credit is its wallet in
// billing, so a payment recorded for it by hand is accepted only when it is
// allocated in full to its own open issued statements, and it is booked as
// what it is: the manual gateway with the method it was recorded with, never
// the wallet. Anything else — no allocation, a part allocation, more than a
// statement owes, another Organization's statement, a draft, a top-up intent
// — answers 409 wallet-owned-by-commerce with the sentence and writes nothing.
func TestIntegrationWalletRecordedPaymentSettlesOnlyOpenInvoices(t *testing.T) {
	env := setupWalletAPI(t, config.WalletCommerce, testdb.Open(t))
	op := operatorSession()
	org := walletOrg(t, env.st, "acme", "acme")
	d := draftFor(t, env.st, org.ID, "2026-08-01", "60.000000")
	if got := issueAt(t, env, d.ID); got["status"] != store.StatusIssued || num(got["balance"]) != 60 {
		t.Fatalf("statement = %+v, want issued with 60 open (the wallet holds 50)", got)
	}
	other := walletOrg(t, env.st, "beta", "beta")
	od := draftFor(t, env.st, other.ID, "2026-08-01", "3.000000")
	if got := issueAt(t, env, od.ID); got["status"] != store.StatusIssued {
		t.Fatalf("other statement = %+v, want issued", got)
	}
	draft := draftFor(t, env.st, org.ID, "2026-09-01", "2.000000")
	alloc := func(id, amount string) string {
		return fmt.Sprintf(`{"statement_id":%q,"amount":%q}`, id, amount)
	}
	refusals := []struct{ name, path, body string }{
		{"no allocation", "/payments", `{"amount":"5","reference":"R-1"}`},
		{"a part allocation", "/payments", `{"amount":"40","reference":"R-2","allocations":[` + alloc(d.ID, "30") + `]}`},
		{"more than the statement owes", "/payments", `{"amount":"70","reference":"R-3","allocations":[` + alloc(d.ID, "70") + `]}`},
		{"the same statement twice past what it owes", "/payments", `{"amount":"80","reference":"R-4","allocations":[` + alloc(d.ID, "40") + `,` + alloc(d.ID, "40") + `]}`},
		{"another Organization's statement", "/payments", `{"amount":"3","reference":"R-5","allocations":[` + alloc(od.ID, "3") + `]}`},
		{"a draft", "/payments", `{"amount":"2","reference":"R-6","allocations":[` + alloc(draft.ID, "2") + `]}`},
		{"a top-up intent", "/payment-intents", `{"purpose":"checkout","amount":"5"}`},
	}
	for _, tc := range refusals {
		t.Run(tc.name, func(t *testing.T) {
			rec := do(t, env.h, op, "POST", "/api/v1/customers/"+org.ID+tc.path, tc.body)
			var body struct {
				Error   string            `json:"error"`
				Details map[string]string `json:"details"`
			}
			_ = json.Unmarshal(rec.Body.Bytes(), &body)
			if rec.Code != http.StatusConflict || body.Error != "wallet-owned-by-commerce" ||
				body.Details["message"] != "return or credit this in billing, on the Organization's wallet" || body.Details["reason"] == "" {
				t.Fatalf("POST %s = %d %s, want 409 wallet-owned-by-commerce with the sentence and the reason", tc.path, rec.Code, rec.Body.String())
			}
		})
	}
	if pays := customerPayments(t, env.h, org.ID); len(pays) != 0 {
		t.Fatalf("payments = %+v: a refused payment was written", pays)
	}
	if intents, err := env.st.ListPaymentIntents(context.Background(), store.OperatorScope, org.ID); err != nil || len(intents) != 1 || intents[0].Status != store.IntentFailed {
		t.Fatalf("intents = %+v, %v: a refused intent was written (only the issue's declined attempt is kept)", intents, err)
	}

	// Allocated in full: accepted, part of the statement first, then the rest.
	for i, amount := range []string{"20", "40"} {
		got := mustJSONDo(t, env.h, op, "POST", "/api/v1/customers/"+org.ID+"/payments", map[string]any{"amount": amount, "reference": fmt.Sprintf("TR-%d", i+1),
			"allocations": []map[string]any{{"statement_id": d.ID, "amount": amount}}}, http.StatusCreated)
		if got["gateway"] != "manual" || got["method"] != store.PaymentMethodGateway || got["recorded_by"] != opEmail {
			t.Fatalf("payment %d = %+v, want the manual gateway with the method it was recorded with", i+1, got)
		}
	}
	for _, p := range customerPayments(t, env.h, org.ID) {
		if p["gateway"] == settle.GatewayWallet {
			t.Fatalf("payment = %+v: a payment recorded by hand is labelled the wallet's", p)
		}
	}
	st, err := env.st.GetStatement(context.Background(), store.OperatorScope, d.ID)
	if err != nil || st.Status != store.StatusPaid {
		t.Fatalf("statement = %+v, %v; want paid by the two transfers", st, err)
	}
	if _, debits := env.port.state(); len(debits) != 0 {
		t.Fatalf("debits = %v: a payment recorded by hand moved money in billing", debits)
	}
}

func issueAt(t *testing.T, env walletEnv, id string) map[string]any {
	t.Helper()
	return mustJSONDo(t, env.h, operatorSession(), "POST", "/api/v1/statements/"+id+"/issue", map[string]any{"notify": false}, 200)
}

// Only the wallet debit answers with money taken: the legacy statement hook
// (stripe without a wallet) answers Settled with the statement id as its
// reference, and that books nothing.
func TestIntegrationWalletOnlyTheWalletBooksASettledAnswer(t *testing.T) {
	h, st, _, hook := setupInvoicingAPI(t)
	c := walletOrg(t, st, "acme", "acme")
	d := draftFor(t, st, c.ID, "2026-08-01", "5.000000")
	got := mustJSONDo(t, h, operatorSession(), "POST", "/api/v1/statements/"+d.ID+"/issue", map[string]any{"notify": false}, 200)
	if got["status"] != store.StatusIssued || len(hook.calls()) != 1 {
		t.Fatalf("statement = %+v, hook calls = %v; want issued after one hook call", got, hook.calls())
	}
	if pays := customerPayments(t, h, c.ID); len(pays) != 0 || auditDetail(t, st, c.ID, "statement.settlement.booked") != nil {
		t.Fatalf("payments = %+v: a non-wallet Settled answer booked a payment", pays)
	}
	if nb := auditDetail(t, st, c.ID, "statement.settlement.not_booked"); nb == nil || nb["statement_id"] != d.ID ||
		!strings.Contains(fmt.Sprint(nb["reason"]), "which is not billing's wallet debit; no payment is booked for it here") ||
		auditDetail(t, st, c.ID, "statement.settlement.error") != nil {
		t.Fatalf("not-booked audit = %+v; want the trail to say the answer books nothing, not an error", nb)
	}
}

// Declined for want of credit, then topped up and issued again: the re-issue
// (no transition) books the debit and the account change resumes the
// Organization the decline suspended. An answer the engine could not record
// (its lookup failed) books nothing and keeps the attempt asked; the next
// re-issue asks under the same request id and books billing's row once.
func TestIntegrationWalletReissueAfterATopUpBooksAndResumes(t *testing.T) {
	env := setupWalletAPI(t, config.WalletCommerce, testdb.Open(t))
	ctx := context.Background()
	c := walletOrg(t, env.st, "acme", "acme")
	yes := true
	if _, err := env.st.UpdateCustomer(ctx, c.ID, store.CustomerPatch{SuspendAtZero: &yes}); err != nil {
		t.Fatal(err)
	}
	suspended := func() bool {
		got, err := env.st.GetCustomer(ctx, store.OperatorScope, c.ID)
		if err != nil {
			t.Fatal(err)
		}
		return got.PlatformSuspendedAt != nil
	}
	d := draftFor(t, env.st, c.ID, "2026-08-01", "60.000000")
	if got := issueAt(t, env, d.ID); got["status"] != store.StatusIssued || !suspended() {
		t.Fatalf("statement = %+v, suspended = %v; want issued and suspended at zero", got, suspended())
	}
	restore := func() {
		if _, err := env.st.DB().Exec("ALTER TABLE IF EXISTS payments_away RENAME TO payments"); err != nil {
			t.Error(err)
		}
	}
	t.Cleanup(restore)
	env.port.mu.Lock()
	env.port.balance = 100_000_000
	env.port.onDebit = func() {
		if _, err := env.st.DB().Exec("ALTER TABLE payments RENAME TO payments_away"); err != nil {
			t.Error(err)
		}
	}
	env.port.mu.Unlock()
	if got := issueAt(t, env, d.ID); got["status"] != store.StatusIssued {
		t.Fatalf("statement = %+v, want issued when the answer's lookup fails", got)
	}
	if _, state, _ := lastWalletAttempt(t, env, d.ID); state != store.AttemptRequested {
		t.Fatalf("attempt = %s, want requested: an answer the engine could not record keeps the hold", state)
	}
	restore()
	env.port.mu.Lock()
	env.port.onDebit = nil
	env.port.mu.Unlock()
	if got := issueAt(t, env, d.ID); got["status"] != store.StatusPaid || suspended() {
		t.Fatalf("statement = %+v, suspended = %v; want paid and resumed", got, suspended())
	}
	if _, debits := env.port.state(); len(debits) != 1 {
		t.Fatalf("debits = %v, want one debit booked once", debits)
	}
	if b := auditDetail(t, env.st, c.ID, "statement.settlement.booked"); b == nil || b["reference"] != "led-1" {
		t.Fatalf("booked audit = %+v, want led-1, the row billing took before the lookup failed", b)
	}
}

// refundedInBilling proves the engine refuses to refund a wallet payment (409
// wallet-owned-by-commerce, the payment still received), then puts the rows
// in the state a refund leaves (payment refunded, allocation gone, invoice
// open again) so what follows a refund made elsewhere can be asserted.
func refundedInBilling(t *testing.T, env walletEnv, paymentID int64, statementID string) {
	t.Helper()
	rec := do(t, env.h, operatorSession(), "POST", fmt.Sprintf("/api/v1/payments/%d/refund", paymentID), `{"reason":"goodwill"}`)
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "wallet-owned-by-commerce") ||
		!strings.Contains(rec.Body.String(), store.WalletOwnedByCommerceMessage) {
		t.Fatalf("refund of a wallet payment = %d %s, want 409 wallet-owned-by-commerce", rec.Code, rec.Body.String())
	}
	var status string
	if err := env.st.DB().QueryRow(`SELECT status FROM payments WHERE id = $1`, paymentID).Scan(&status); err != nil || status != store.PaymentReceived {
		t.Fatalf("payment status after the refused refund = %q, %v; want received", status, err)
	}
	for _, q := range []string{
		`UPDATE payments SET status = 'refunded', refunded_at = now(), refund_reason = 'goodwill' WHERE id = $1`,
		`DELETE FROM invoice_allocations WHERE payment_id = $1`,
	} {
		if _, err := env.st.DB().Exec(q, paymentID); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := env.st.DB().Exec(`UPDATE statements SET status = 'issued', paid_at = NULL WHERE id = $1`, statementID); err != nil {
		t.Fatal(err)
	}
}

// A wallet payment refunded in billing is not booked twice: its attempt is
// booked and closed, so collecting the invoice it reopened is a new attempt
// under its own request id, which billing takes once (led-2); the refunded
// payment keeps its row. A payment recorded on a statement while billing is
// asked for it is refused by the hold, and the booking books what billing
// took.
func TestIntegrationWalletRefundedPaymentIsNotBookedTwice(t *testing.T) {
	env := setupWalletAPI(t, config.WalletCommerce, testdb.Open(t))
	c := walletOrg(t, env.st, "acme", "acme")
	d := draftFor(t, env.st, c.ID, "2026-08-01", "10.000000")
	if got := issueAt(t, env, d.ID); got["status"] != store.StatusPaid {
		t.Fatalf("statement = %+v, want paid", got)
	}
	pay := customerPayments(t, env.h, c.ID)[0]
	refundedInBilling(t, env, int64(num(pay["id"])), d.ID)
	if got := issueAt(t, env, d.ID); got["status"] != store.StatusPaid {
		t.Fatalf("statement = %+v, want paid by a new attempt after the refund", got)
	}
	if _, _, row := lastWalletAttempt(t, env, d.ID); row != "led-2" {
		t.Fatalf("attempt row = %q, want led-2: the refunded row is not booked again", row)
	}
	if _, debits := env.port.state(); len(debits) != 2 || len(customerPayments(t, env.h, c.ID)) != 2 {
		t.Fatalf("debits = %v: want the first debit and one new one", debits)
	}

	d2 := draftFor(t, env.st, c.ID, "2026-09-01", "5.000000")
	env.port.mu.Lock()
	env.port.onDebit = func() {
		_, _, err := env.st.RecordStatementPayment(context.Background(), d2.ID, store.PaymentInput{Amount: "1", PaidAt: time.Now(),
			Method: store.PaymentMethodTransfer, Reference: "TR-1", Status: store.PaymentReceived, Actor: "test"})
		if err == nil || !strings.Contains(err.Error(), "in progress") {
			t.Errorf("payment during the billing call = %v, want refused by the hold", err)
		}
	}
	env.port.mu.Unlock()
	if got := issueAt(t, env, d2.ID); got["status"] != store.StatusPaid || num(got["paid_total"]) != 5 {
		t.Fatalf("statement = %+v, want paid with the 5 billing took", got)
	}
	if e := auditDetail(t, env.st, c.ID, "statement.settlement.error"); e != nil {
		t.Fatalf("settlement error audit = %+v, want none", e)
	}
	if _, _, row := lastWalletAttempt(t, env, d2.ID); row != "led-3" {
		t.Fatalf("attempt row of the second invoice = %q, want led-3", row)
	}
	if pays := customerPayments(t, env.h, c.ID); len(pays) != 3 {
		t.Fatalf("payments = %+v, want the refunded one and two wallet payments", pays)
	}
}

// Billing failing leaves the invoice issued with no payment, and the trail
// names the answer. A 500 is no answer: statement.hook.error, the attempt
// stays requested. So is a 401 (a bearer billing does not admit): billing
// documents no such refusal before its request lookup, so it proves nothing
// and the attempt is asked again. A 400 (a malformed request) is a refusal
// billing documents before it looks the request up: NOT-LOOKED, which on the
// first ask is declined, so the attempt ends and nothing is held.
func TestIntegrationWalletBillingFailureLeavesTheInvoiceIssued(t *testing.T) {
	for _, tc := range []struct {
		code         int
		action, says string
		state        string
		open         bool
	}{
		{http.StatusInternalServerError, "statement.hook.error", "billing answered 500", store.AttemptRequested, true},
		{http.StatusUnauthorized, "statement.hook.error", "billing answered 401", store.AttemptRequested, true},
		{http.StatusBadRequest, "statement.settlement.declined", "billing refused the debit as malformed before looking the request up (400)", store.AttemptDeclined, false},
	} {
		t.Run(http.StatusText(tc.code), func(t *testing.T) {
			env := setupWalletAPI(t, config.WalletCommerce, testdb.Open(t))
			env.port.fail = tc.code
			c := walletOrg(t, env.st, "acme", "acme")
			d := draftFor(t, env.st, c.ID, "2026-08-01", "5.000000")
			if got := issueAt(t, env, d.ID); got["status"] != store.StatusIssued {
				t.Fatalf("statement = %+v, want issued", got)
			}
			e := auditDetail(t, env.st, c.ID, tc.action)
			if e == nil || !strings.Contains(fmt.Sprint(e["detail"]), tc.says) {
				t.Fatalf("%s audit = %+v, want %q", tc.action, e, tc.says)
			}
			_, state, _ := lastWalletAttempt(t, env, d.ID)
			if state != tc.state {
				t.Fatalf("attempt state = %q, want %q", state, tc.state)
			}
			if _, open, err := env.st.OpenWalletAttempt(context.Background(), d.ID); err != nil || open != tc.open {
				t.Fatalf("attempt open = %v, %v; want %v", open, err, tc.open)
			}
			if pays := customerPayments(t, env.h, c.ID); len(pays) != 0 {
				t.Fatalf("payments = %+v, want none", pays)
			}
		})
	}
}

// Declined at issue for want of credit, the wallet credited in billing, then
// a collection intent collects: billing's settled answer is booked by the
// store's one booking function, triggered by the intent's actor, and the
// trail says booked by the intent. A part of the open amount is refused before an
// intent is written or billing is asked; a second intent for the paid invoice
// books nothing and says so; after a refund the intent is a new attempt under
// its own request id, which billing takes once and the booking books once.
func TestIntegrationWalletIntentCollectsAfterADecline(t *testing.T) {
	env := setupWalletAPI(t, config.WalletCommerce, testdb.Open(t))
	ctx := context.Background()
	op := operatorSession()
	c := walletOrg(t, env.st, "acme", "acme")
	d := draftFor(t, env.st, c.ID, "2026-08-01", "60.000000")
	if got := issueAt(t, env, d.ID); got["status"] != store.StatusIssued || auditDetail(t, env.st, c.ID, "statement.settlement.declined") == nil {
		t.Fatalf("statement = %+v, want issued and declined (the wallet holds 50)", got)
	}
	path := "/api/v1/customers/" + c.ID + "/payment-intents"
	intents := func() []store.PaymentIntent {
		got, err := env.st.ListPaymentIntents(ctx, store.OperatorScope, c.ID)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	rec := do(t, env.h, op, "POST", path, fmt.Sprintf(`{"purpose":"collection","statement_id":%q,"amount":"30"}`, d.ID))
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "the wallet settles invoice") || !strings.Contains(rec.Body.String(), "nothing was requested from billing") {
		t.Fatalf("part intent = %d %s, want 409 with the sentence", rec.Code, rec.Body.String())
	}
	if _, debits := env.port.state(); len(debits) != 0 || len(intents()) != 1 {
		t.Fatalf("debits = %v, intents = %+v: a refused intent reached billing or was written (only the issue's declined attempt is kept)", debits, intents())
	}

	env.port.mu.Lock()
	env.port.balance = 100_000_000
	env.port.mu.Unlock()
	got := mustJSONDo(t, env.h, op, "POST", path, map[string]any{"purpose": "collection", "statement_id": d.ID}, http.StatusCreated)
	if got["status"] != store.IntentSettled || num(got["payment_id"]) == 0 {
		t.Fatalf("intent = %+v, want settled with its payment", got)
	}
	pays := customerPayments(t, env.h, c.ID)
	if len(pays) != 1 || pays[0]["gateway"] != settle.GatewayWallet || pays[0]["reference"] != "led-1" || pays[0]["recorded_by"] != "gateway:wallet" || pays[0]["intent_id"] != got["id"] {
		t.Fatalf("payments = %+v, want one wallet payment led-1 recorded by the wallet gateway for the intent", pays)
	}
	b := auditDetail(t, env.st, c.ID, "statement.settlement.booked")
	if b == nil || b["trigger"] != store.WalletTriggerIntent || b["intent_id"] != got["id"] || b["triggered_by"] != opEmail || b["recorded_by"] != "gateway:wallet" || b["reference"] != "led-1" {
		t.Fatalf("booked audit = %+v, want booked by the intent", b)
	}
	if st, err := env.st.GetStatement(ctx, store.OperatorScope, d.ID); err != nil || st.Status != store.StatusPaid {
		t.Fatalf("statement = %+v, %v; want paid", st, err)
	}

	rec = do(t, env.h, op, "POST", path, fmt.Sprintf(`{"purpose":"collection","statement_id":%q}`, d.ID))
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "nothing to collect") {
		t.Fatalf("second intent = %d %s, want 409: a paid invoice has nothing to collect", rec.Code, rec.Body.String())
	}
	if _, debits := env.port.state(); len(debits) != 1 || len(intents()) != 2 || len(customerPayments(t, env.h, c.ID)) != 1 {
		t.Fatalf("debits = %v: the second intent reached billing, was written or booked", debits)
	}

	refundedInBilling(t, env, int64(num(pays[0]["id"])), d.ID)
	env.port.mu.Lock()
	env.port.balance += 60_000_000 // billing returned the refunded 60 to the wallet
	env.port.mu.Unlock()
	again := mustJSONDo(t, env.h, op, "POST", path, map[string]any{"purpose": "collection", "statement_id": d.ID}, http.StatusCreated)
	b = auditDetail(t, env.st, c.ID, "statement.settlement.booked")
	if again["status"] != store.IntentSettled || b == nil || b["trigger"] != store.WalletTriggerIntent || b["intent_id"] != again["id"] || b["reference"] != "led-2" {
		t.Fatalf("intent after the refund = %+v, booked audit = %+v; want a new attempt booked under led-2", again, b)
	}
	if _, debits := env.port.state(); len(debits) != 2 || len(customerPayments(t, env.h, c.ID)) != 2 {
		t.Fatalf("debits = %v: want the refunded debit and one new one, each booked once", debits)
	}
	if st, err := env.st.GetStatement(ctx, store.OperatorScope, d.ID); err != nil || st.Status != store.StatusPaid {
		t.Fatalf("statement = %+v, %v; want paid by the new attempt", st, err)
	}
}

// settledGateway is a card acquirer that takes the money during the call: an
// intent comes back settled under its own name and reference.
type settledGateway struct{ recGateway }

func (g *settledGateway) RequestSettlement(_ context.Context, req settle.Request) (settle.Result, error) {
	if req.IntentID == "" {
		return settle.Result{Outcome: settle.Pending, Gateway: "omantel", Reference: "OMT-INV"}, nil
	}
	return settle.Result{Outcome: settle.Settled, Gateway: "omantel", Reference: "OMT-COL"}, nil
}

// An external customer whose own gateway answers settled keeps the record
// route under commerce: the payment carries that gateway, and the wallet's
// booking is neither written nor audited.
func TestIntegrationWalletExternalGatewaySettledKeepsTheRecordRoute(t *testing.T) {
	env := setupWalletAPI(t, config.WalletCommerce, testdb.Open(t))
	env.reg.Register("omantel", &settledGateway{})
	c, err := env.st.CreateCustomer(context.Background(), store.CustomerInput{Slug: "sme", Name: "SME", AdminEmail: "ap@sme.example",
		Commercial: store.Commercial{Charging: store.ChargingBilled, PaymentModel: store.PaymentModelPostpaid, PaymentMethod: store.PaymentMethodGateway, GatewayName: "omantel"}})
	if err != nil {
		t.Fatal(err)
	}
	d := draftFor(t, env.st, c.ID, "2026-08-01", "7.000000")
	issueAt(t, env, d.ID)
	got := mustJSONDo(t, env.h, operatorSession(), "POST", "/api/v1/customers/"+c.ID+"/payment-intents", map[string]any{"purpose": "collection", "statement_id": d.ID, "amount": "3"}, http.StatusCreated)
	pays := customerPayments(t, env.h, c.ID)
	if got["status"] != store.IntentSettled || len(pays) != 1 || pays[0]["gateway"] != "omantel" || pays[0]["reference"] != "OMT-COL" {
		t.Fatalf("intent = %+v, payments = %+v; want one payment through the customer's own gateway", got, pays)
	}
	if auditDetail(t, env.st, c.ID, "statement.settlement.booked") != nil {
		t.Fatal("a non-wallet settled answer went through the wallet's booking")
	}
}

// The label wallet is the store's to write: both record routes refuse it
// from any caller, under either provider, and the one booking function books
// only billing's settled answer with a reference, by a named trigger.
func TestIntegrationWalletLabelIsWrittenOnlyByTheBooking(t *testing.T) {
	ctx := context.Background()
	for _, provider := range []string{config.WalletCommerce, config.WalletInternal} {
		t.Run(provider, func(t *testing.T) {
			env := setupWalletAPI(t, provider, testdb.Open(t))
			c := walletOrg(t, env.st, "acme", "acme")
			d := draftFor(t, env.st, c.ID, "2026-08-01", "60.000000")
			issueAt(t, env, d.ID)
			pay := store.PaymentInput{Amount: "60", PaidAt: time.Now(), Method: store.PaymentMethodGateway, Reference: "W-1", Status: store.PaymentReceived, Gateway: " Wallet ", Actor: "test"}
			if _, _, err := env.st.RecordStatementPayment(ctx, d.ID, pay); !errors.Is(err, store.ErrInvalid) {
				t.Fatalf("RecordStatementPayment(wallet) = %v, want ErrInvalid", err)
			}
			if _, err := env.st.RecordCustomerPayment(ctx, store.CustomerPaymentInput{CustomerID: c.ID, Payment: pay,
				Allocations: []store.AllocationInput{{StatementID: d.ID, Amount: "60"}}}); !errors.Is(err, store.ErrInvalid) {
				t.Fatalf("RecordCustomerPayment(wallet) = %v, want ErrInvalid", err)
			}
			for _, p := range customerPayments(t, env.h, c.ID) {
				if p["reference"] == "W-1" {
					t.Fatalf("payment %+v: a refused wallet label was written", p)
				}
			}
		})
	}
	env := setupWalletAPI(t, config.WalletCommerce, testdb.Open(t))
	c := walletOrg(t, env.st, "acme", "acme")
	d := draftFor(t, env.st, c.ID, "2026-08-01", "60.000000")
	issueAt(t, env, d.ID)
	// The booking books only an attempt billing has taken: no trigger, an
	// unknown attempt and an attempt not taken are each refused.
	if _, err := env.st.BookWalletAttempt(ctx, "att-unknown", "", "test", "gateway:wallet"); !errors.Is(err, store.ErrInvalid) {
		t.Fatalf("BookWalletAttempt(no trigger) = %v, want ErrInvalid", err)
	}
	if _, err := env.st.BookWalletAttempt(ctx, "att-unknown", store.WalletTriggerIssue, "test", "gateway:wallet"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("BookWalletAttempt(unknown attempt) = %v, want ErrNotFound", err)
	}
	if pays := customerPayments(t, env.h, c.ID); len(pays) != 0 {
		t.Fatalf("payments = %+v: a refused booking was written", pays)
	}
}
