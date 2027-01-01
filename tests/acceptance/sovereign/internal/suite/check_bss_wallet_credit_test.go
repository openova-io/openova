package suite

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/api"
	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// walletWorld is an engine, a storefront and a console behind one customer:
// the engine rates the 24 hours of the bill at the price the check posts and
// issues the invoice, the storefront credits the wallet with the voucher on a
// checkout paid from credit, and once the wallet holds the invoice's open
// balance the engine's collection settles it, as the chargeback consumer of
// billing's credit event does.
type walletWorld struct {
	mu sync.Mutex
	// the world
	start, credit int64 // micro-OMR in the wallet before the check and now
	orderBaisa    int64 // what the second order costs
	stayOpen      bool  // nobody collects the invoice after the credit
	drift         int64 // micro-OMR the collection takes over the invoice
	payRef        string
	otherOpen     bool // the customer has an older overdue invoice
	onPage        bool // the checkout answers a payment page
	leftNS        bool // the namespace of the second Organization stays
	noAPI         bool
	cheap         bool   // the engine rates 10 hours, not 24: the invoice is smaller than the wallet
	early         bool   // the issue takes 1 OMR from the wallet
	prepaid       bool   // the invoice has a payment when it is issued
	oldDebit      bool   // the wallet lists an older debit with the reason of the invoice's month
	debitOff      int64  // micro-OMR the wallet's debit lists over the invoice
	payOff        int64  // micro-OMR the wallet payment lists under the invoice
	customers     string // the engine's customer list; empty is acme billed by the wallet
	twoDebits     bool   // the collection lists a second debit with the invoice's reason
	twoPays       bool   // the collection books a second wallet payment of billing's debit
	// what happened
	price, total, voucher                int64
	status, upload                       string
	checkedOut                           bool
	payments, entries                    []string
	deletes, cancels                     int
	orgDeletes, platformDeletes, revokes int
	bad                                  []string
}

func (w *walletWorld) answer(rw http.ResponseWriter, code int, body string) {
	rw.Header().Set("Content-Type", "application/json")
	rw.WriteHeader(code)
	_, _ = io.WriteString(rw, body)
}

func decodeBody(r *http.Request) map[string]any {
	var in map[string]any
	if r.Method == http.MethodPost && !strings.HasSuffix(r.URL.Path, "/usage/import") && r.Body != nil {
		d := json.NewDecoder(r.Body)
		d.UseNumber()
		_ = d.Decode(&in)
	}
	return in
}

// open is the invoice's open balance.
func (w *walletWorld) open() int64 {
	if w.status == "issued" {
		return w.total
	}
	return 0
}

// collect is the engine's collection of the open invoice after the credit:
// it settles the invoice only when the wallet holds all of it.
func (w *walletWorld) collect() {
	open := w.open()
	if !w.checkedOut || w.stayOpen || open == 0 || w.credit < open {
		return
	}
	w.credit -= open + w.drift
	w.entries = append(w.entries, walletRow("wle-9", "usage:chargeback:2027-01", -open-w.debitOff))
	w.payments = append(w.payments, fmt.Sprintf(`{"amount":%s,"method":"gateway","reference":%q,"status":"received","gateway":"wallet"}`, dec(open-w.payOff), w.payRef))
	if w.twoDebits {
		w.entries = append(w.entries, walletRow("wle-10", "usage:chargeback:2027-01", -open))
	}
	if w.twoPays {
		w.payments = append(w.payments, fmt.Sprintf(`{"amount":%s,"method":"gateway","reference":%q,"status":"received","gateway":"wallet"}`, dec(open), w.payRef))
	}
	w.status = "paid"
}

func (w *walletWorld) statement() string {
	balance := ""
	if open := w.open(); open != 0 {
		balance = `,"balance":` + dec(open)
	}
	return fmt.Sprintf(`{"id":"st1","status":%q,"total":%s%s}`, w.status, dec(w.total), balance)
}

func (w *walletWorld) engine(rw http.ResponseWriter, r *http.Request) {
	w.mu.Lock()
	defer w.mu.Unlock()
	in := decodeBody(r)
	switch key := r.Method + " " + r.URL.Path; key {
	case "GET /api/v1/me":
		w.answer(rw, 200, `{"email":"owner@sov.test","scopes":["sovereign"]}`)
	case "GET /api/v1/customers":
		if w.customers != "" {
			w.answer(rw, 200, w.customers)
			return
		}
		w.answer(rw, 200, `{"customers":[{"id":"c0","org_slug":null},{"id":"c1","org_slug":"acme","charging":"billed","payment_method":"gateway","gateway_name":"wallet"}]}`)
	case "POST /api/v1/pricebooks":
		if in["currency"] != "OMR" || !strings.HasPrefix(fmt.Sprint(in["name"]), "bss-g14-") {
			w.answer(rw, 400, `{"error":"bad price book"}`)
			return
		}
		w.answer(rw, 201, `{"id":"b1"}`)
	case "POST /api/v1/pricebooks/b1/items":
		p, err := strconv.ParseInt(fmt.Sprint(in["unit_price"]), 10, 64)
		if err != nil || in["sku"] != "focus.vm.s6.large" || in["unit"] != "Hours" {
			w.answer(rw, 400, `{"error":"bad item"}`)
			return
		}
		w.price = p
		w.answer(rw, 201, `{}`)
	case "POST /api/v1/customers/c1/sources":
		if in["kind"] != "file" || in["price_book_id"] != "b1" {
			w.answer(rw, 400, `{"error":"bad source"}`)
			return
		}
		w.answer(rw, 201, `{"id":"s1"}`)
	case "POST /api/v1/sources/s1/usage/import":
		f, _, err := r.FormFile("file")
		if err != nil {
			w.answer(rw, 400, `{"error":"no file"}`)
			return
		}
		raw, _ := io.ReadAll(f)
		w.upload = string(raw)
		w.answer(rw, 200, `{"source_id":"s1","file":"focus-1.0.csv","rows":11,"written":10,"skipped":1,"skipped_reasons":{"no-quantity":1}}`)
	case "POST /api/v1/statements/run":
		if in["period"] != "2027-01" || in["customer_id"] != "c1" {
			w.answer(rw, 200, `{"results":[]}`)
			return
		}
		hours := int64(24)
		if w.cheap {
			hours = 10
		}
		w.total, w.status = hours*w.price*1_000_000, "draft"
		w.answer(rw, 200, `{"results":[{"statement_id":"st1"}]}`)
	case "POST /api/v1/statements/st1/issue":
		w.status = "issued" // the wallet holds less than the invoice: nothing is settled
		if w.early {
			w.credit -= 1_000_000
		}
		if w.prepaid {
			w.payments = append(w.payments, fmt.Sprintf(`{"amount":%s,"method":"transfer","reference":"TRF-0","status":"received"}`, dec(1_000_000)))
		}
		w.answer(rw, 200, w.statement())
	case "GET /api/v1/statements/st1":
		w.collect()
		w.answer(rw, 200, w.statement())
	case "GET /api/v1/statements/st1/payments":
		w.answer(rw, 200, `{"payments":[`+strings.Join(w.payments, ",")+`]}`)
	case "GET /api/v1/customers/c1/statements":
		other := ""
		if w.otherOpen {
			other = `,{"id":"st0","status":"overdue","period_start":"2026-12-01"}`
		}
		w.answer(rw, 200, fmt.Sprintf(`{"statements":[{"id":"st1","status":%q,"period_start":"2027-01-01"},{"id":"st-1","status":"paid","period_start":"2026-11-01"}%s]}`, w.status, other))
	case "POST /api/v1/statements/st1/cancel":
		if w.status == "paid" || in["reason"] == "" {
			w.answer(rw, 409, `{"error":"a paid invoice cannot be cancelled"}`)
			return
		}
		w.status = "cancelled"
		w.cancels++
		w.answer(rw, 200, w.statement())
	case "DELETE /api/v1/sources/s1", "DELETE /api/v1/pricebooks/b1":
		w.deletes++
		rw.WriteHeader(http.StatusNoContent)
	default:
		w.bad = append(w.bad, "engine "+key)
		w.answer(rw, 404, `{"error":"not found"}`)
	}
}

// site is the storefront under /api and the console's API under /api/v1.
func (w *walletWorld) site(rw http.ResponseWriter, r *http.Request) {
	w.mu.Lock()
	defer w.mu.Unlock()
	in := decodeBody(r)
	key := r.Method + " " + r.URL.Path
	if strings.HasPrefix(r.URL.Path, "/api/v1/") {
		if c, err := r.Cookie("catalyst_session"); err != nil || c.Value != "s" {
			w.answer(rw, 401, `{"error":"no session"}`)
			return
		}
	} else if key == "GET /order-domains.json" {
		w.answer(rw, 200, `{"domains":["first.example","second.example"]}`)
		return
	} else if r.Header.Get("Authorization") != "Bearer tok-1" {
		w.answer(rw, 401, `{"error":"no token"}`)
		return
	}
	switch key {
	case "GET /api/billing/balance":
		rows := []string{walletRow("top-1", "promo:WELCOME", w.start)}
		if w.oldDebit {
			rows = append(rows, walletRow("wle-0", "usage:chargeback:2027-01", -1_000_000))
		}
		rows = append(rows, w.entries...)
		_, _ = fmt.Fprintf(rw, `{"credit_omr":%d,"credit_baisa":%d,"credit_micro":%d,"entries":[%s]}`, floorDiv(w.credit, 1_000_000), floorDiv(w.credit, 1_000), w.credit, strings.Join(rows, ","))
	case "POST /api/v1/org/billing/vouchers/issue":
		num, _ := in["credit_omr"].(json.Number)
		n, err := num.Int64()
		if err != nil || in["max_redemptions"] != json.Number("1") || in["plan_tier"] != "plan-s" {
			w.answer(rw, 400, `{"error":"bad voucher"}`)
			return
		}
		w.voucher = n
		w.answer(rw, 201, `{"code":"G14CODE1"}`)
	case "POST /api/tenant/orgs":
		if in["slug"] != "g14-t1" || in["defer_launch"] != true || in["parent_domain"] != "first.example" {
			w.answer(rw, 400, `{"error":"bad organization"}`)
			return
		}
		w.answer(rw, 201, `{"id":"o2","slug":"g14-t1","status":"pending"}`)
	case "POST /api/billing/quote":
		w.answer(rw, 200, fmt.Sprintf(`{"amount_baisa":%d,"currency":"OMR"}`, w.orderBaisa))
	case "POST /api/billing/checkout":
		if in["promo_code"] != "G14CODE1" || in["tenant_id"] != "o2" || in["besides_order"] != "ord-1" {
			w.answer(rw, 400, `{"error":"bad checkout"}`)
			return
		}
		if w.onPage {
			w.answer(rw, 200, fmt.Sprintf(`{"order_id":"ord-2","paid_by_credit":false,"session_url":"https://pay.test/s","amount_baisa":%d}`, w.orderBaisa))
			return
		}
		w.credit += w.voucher*1_000_000 - w.orderBaisa*1_000
		w.entries = append(w.entries, walletRow("promo-2", "promo:G14CODE1", w.voucher*1_000_000), walletRow("ord-2", "order:ord-2", -w.orderBaisa*1_000))
		w.checkedOut = true
		w.answer(rw, 200, fmt.Sprintf(`{"order_id":"ord-2","paid_by_credit":true,"amount_baisa":%d}`, w.orderBaisa))
	case "DELETE /api/tenant/orgs/o2":
		w.orgDeletes++
		rw.WriteHeader(http.StatusNoContent)
	case "DELETE /api/v1/organizations/o2":
		w.platformDeletes++
		rw.WriteHeader(http.StatusNoContent)
	case "DELETE /api/v1/org/billing/vouchers/revoke/G14CODE1":
		w.revokes++
		rw.WriteHeader(http.StatusNoContent)
	default:
		w.bad = append(w.bad, "site "+key)
		w.answer(rw, 404, `{"error":"not found"}`)
	}
}

func (w *walletWorld) run(t *testing.T) CheckResult {
	t.Helper()
	eng := httptest.NewServer(http.HandlerFunc(w.engine))
	t.Cleanup(eng.Close)
	site := httptest.NewServer(http.HandlerFunc(w.site))
	t.Cleanup(site.Close)
	kubectl := func(_ kube.Region, _ context.Context, _ io.Reader, args ...string) ([]byte, error) {
		switch joined := strings.Join(args, " "); {
		case strings.Contains(joined, "get deploy chargeback"):
			return []byte("owner@sov.test"), nil
		case strings.Contains(joined, "get organizations.orgs.openova.io"):
			return []byte(`{"items":[]}`), nil
		case strings.Contains(joined, "get namespace g14-t1"):
			if w.leftNS {
				return []byte("namespace/g14-t1"), nil
			}
			return nil, nil
		}
		return nil, fmt.Errorf("unexpected kubectl %v", args)
	}
	c := walletCreditCheck{
		kubectl: kubectl,
		forward: func(_ context.Context, _ kube.Region, ns, svc string, port int) (string, func(), error) {
			if ns != "chargeback" || svc != "chargeback" || port != 8080 {
				return "", nil, fmt.Errorf("a forward to %s/%s:%d", ns, svc, port)
			}
			return strings.TrimPrefix(eng.URL, "http://"), func() {}, nil
		},
		http:  http.DefaultClient,
		store: http.DefaultClient,
		org: func(context.Context, *CheckContext, StepRecorder) (OnboardResult, error) {
			return OnboardResult{OrgSlug: "acme", OrderID: "ord-1", Token: "tok-1", PlanID: "plan-s", AppID: "ghost", PackageSKU: "plan.s", AmountBaisa: 29_000}, nil
		},
		storefront: func(*CheckContext) string { return site.URL },
		now:        func() time.Time { return time.Date(2027, 2, 10, 9, 0, 0, 0, time.UTC) },
		o:          onboarding{kubectl: kubectl, waits: onboardWaits{gone: 50 * time.Millisecond, every: 5 * time.Millisecond}, tag: func() string { return "T1" }},
		wait:       100 * time.Millisecond,
		every:      5 * time.Millisecond,
	}
	cc := &CheckContext{RunIn: RunInCloud, Regions: []kube.Region{{ID: "region-a"}}}
	if !w.noAPI {
		cc.API = api.New(site.URL, "s")
	}
	atEnd = nil
	r := &runner{out: io.Discard, run: &Run{Mode: "run"}}
	r.runChecks(context.Background(), &Manifest{Checks: []ManifestCheck{entry(walletCreditID, StateExpectedFail)}}, []Check{c}, cc, true)
	r.runAtEnd(context.Background())
	return r.run.Checks[0]
}

func TestWalletCreditCheck(t *testing.T) {
	for _, c := range []struct {
		name                  string
		w                     *walletWorld
		want                  string // "" is PASS
		cancels, orgs, revoke int
		left                  int64 // micro-OMR in the wallet at the end
	}{
		{"the credited wallet pays the open invoice at once", &walletWorld{}, "", 0, 1, 1, 50_500_000},
		{"the invoice stays open after the credit", &walletWorld{stayOpen: true}, "the invoice is not paid after the wallet was credited: timed out", 1, 1, 1, 122_500_000},
		{"the collection takes more than the invoice", &walletWorld{drift: 1_000}, "the wallet holds 50.499000 OMR; want 50.500000 OMR", 0, 1, 1, 50_499_000},
		{"the payment names another reference than billing's debit", &walletWorld{payRef: "TRF-1"}, "has 0 wallet payments whose reference is billing's debit wle-9, among 1 payments", 0, 1, 1, 50_500_000},
		{"another open invoice would take the credit", &walletWorld{otherOpen: true}, "has other open invoices st0 (overdue, 2026-12-01)", 1, 0, 0, 50_500_000},
		{"the second order costs more than the voucher leaves", &walletWorld{orderBaisa: 90_000}, "less than the invoice's 72.000000 OMR", 1, 1, 1, 61_500_000},
		{"the checkout asks for a payment page", &walletWorld{onPage: true}, "want an order paid from credit and no payment page", 1, 1, 1, 50_500_000},
		{"the run has no console session", &walletWorld{noAPI: true}, "no console session", 1, 0, 0, 50_500_000},
		{"the second Organization's namespace stays", &walletWorld{leftNS: true}, "the Organization g14-t1 is not gone after 50ms: left Namespace g14-t1 in region-a", 0, 1, 1, 50_500_000},
		{"the invoice is smaller than the wallet", &walletWorld{cheap: true}, "want issued and more than the wallet's 50.500000 OMR", 1, 0, 0, 50_500_000},
		{"the issue takes from the wallet", &walletWorld{early: true}, "the wallet holds 49.500000 OMR after the invoice was issued", 1, 0, 0, 49_500_000},
		{"the invoice is partly paid when it is issued", &walletWorld{prepaid: true}, "statement st1 larger than the wallet has 1 payments; want none", 0, 0, 0, 50_500_000},
		{"an older debit of the month is not the new one", &walletWorld{oldDebit: true}, "", 0, 1, 1, 50_500_000},
		{"the wallet's debit is more than the invoice", &walletWorld{debitOff: 1_000}, "the wallet's debit wle-9 is -72001 baisa; want -72000", 0, 1, 1, 50_500_000},
		{"the wallet payment is less than the invoice", &walletWorld{payOff: 1_000}, "the wallet payment of statement st1 is 71.999000 OMR; want 72.000000 OMR", 0, 1, 1, 50_500_000},
		{"the collection lists two debits of the month", &walletWorld{twoDebits: true}, `the wallet lists 2 new entries with reason "usage:chargeback:2027-01" after the invoice was paid; want the one debit of 72.000000 OMR`, 0, 1, 1, 50_500_000},
		{"the invoice has two wallet payments of billing's debit", &walletWorld{twoPays: true}, "statement st1 has 2 wallet payments whose reference is billing's debit wle-9, among 2 payments; want exactly one", 0, 1, 1, 50_500_000},
		{"the customer pays by the wallet's alias stripe", &walletWorld{customers: walletCustomers("billed", "gateway", "stripe")}, "", 0, 1, 1, 50_500_000},
	} {
		t.Run(c.name, func(t *testing.T) {
			w := c.w
			w.start, w.credit = 50_500_000, 50_500_000
			if w.orderBaisa == 0 {
				w.orderBaisa = 29_000
			}
			if w.payRef == "" {
				w.payRef = "wle-9"
			}
			got := w.run(t)
			if (c.want == "") != (got.Status == Pass) || !strings.Contains(got.Reason, c.want) {
				t.Errorf("%s %q; want a reason that holds %q (empty: PASS)", got.Status, got.Reason, c.want)
			}
			if w.deletes != 2 || w.cancels != c.cancels || w.credit != c.left {
				t.Errorf("%d deletes, %d cancels and %d micro-OMR left; want 2, %d and %d", w.deletes, w.cancels, w.credit, c.cancels, c.left)
			}
			if w.orgDeletes != c.orgs || w.platformDeletes != c.orgs || w.revokes != c.revoke {
				t.Errorf("the owner deleted %d, the platform %d Organizations and %d vouchers were revoked; want %d, %d and %d", w.orgDeletes, w.platformDeletes, w.revokes, c.orgs, c.orgs, c.revoke)
			}
			if c.revoke > 0 && w.voucher != 101 {
				t.Errorf("the voucher is worth %d OMR; want 101, the order's 29 and the invoice's 72", w.voucher)
			}
			if !strings.Contains(w.upload, "2027-01-01") {
				t.Errorf("the bill was not moved into January 2027")
			}
			if len(w.bad) > 0 {
				t.Errorf("requests nobody serves: %v", w.bad)
			}
		})
	}
}

// walletCustomers is the engine's customer list with an unlinked customer and
// acme's customer charging, paying and through the gateway given.
func walletCustomers(charging, method, gateway string) string {
	return fmt.Sprintf(`{"customers":[{"id":"c0","org_slug":null},{"id":"c1","org_slug":"acme","charging":%q,"payment_method":%q,"gateway_name":%q}]}`, charging, method, gateway)
}

// Step 1 refuses a customer the wallet does not bill and an Organization
// without a customer: the check fails there, before it books, uploads,
// issues or credits anything, so nothing is cleaned up either.
func TestWalletCreditCheck_Step1Refusals(t *testing.T) {
	for _, c := range []struct {
		name, customers, want string
	}{
		{"the customer pays by card", walletCustomers("billed", "gateway", "card"), `customer c1 of Organization acme is charging "billed", payment method "gateway", gateway "card"; want billed, gateway and wallet`},
		{"the customer is not billed", walletCustomers("free", "gateway", "wallet"), `customer c1 of Organization acme is charging "free", payment method "gateway", gateway "wallet"`},
		{"the customer pays by transfer", walletCustomers("billed", "transfer", "wallet"), `customer c1 of Organization acme is charging "billed", payment method "transfer", gateway "wallet"`},
		{"no customer is the Organization's", `{"customers":[{"id":"c0","org_slug":null},{"id":"c2","org_slug":"other","charging":"billed","payment_method":"gateway","gateway_name":"wallet"}]}`, "GET /api/v1/customers lists 2 customers and none of Organization acme"},
	} {
		t.Run(c.name, func(t *testing.T) {
			w := &walletWorld{customers: c.customers, orderBaisa: 29_000, payRef: "wle-9"}
			w.start, w.credit = 50_500_000, 50_500_000
			got := w.run(t)
			if got.Status == Pass || !strings.Contains(got.Reason, c.want) {
				t.Errorf("%s %q; want a failure whose reason holds %q", got.Status, got.Reason, c.want)
			}
			if w.deletes != 0 || w.cancels != 0 || w.voucher != 0 || w.upload != "" || w.checkedOut || w.credit != 50_500_000 {
				t.Errorf("%d deletes, %d cancels, a voucher of %d OMR, an upload of %d bytes, checked out %v, %d micro-OMR left; want nothing done", w.deletes, w.cancels, w.voucher, len(w.upload), w.checkedOut, w.credit)
			}
			if w.orgDeletes != 0 || w.platformDeletes != 0 || w.revokes != 0 || len(w.bad) > 0 {
				t.Errorf("the owner deleted %d, the platform %d Organizations, %d vouchers were revoked, unserved %v; want none", w.orgDeletes, w.platformDeletes, w.revokes, w.bad)
			}
		})
	}
}
