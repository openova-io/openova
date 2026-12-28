package openova

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/openova-io/openova/products/chargeback/internal/metrics"
	"github.com/openova-io/openova/products/chargeback/internal/settle"
	"github.com/openova-io/openova/products/chargeback/internal/store"
)

func strPtr(s string) *string { return &s }

// orders is the order lookup the tests hand the wallet debit: slug → order.
type orders struct {
	ids  map[string]string
	err  error
	asks []string
}

func (o *orders) OrderID(_ context.Context, slug string) (string, error) {
	o.asks = append(o.asks, slug)
	return o.ids[slug], o.err
}

// debitSeen is the body as the billing debit port decodes it
// (core/services/billing/handlers/metering.go), written out here rather
// than taken from the code under test.
type debitSeen struct {
	OrderID        string `json:"order_id"`
	AmountMicroOMR int64  `json:"amount_micro_omr"`
	Reason         string `json:"reason"`
	Metadata       struct {
		RequestID string `json:"request_id"`
	} `json:"metadata"`
}

// billing is a fake debit port: it records each request and answers with
// the next canned status and body.
type billing struct {
	mu      sync.Mutex
	bodies  []debitSeen
	auths   []string
	answers []answer
}

type answer struct {
	code int
	body string
}

func (b *billing) serve(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/billing/metering/record" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusTeapot)
			return
		}
		raw, _ := io.ReadAll(r.Body)
		var p debitSeen
		if err := json.Unmarshal(raw, &p); err != nil {
			t.Errorf("bad body %s: %v", raw, err)
		}
		b.mu.Lock()
		n := len(b.bodies)
		b.bodies = append(b.bodies, p)
		b.auths = append(b.auths, r.Header.Get("Authorization"))
		a := b.answers[min(n, len(b.answers)-1)]
		b.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(a.code)
		_, _ = w.Write([]byte(a.body))
	}))
	t.Cleanup(srv.Close)
	return srv
}

func bearerFile(t *testing.T, token string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(p, []byte(token+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func walletCustomer() store.Customer {
	return store.Customer{ID: "cust-1", Slug: "acme-cust", Kind: "organization", OrgSlug: strPtr("acme"), Charging: store.ChargingBilled,
		PaymentModel: store.PaymentModelPrepaid, PaymentMethod: store.PaymentMethodGateway, GatewayName: store.GatewayStripe}
}

func issuedStatement() store.Statement {
	return store.Statement{ID: "stmt-0001", CustomerID: "cust-1", PeriodStart: "2026-08-01", PeriodEnd: "2026-08-31", Currency: "OMR",
		Total: "12.345", Balance: "12.345", Status: store.StatusIssued}
}

// engineAsk is what settle.CollectFromWallet does with the hook: the order
// and every local refusal BEFORE an attempt exists (WalletOrder), then the
// ask with the attempt's fields as written.
func engineAsk(ctx context.Context, hook *BillingHook, req settle.Request) (settle.Result, error) {
	order, why, err := hook.WalletOrder(ctx, req)
	if err != nil {
		return settle.Result{}, err
	}
	if order == "" {
		return settle.Result{Outcome: settle.NotApplicable, Gateway: settle.GatewayWallet, Detail: why}, nil
	}
	if req.Amount == "" {
		req.Amount = req.Statement.Balance
	}
	if req.Currency == "" {
		req.Currency = req.Statement.Currency
	}
	req.OrderID = order
	return hook.RequestSettlement(ctx, req)
}

// An undecided record debits nobody's wallet.
func TestWalletLeavesAnUndecidedRecordAlone(t *testing.T) {
	c := walletCustomer()
	if !applies(c) {
		t.Fatal("the wallet serves a billed Organization")
	}
	c.OrgCandidateUID = "uid-2"
	if applies(c) {
		t.Fatal("the wallet of the live Organization would pay for a record that may be another's")
	}
}

// TestWalletAttemptIsAskedAsWritten: once the attempt exists the hook sends
// its fields as written and answers nothing locally: a missing order, a
// foreign currency or no positive amount is an error (no answer), and the
// order lookup is never asked again.
func TestWalletAttemptIsAskedAsWritten(t *testing.T) {
	bill := &billing{answers: []answer{{200, `{"ledger_entry_id":"led-5","duplicate":false}`}}}
	srv := bill.serve(t)
	lookup := &orders{ids: map[string]string{"acme": "ord-other"}}
	hook := &BillingHook{URL: srv.URL, BearerFile: bearerFile(t, "tok"), Orders: lookup, Metrics: metrics.New()}
	base := settle.Request{Statement: issuedStatement(), Customer: walletCustomer(), Purpose: settle.PurposeCollection, IntentID: "att-1",
		OrderID: "ord-77", Amount: "3.500000", Currency: "OMR"}
	for name, edit := range map[string]func(*settle.Request){
		"no order":          func(r *settle.Request) { r.OrderID = "" },
		"another currency":  func(r *settle.Request) { r.Currency = "USD" },
		"no amount":         func(r *settle.Request) { r.Amount = "" },
		"a negative amount": func(r *settle.Request) { r.Amount = "-1" },
	} {
		req := base
		edit(&req)
		if res, err := hook.RequestSettlement(context.Background(), req); err == nil {
			t.Fatalf("%s: got %+v, want an error (no answer)", name, res)
		}
	}
	res, err := hook.RequestSettlement(context.Background(), base)
	if err != nil || res.Outcome != settle.Settled || res.Reference != "led-5" || len(bill.bodies) != 1 {
		t.Fatalf("got %+v, %v after %d calls; want one debit settled as led-5", res, err, len(bill.bodies))
	}
	if p := bill.bodies[0]; p.OrderID != "ord-77" || p.AmountMicroOMR != -3500000 || p.Metadata.RequestID != "att-1" {
		t.Fatalf("debit = %+v, want the attempt's order ord-77, -3500000 micro-OMR and request att-1 (not the statement's balance)", p)
	}
	if len(lookup.asks) != 0 {
		t.Fatalf("order looked up %q while asking an attempt, want never", lookup.asks)
	}
}

// TestWalletDebitSettlesTheWholeBalanceOnce: the invoice's whole open
// balance is debited from the wallet of the Organization's order, keyed by
// the wallet attempt's id; a repeat gets billing's duplicate answer with the same
// ledger row, which is the one payment reference. The bearer is read from
// the projected file on every call, so a rotated token is used at once.
func TestWalletDebitSettlesTheWholeBalanceOnce(t *testing.T) {
	bill := &billing{answers: []answer{
		{200, `{"ledger_entry_id":"led-1","balance_after_omr":7,"balance_after_micro_omr":7655000,"duplicate":false}`},
		{200, `{"ledger_entry_id":"led-1","balance_after_omr":7,"balance_after_micro_omr":7655000,"duplicate":true}`},
	}}
	srv := bill.serve(t)
	tokenPath := bearerFile(t, "tok-1")
	lookup := &orders{ids: map[string]string{"acme": "ord-77"}}
	hook := &BillingHook{URL: srv.URL, BearerFile: tokenPath, Orders: lookup, Metrics: metrics.New()}
	req := settle.Request{Statement: issuedStatement(), Customer: walletCustomer(), Purpose: settle.PurposeCollection, IntentID: "att-1"}

	first, err := engineAsk(context.Background(), hook, req)
	if err != nil {
		t.Fatalf("first debit: %v", err)
	}
	if err := os.WriteFile(tokenPath, []byte("tok-2"), 0o600); err != nil {
		t.Fatal(err)
	}
	second, err := engineAsk(context.Background(), hook, req)
	if err != nil {
		t.Fatalf("repeated debit: %v", err)
	}
	for i, res := range []settle.Result{first, second} {
		if res.Outcome != settle.Settled || res.Gateway != "wallet" || res.Reference != "led-1" || res.Detail != "debited from the wallet of order ord-77" {
			t.Fatalf("result %d = %+v, want settled from the wallet with reference led-1", i+1, res)
		}
	}
	if len(bill.bodies) != 2 {
		t.Fatalf("debits posted = %d, want 2", len(bill.bodies))
	}
	for i, p := range bill.bodies {
		if p.OrderID != "ord-77" || p.AmountMicroOMR != -12345000 || p.Reason != "usage:chargeback:2026-08" || p.Metadata.RequestID != "att-1" {
			t.Fatalf("debit %d = %+v, want order ord-77, -12345000 micro-OMR, the period and the statement id", i+1, p)
		}
	}
	if bill.auths[0] != "Bearer tok-1" || bill.auths[1] != "Bearer tok-2" {
		t.Fatalf("bearers = %q, want the file read on every call", bill.auths)
	}
	if strings.Join(lookup.asks, ",") != "acme,acme" {
		t.Fatalf("order looked up for %q, want the Organization slug", lookup.asks)
	}
	if got := hook.Metrics.Get("chargeback_billing_hook_total", map[string]string{"result": "ok"}); got != 1 {
		t.Fatalf("ok count = %v, want 1", got)
	}
	if got := hook.Metrics.Get("chargeback_billing_hook_total", map[string]string{"result": "duplicate"}); got != 1 {
		t.Fatalf("duplicate count = %v, want 1", got)
	}
}

// TestWalletDebitAnswers: every answer of the debit port. A refusal that
// leaves the invoice open is a declined result with the sentence; anything
// else is an error, so the statement stays issued and a re-issue repeats.
func TestWalletDebitAnswers(t *testing.T) {
	// Only billing's documented refusals before its request lookup (404
	// unknown-order, 400 malformed) are not-looked; every other 4xx is no
	// answer: an error, so the attempt stays requested and is asked again.
	refusedFirst := "billing refused the debit as malformed before looking the request up "
	cases := []struct {
		name, metric string
		ans          answer
		outcome      settle.Outcome // the answer kept apart: settled, declined (after the lookup), not-looked
		detail       string         // a refusal's sentence
		errPart      string         // an error's text: no answer
	}{
		{"debited", "ok", answer{200, `{"ledger_entry_id":"led-9","duplicate":false}`}, settle.Settled, "", ""},
		{"no such order", "unknown_order", answer{404, `{"error":"unknown-order"}`}, settle.NotLooked,
			"billing knows no order ord-77 for Organization acme; the invoice stays open", ""},
		{"too little credit", "insufficient", answer{409, `{"error":"insufficient-funds","balance_micro_omr":5000000}`}, settle.Declined,
			"the wallet holds 5.000000 OMR, less than the open balance of 12.345000 OMR; nothing was debited and the invoice stays open", ""},
		{"a malformed request", "refused", answer{400, `{"error":"order_id is required"}`}, settle.NotLooked, refusedFirst + `(400): {"error":"order_id is required"}`, ""},
		{"request id reused", "error", answer{409, `{"error":"request-id-conflict"}`}, "", "", `billing answered 409: {"error":"request-id-conflict"}`},
		{"a 404 that is not the order", "error", answer{404, `404 page not found`}, "", "", "billing answered 404: 404 page not found"},
		{"bearer refused", "error", answer{401, `{"error":"unauthorized"}`}, "", "", `billing answered 401: {"error":"unauthorized"}`},
		{"an unexpected 4xx", "error", answer{422, `{"error":"unprocessable"}`}, "", "", `billing answered 422: {"error":"unprocessable"}`},
		{"billing failed", "error", answer{500, `{"error":"internal"}`}, "", "", "billing answered 500"},
		{"no ledger row", "error", answer{200, `{"duplicate":false}`}, "", "", "billing answered 200 without a ledger_entry_id"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			bill := &billing{answers: []answer{c.ans}}
			srv := bill.serve(t)
			hook := &BillingHook{URL: srv.URL, BearerFile: bearerFile(t, "tok"), Orders: &orders{ids: map[string]string{"acme": "ord-77"}}, Metrics: metrics.New()}
			res, err := engineAsk(context.Background(), hook, settle.Request{Statement: issuedStatement(), Customer: walletCustomer(), Purpose: settle.PurposeCollection, IntentID: "att-1"})
			switch {
			case c.errPart != "":
				if err == nil || !strings.Contains(err.Error(), c.errPart) {
					t.Fatalf("err = %v, want one saying %q", err, c.errPart)
				}
			case err != nil:
				t.Fatalf("unexpected error: %v", err)
			case c.outcome == settle.Settled:
				if res.Outcome != settle.Settled || res.Reference != "led-9" {
					t.Fatalf("result = %+v, want settled with led-9", res)
				}
			default:
				if res.Outcome != c.outcome || res.Gateway != "wallet" || res.Detail != c.detail {
					t.Fatalf("result = %+v, want %s with %q", res, c.outcome, c.detail)
				}
			}
			if len(bill.bodies) != 1 {
				t.Fatalf("debits posted = %d, want 1", len(bill.bodies))
			}
			if got := hook.Metrics.Get("chargeback_billing_hook_total", map[string]string{"result": c.metric}); got != 1 {
				t.Fatalf("%s count = %v, want 1", c.metric, got)
			}
		})
	}
}

// TestWalletDebitCombinations: who and what reaches the wallet, as one
// table. "debit" cells call billing once; "decline" cells answer with a
// sentence and call nothing; "refuse" cells are errors and call nothing.
func TestWalletDebitCombinations(t *testing.T) {
	type cell struct {
		name   string
		edit   func(req *settle.Request, hook *BillingHook, lookup *orders)
		want   string // debit | decline | refuse
		detail string // decline sentence or refuse error text
	}
	cases := []cell{
		{"stripe alias of a synced Organization", func(*settle.Request, *BillingHook, *orders) {}, "debit", ""},
		{"gateway named wallet", func(r *settle.Request, _ *BillingHook, _ *orders) { r.Customer.GatewayName = "wallet" }, "debit", ""},
		{"no Organization slug: the customer slug", func(r *settle.Request, _ *BillingHook, o *orders) {
			r.Customer.OrgSlug = nil
			o.ids = map[string]string{"acme-cust": "ord-77"}
		}, "debit", ""},
		{"amount equal to the open balance", func(r *settle.Request, _ *BillingHook, _ *orders) { r.Amount = "12.345000" }, "debit", ""},
		{"a top-up", func(r *settle.Request, _ *BillingHook, _ *orders) { r.Purpose = settle.PurposeCheckout }, "decline",
			"commerce owns the wallet; a top-up is taken by the order service"},
		{"an external customer", func(r *settle.Request, _ *BillingHook, _ *orders) { r.Customer.Kind = "external" }, "decline",
			"only a billed Organization collected through its wallet is debited"},
		{"informational charging", func(r *settle.Request, _ *BillingHook, _ *orders) { r.Customer.Charging = store.ChargingInformational }, "decline",
			"only a billed Organization collected through its wallet is debited"},
		{"paid by transfer", func(r *settle.Request, _ *BillingHook, _ *orders) {
			r.Customer.PaymentMethod = store.PaymentMethodTransfer
		}, "decline",
			"only a billed Organization collected through its wallet is debited"},
		{"another gateway", func(r *settle.Request, _ *BillingHook, _ *orders) { r.Customer.GatewayName = "omantel" }, "decline",
			"only a billed Organization collected through its wallet is debited"},
		{"no statement", func(r *settle.Request, _ *BillingHook, _ *orders) { r.Statement.ID = "" }, "decline",
			"the wallet settles an issued invoice; there is none"},
		{"nothing open", func(r *settle.Request, _ *BillingHook, _ *orders) { r.Statement.Balance = "0.000000" }, "decline",
			"the invoice has no open balance"},
		// A part of the balance is not decided here: the store refuses to write
		// such an attempt (TestIntegrationWalletAttemptRefusesBeforeTheDebit), and
		// an attempt once written is sent as written.
		{"no order behind the Organization", func(_ *settle.Request, _ *BillingHook, o *orders) { o.ids = nil }, "decline",
			"Organization acme was not created by an order, so it has no wallet; the invoice stays open"},
		{"balance not a decimal", func(r *settle.Request, _ *BillingHook, _ *orders) { r.Statement.Balance = "twelve" }, "refuse",
			`statement stmt-0001 balance "twelve": not a decimal amount`},
		{"amount not a decimal", func(r *settle.Request, _ *BillingHook, _ *orders) { r.Amount = "five" }, "refuse", `amount "five" is no positive amount; nothing was sent`},
		{"no order lookup", func(_ *settle.Request, h *BillingHook, _ *orders) { h.Orders = nil }, "refuse", "the wallet debit has no order lookup"},
		{"order lookup fails", func(_ *settle.Request, _ *BillingHook, o *orders) { o.err = errors.New("apiserver down") }, "refuse",
			"order of Organization acme: apiserver down"},
		{"no bearer file", func(_ *settle.Request, h *BillingHook, _ *orders) { h.BearerFile = "" }, "refuse", "the wallet debit has no bearer file"},
		{"bearer file missing", func(_ *settle.Request, h *BillingHook, _ *orders) {
			h.BearerFile = filepath.Join(h.BearerFile, "absent")
		}, "refuse",
			"read the wallet debit bearer"},
		{"bearer file empty", func(_ *settle.Request, h *BillingHook, _ *orders) {
			_ = os.WriteFile(h.BearerFile, []byte(" \n"), 0o600)
		}, "refuse",
			"is empty"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			bill := &billing{answers: []answer{{200, `{"ledger_entry_id":"led-3","duplicate":false}`}}}
			srv := bill.serve(t)
			lookup := &orders{ids: map[string]string{"acme": "ord-77"}}
			hook := &BillingHook{URL: srv.URL, BearerFile: bearerFile(t, "tok"), Orders: lookup, Metrics: metrics.New()}
			req := settle.Request{Statement: issuedStatement(), Customer: walletCustomer(), Purpose: settle.PurposeCollection, IntentID: "att-1"}
			c.edit(&req, hook, lookup)
			res, err := engineAsk(context.Background(), hook, req)
			calls := len(bill.bodies)
			switch c.want {
			case "debit":
				if err != nil || res.Outcome != settle.Settled || res.Reference != "led-3" || calls != 1 {
					t.Fatalf("got %+v, %v after %d calls; want one debit settled as led-3", res, err, calls)
				}
				if bill.bodies[0].OrderID != "ord-77" || bill.bodies[0].AmountMicroOMR != -12345000 {
					t.Fatalf("debit = %+v", bill.bodies[0])
				}
			case "decline":
				if err != nil || res.Outcome != settle.NotApplicable || res.Gateway != "wallet" || res.Detail != c.detail || calls != 0 {
					t.Fatalf("got %+v, %v after %d calls; want declined with %q and no call", res, err, calls, c.detail)
				}
			case "refuse":
				if err == nil || !strings.Contains(err.Error(), c.detail) || calls != 0 {
					t.Fatalf("got %+v, %v after %d calls; want an error saying %q and no call", res, err, calls, c.detail)
				}
			}
		})
	}
}

// TestWalletHasNoCallbackCardOrFeed: the wallet answers synchronously, so
// every other half of the seam is refused with its sentinel.
func TestWalletHasNoCallbackCardOrFeed(t *testing.T) {
	hook := &BillingHook{}
	if _, err := hook.VerifyCallback(httptest.NewRequest(http.MethodPost, "/", strings.NewReader("{}"))); !errors.Is(err, settle.ErrCallbackNotSupported) {
		t.Fatalf("callback err = %v", err)
	}
	if _, err := hook.SetupMethod(context.Background(), settle.SetupRequest{}); !errors.Is(err, settle.ErrMethodSetupNotSupported) {
		t.Fatalf("setup err = %v", err)
	}
	if _, err := hook.ConfirmMethod(context.Background(), settle.MethodConfirmation{}); !errors.Is(err, settle.ErrMethodSetupNotSupported) {
		t.Fatalf("confirm method err = %v", err)
	}
	if _, err := hook.Settlements(context.Background(), time.Time{}, time.Time{}); !errors.Is(err, settle.ErrSettlementsNotSupported) {
		t.Fatalf("settlements err = %v", err)
	}
}

func TestMicroOMR(t *testing.T) {
	cases := []struct {
		in   store.Decimal
		want int64
	}{
		{"0", 0},
		{"", 0},
		{"1", 1000000},
		{"12.345", 12345000},
		{"12.345678", 12345678},
		{"0.000001", 1},
		{"-3.5", -3500000},
		{"7.1234567", 7123456}, // beyond 6 decimals: truncated, never rounded up
	}
	for _, c := range cases {
		got, err := microOMR(c.in)
		if err != nil {
			t.Fatalf("%q: %v", c.in, err)
		}
		if got != c.want {
			t.Fatalf("%q → %d, want %d", c.in, got, c.want)
		}
	}
	if _, err := microOMR("not-a-number"); err == nil {
		t.Fatal("want error for a non-decimal")
	}
	for in, want := range map[int64]string{0: "0.000000", 1: "0.000001", 12345000: "12.345000", -3500000: "-3.500000"} {
		if got := microString(in); got != want {
			t.Fatalf("microString(%d) = %q, want %q", in, got, want)
		}
	}
}

func TestDecide(t *testing.T) {
	cases := []struct {
		profile, override string
		inCluster, want   bool
	}{
		{"sovereign", "", true, true},
		{"sovereign", "", false, false},
		{"operator-central", "", true, false},
		{"operator-central", "true", true, true},
		{"sovereign", "false", true, false},
		{"sovereign", "true", false, false},
	}
	for _, c := range cases {
		got, why := Decide(c.profile, c.override, c.inCluster)
		if got != c.want {
			t.Fatalf("Decide(%q,%q,%v) = %v (%s), want %v", c.profile, c.override, c.inCluster, got, why, c.want)
		}
	}
}
