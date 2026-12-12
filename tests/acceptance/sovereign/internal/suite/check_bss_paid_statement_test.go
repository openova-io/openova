package suite

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// paidWorld is an engine with the wallet of one order behind it: it rates the
// 24 hours of focus.vm.s6.large of the bill at the price the check posts, and
// on issue settles the whole open balance from the wallet or declines.
type paidWorld struct {
	mu sync.Mutex
	// the world
	credit         int64  // micro-OMR in the wallet
	decline        string // the engine's decline sentence; "-" is none
	orgErr, noFQDN bool
	slug, method   string
	charging, gw   string
	storeCode      int
	runEmpty       bool
	zeroTotal      bool
	debitOnDecline bool
	payOnDecline   bool
	stayIssued     bool
	noPayment      bool
	handPay        bool // the debited invoice is booked as a transfer recorded by hand
	byIntent       bool // the debit is booked by a collection intent after the decline, not by the issue
	oldDebit       bool // the wallet lists a debit of the period from before the check
	ref, reason    string
	creditNotMoved bool
	deleteCode     int
	payExtra       int64 // micro-OMR the payment books over the debit
	debitExtra     int64 // baisa the wallet's debit lists over what it took
	// what happened
	start                        int64 // the wallet's credit before the check
	status                       string
	price, total, credited, paid int64
	payments, audit, entries     []string
	upload                       string
	deletes, cancels             int
	bad                          []string
}

func dec(v int64) string { return fmt.Sprintf("%d.%06d", v/1_000_000, v%1_000_000) }

// floorDiv divides rounding down, as billing lists a wallet entry.
func floorDiv(a, b int64) int64 {
	q := a / b
	if a%b != 0 && (a < 0) != (b < 0) {
		q--
	}
	return q
}

// walletRow is a wallet entry as billing lists it, of micro-OMR v.
func walletRow(id, reason string, v int64) string {
	return fmt.Sprintf(`{"id":%q,"amount_omr":%d,"amount_baisa":%d,"reason":%q,"order_id":"ord-1","created_at":"2027-02-10T09:00:00Z"}`, id, floorDiv(v, 1_000_000), floorDiv(v, 1_000), reason)
}

func (w *paidWorld) engine(rw http.ResponseWriter, r *http.Request) {
	w.mu.Lock()
	defer w.mu.Unlock()
	var in map[string]any
	if r.Method == http.MethodPost && !strings.HasSuffix(r.URL.Path, "/usage/import") && r.Body != nil {
		d := json.NewDecoder(r.Body)
		d.UseNumber()
		_ = d.Decode(&in)
	}
	answer := func(code int, body string) {
		rw.Header().Set("Content-Type", "application/json")
		rw.WriteHeader(code)
		_, _ = io.WriteString(rw, body)
	}
	switch key := r.Method + " " + r.URL.Path; key {
	case "GET /api/v1/me":
		answer(200, `{"email":"owner@sov.test","scopes":["sovereign"]}`)
	case "GET /api/v1/customers":
		answer(200, fmt.Sprintf(`{"customers":[{"id":"c0","org_slug":null},{"id":"c1","org_slug":%q,"charging":%q,"payment_method":%q,"gateway_name":%q}]}`, w.slug, w.charging, w.method, w.gw))
	case "POST /api/v1/pricebooks":
		divisor, _ := in["annual_divisor"].(json.Number)
		if n, _ := divisor.Int64(); n <= 0 || in["currency"] != "OMR" || !strings.HasPrefix(fmt.Sprint(in["name"]), "bss-g07-") {
			answer(400, `{"error":"annual_divisor must be positive"}`)
			return
		}
		answer(201, `{"id":"b1"}`)
	case "POST /api/v1/pricebooks/b1/items":
		p, err := strconv.ParseInt(fmt.Sprint(in["unit_price"]), 10, 64)
		if err != nil || in["sku"] != "focus.vm.s6.large" || in["unit"] != "Hours" {
			answer(400, `{"error":"bad item"}`)
			return
		}
		w.price = p
		answer(201, `{}`)
	case "POST /api/v1/customers/c1/sources":
		if in["kind"] != "file" || in["price_book_id"] != "b1" {
			answer(400, `{"error":"bad source"}`)
			return
		}
		answer(201, `{"id":"s1"}`)
	case "POST /api/v1/sources/s1/usage/import":
		f, _, err := r.FormFile("file")
		if err != nil {
			answer(400, `{"error":"no file"}`)
			return
		}
		raw, _ := io.ReadAll(f)
		w.upload = string(raw)
		answer(200, `{"source_id":"s1","file":"focus-1.0.csv","rows":11,"written":10,"skipped":1,"skipped_reasons":{"no-quantity":1}}`)
	case "POST /api/v1/statements/run":
		if in["period"] != "2027-02" || in["customer_id"] != "c1" || w.runEmpty {
			answer(200, `{"results":[]}`)
			return
		}
		if !w.zeroTotal {
			w.total = 24 * w.price * 1_000_000
		}
		w.status = "draft"
		answer(200, `{"results":[{"statement_id":"st1"}]}`)
	case "POST /api/v1/statements/st1/issue":
		status, bal := "issued", w.total-w.credited-w.paid
		switch {
		case bal <= 0:
			status = "paid"
		case bal > w.credit:
			if w.decline != "-" {
				w.audit = append(w.audit, fmt.Sprintf(`{"action":"statement.settlement.declined","details":{"statement_id":"st1","gateway":"wallet","detail":%q}}`, w.decline))
			}
			if w.debitOnDecline {
				w.credit -= 1_000
			}
			if w.payOnDecline {
				w.payments = append(w.payments, `{"amount":1.000000,"method":"gateway","reference":"wle-0","status":"received","gateway":"wallet"}`)
			}
		case w.stayIssued:
		default:
			if !w.creditNotMoved {
				w.credit -= bal
			}
			w.paid += bal
			w.entries = append(w.entries, walletRow("wle-1", w.reason, -bal-w.debitExtra*1_000))
			switch {
			case w.noPayment:
			case w.handPay:
				w.payments = append(w.payments, fmt.Sprintf(`{"amount":%s,"method":"transfer","reference":"TRF-1","status":"received","gateway":"manual"}`, dec(bal)))
			default:
				// the engine's one booking function books billing's debit;
				// its caller shows only in who recorded it and the intent.
				by, trigger := `"recorded_by":"gateway:wallet"`, "issue"
				if w.byIntent {
					by, trigger = `"recorded_by":"owner@sov.test","intent_id":"pi-1"`, "intent"
				}
				w.payments = append(w.payments, fmt.Sprintf(`{"amount":%s,"method":"gateway","reference":%q,"status":"received","gateway":"wallet",%s}`, dec(bal+w.payExtra), w.ref, by))
				w.audit = append(w.audit, fmt.Sprintf(`{"action":"statement.settlement.booked","details":{"statement_id":"st1","gateway":"wallet","trigger":%q,"reference":%q}}`, trigger, w.ref))
			}
			status, bal = "paid", 0
		}
		w.status = status
		answer(200, w.statement(bal))
	case "GET /api/v1/statements/st1":
		answer(200, w.statement(w.total-w.credited-w.paid))
	case "POST /api/v1/statements/st1/cancel":
		if w.status == "paid" || in["reason"] == "" {
			answer(409, `{"error":"a paid invoice cannot be cancelled"}`)
			return
		}
		w.status = "cancelled"
		w.cancels++
		answer(200, w.statement(0))
	case "GET /api/v1/statements/st1/payments":
		answer(200, `{"payments":[`+strings.Join(w.payments, ",")+`]}`)
	case "GET /api/v1/customers/c1/audit":
		answer(200, `{"entries":[{"action":"statement.issued","details":{"statement_id":"st1"}}`+strings.Repeat(",", min(1, len(w.audit)))+strings.Join(w.audit, ",")+`]}`)
	case "POST /api/v1/statements/st1/credit-notes":
		amount, _ := in["amount"].(json.Number)
		m, err := micro(amount)
		if err != nil || m <= 0 || in["reason"] == "" {
			answer(400, `{"error":"bad credit note"}`)
			return
		}
		w.credited += m
		answer(201, `{"id":"cn1"}`)
	case "DELETE /api/v1/sources/s1", "DELETE /api/v1/pricebooks/b1":
		w.deletes++
		if w.deleteCode != 0 {
			answer(w.deleteCode, `{"error":"in use"}`)
			return
		}
		rw.WriteHeader(http.StatusNoContent)
	default:
		w.bad = append(w.bad, key)
		answer(404, `{"error":"not found"}`)
	}
}

// statement is the statement as the engine answers it, with open balance bal
// (the engine omits a zero balance).
func (w *paidWorld) statement(bal int64) string {
	balance := ""
	if bal != 0 && w.status != "cancelled" {
		balance = `,"balance":` + dec(bal)
	}
	return fmt.Sprintf(`{"id":"st1","status":%q,"total":%s%s}`, w.status, dec(w.total), balance)
}

func (w *paidWorld) store(rw http.ResponseWriter, r *http.Request) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if r.URL.Path != "/api/billing/balance" || r.Header.Get("Authorization") != "Bearer tok-1" || w.storeCode != 0 {
		rw.WriteHeader(max(w.storeCode, http.StatusUnauthorized))
		return
	}
	rows := []string{walletRow("top-1", "promo:WELCOME", w.start)}
	if w.oldDebit {
		rows = append(rows, walletRow("wle-0", "usage:chargeback:2027-02", -1_000))
	}
	rows = append(rows, w.entries...)
	_, _ = fmt.Fprintf(rw, `{"credit_omr":%d,"credit_baisa":%d,"credit_micro":%d,"entries":[%s]}`, floorDiv(w.credit, 1_000_000), floorDiv(w.credit, 1_000), w.credit, strings.Join(rows, ","))
}

func (w *paidWorld) run(t *testing.T) (CheckResult, []*Step) {
	t.Helper()
	eng := httptest.NewServer(http.HandlerFunc(w.engine))
	t.Cleanup(eng.Close)
	sf := httptest.NewServer(http.HandlerFunc(w.store))
	t.Cleanup(sf.Close)
	c := paidStatementCheck{
		kubectl: func(_ kube.Region, _ context.Context, _ io.Reader, args ...string) ([]byte, error) {
			if strings.Contains(strings.Join(args, " "), "get deploy chargeback") {
				return []byte("owner@sov.test"), nil
			}
			return nil, fmt.Errorf("unexpected kubectl %v", args)
		},
		forward: func(_ context.Context, _ kube.Region, ns, svc string, port int) (string, func(), error) {
			if ns != "chargeback" || svc != "chargeback" || port != 8080 {
				return "", nil, fmt.Errorf("a forward to %s/%s:%d", ns, svc, port)
			}
			return strings.TrimPrefix(eng.URL, "http://"), func() {}, nil
		},
		http:  http.DefaultClient,
		store: http.DefaultClient,
		org: func(context.Context, *CheckContext, StepRecorder) (OnboardResult, error) {
			if w.orgErr {
				return OnboardResult{}, errors.New("PIN mail never arrived")
			}
			return OnboardResult{OrgSlug: "acme", OrderID: "ord-1", Token: "tok-1"}, nil
		},
		storefront: func(*CheckContext) string {
			if w.noFQDN {
				return ""
			}
			return sf.URL
		},
		now: func() time.Time { return time.Date(2027, 2, 10, 9, 0, 0, 0, time.UTC) },
	}
	r := &runner{out: io.Discard, run: &Run{Mode: "run"}}
	cc := &CheckContext{Regions: []kube.Region{{ID: "region-a"}}}
	r.runChecks(context.Background(), &Manifest{Checks: []ManifestCheck{entry(paidStatementID, StateExpectedFail)}}, []Check{c}, cc, true)
	return r.run.Checks[0], r.run.Steps
}

func TestPaidStatementCheck(t *testing.T) {
	const decline72 = "the wallet holds 50.500000 OMR, less than the open balance of 72.000000 OMR; nothing was debited and the invoice stays open"
	for _, c := range []struct {
		name             string
		w                *paidWorld
		want             string // "" is PASS
		deletes, cancels int
		left             int64 // micro-OMR in the wallet at the end
	}{
		{"a wallet of 50.5 OMR pays the invoice credited down to 1 OMR", &paidWorld{}, "", 2, 0, 49_500_000},
		{"declined at issue, the debit booked by a collection intent is the wallet's payment", &paidWorld{byIntent: true}, "", 2, 0, 49_500_000},
		{"a wallet under 1 OMR pays its whole baisa", &paidWorld{credit: 500_400, decline: "the wallet holds 0.500400 OMR, less than the open balance of 24.000000 OMR; nothing was debited and the invoice stays open"}, "", 2, 0, 400},
		{"a debit of the period from before the check is not the invoice's", &paidWorld{oldDebit: true}, "", 2, 0, 49_500_000},
		{"the onboarding fails", &paidWorld{orgErr: true}, "the onboarding journey: PIN mail never arrived", 0, 0, 50_500_000},
		{"the run knows no Sovereign", &paidWorld{noFQDN: true}, "knows no Sovereign FQDN", 0, 0, 50_500_000},
		{"no customer of the Organization", &paidWorld{slug: "other"}, "lists 2 customers and none of Organization acme", 0, 0, 50_500_000},
		{"the customer pays by invoice", &paidWorld{method: "invoice"}, `payment method "invoice"`, 0, 0, 50_500_000},
		{"the customer is not billed", &paidWorld{charging: "informational"}, `is charging "informational"`, 0, 0, 50_500_000},
		{"the customer pays through another gateway", &paidWorld{gw: "paypal"}, `gateway "paypal"`, 0, 0, 50_500_000},
		{"the stripe alias pays the invoice", &paidWorld{gw: "stripe"}, "", 2, 0, 49_500_000},
		{"the wallet is empty", &paidWorld{credit: 999}, "the wallet holds 0.000999 OMR; want at least 0.001 OMR", 0, 0, 999},
		{"the storefront refuses the token", &paidWorld{storeCode: http.StatusUnauthorized}, "/api/billing/balance answered 401", 0, 0, 50_500_000},
		{"the run makes no statement", &paidWorld{runEmpty: true}, "answered 0 results", 2, 0, 50_500_000},
		{"the invoice rates nothing", &paidWorld{zeroTotal: true}, "is paid with an open balance of 0.000000 OMR; want issued", 2, 0, 50_500_000},
		{"the decline is not audited", &paidWorld{decline: "-"}, "declines statement st1 with []", 2, 1, 50_500_000},
		{"the decline names other amounts", &paidWorld{decline: strings.Replace(decline72, "72.000000", "71.000000", 1)}, "want once", 2, 1, 50_500_000},
		{"the declined invoice debits the wallet", &paidWorld{debitOnDecline: true}, "the wallet holds 50.499000 OMR after the declined settlement", 2, 1, 50_499_000},
		{"the declined invoice books a payment", &paidWorld{payOnDecline: true}, "larger than the wallet has 1 payments; want none", 2, 0, 50_500_000},
		{"the credited invoice stays open", &paidWorld{stayIssued: true}, "is issued with an open balance of 1.000000 OMR after the wallet settled it", 2, 1, 50_500_000},
		{"the settlement books no payment", &paidWorld{noPayment: true}, "has 0 wallet payments whose reference is billing's debit wle-1, among 0 payments", 2, 0, 49_500_000},
		{"the payment books another amount", &paidWorld{payExtra: 1_000}, "the wallet payment of statement st1 is 1.001000 OMR", 2, 0, 49_500_000},
		{"the payment names no wallet entry", &paidWorld{ref: "-"}, "has 0 wallet payments whose reference is billing's debit wle-1, among 1 payments", 2, 0, 49_500_000},
		{"a wallet label with another reference is not the wallet's", &paidWorld{ref: "TRF-1"}, "has 0 wallet payments whose reference is billing's debit wle-1, among 1 payments", 2, 0, 49_500_000},
		{"a payment recorded by hand is not the wallet's", &paidWorld{handPay: true}, "has 0 wallet payments whose reference is billing's debit wle-1, among 1 payments", 2, 0, 49_500_000},
		{"the wallet entry has another reason", &paidWorld{reason: "usage:chargeback:2027-01"}, `lists 0 new entries with reason "usage:chargeback:2027-02"`, 2, 0, 49_500_000},
		{"the wallet's debit lists another amount", &paidWorld{debitExtra: 1}, "the wallet's debit wle-1 is -1001 baisa; want -1000", 2, 0, 49_500_000},
		{"the wallet keeps its credit", &paidWorld{creditNotMoved: true}, "the wallet holds 50.500000 OMR after paying 1.000000 OMR; want 49.500000 OMR", 2, 0, 50_500_000},
		{"the delete is refused", &paidWorld{deleteCode: http.StatusConflict}, "DELETE /api/v1/sources/s1 answered 409", 2, 0, 49_500_000},
	} {
		w := c.w
		if w.credit == 0 {
			w.credit = 50_500_000
		}
		w.start = w.credit
		if w.decline == "" {
			w.decline = decline72
		}
		if w.slug == "" {
			w.slug = "acme"
		}
		if w.method == "" {
			w.method = "gateway"
		}
		if w.charging == "" {
			w.charging = "billed"
		}
		if w.gw == "" {
			w.gw = "wallet"
		}
		switch w.ref {
		case "":
			w.ref = "wle-1"
		case "-":
			w.ref = ""
		}
		if w.reason == "" {
			w.reason = "usage:chargeback:2027-02"
		}
		got, steps := w.run(t)
		if (c.want == "") != (got.Status == Pass) || !strings.Contains(got.Reason, c.want) {
			t.Errorf("%s: %s %q; want a reason that holds %q (empty: PASS)", c.name, got.Status, got.Reason, c.want)
		}
		if w.deletes != c.deletes || w.cancels != c.cancels || w.credit != c.left {
			t.Errorf("%s: %d deletes, %d cancels and %d micro-OMR left; want %d, %d and %d", c.name, w.deletes, w.cancels, w.credit, c.deletes, c.cancels, c.left)
		}
		if len(w.bad) > 0 {
			t.Errorf("%s: requests the engine does not serve: %v", c.name, w.bad)
		}
		if c.deletes > 0 && !slices.ContainsFunc(steps, func(s *Step) bool { return s.ID == paidStatementID+".5" }) {
			t.Errorf("%s: no step %s.5 records the delete", c.name, paidStatementID)
		}
		if c.deletes > 0 && !c.w.runEmpty && (!strings.Contains(w.upload, "2027-02-01") || strings.Contains(w.upload, "2026-11-01")) {
			t.Errorf("%s: the bill was not moved into February 2027", c.name)
		}
	}
}
