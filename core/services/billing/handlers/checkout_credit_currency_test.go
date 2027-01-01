package handlers

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/openova-io/openova/core/services/billing/store"
)

// everyTable is each table of the database with the number of its rows and a
// digest of them, so that one row more, less or other shows, in whichever table.
func (s *keyShop) everyTable() map[string]string {
	s.Helper()
	rows, err := s.db.Query(`SELECT quote_ident(tablename) FROM pg_tables WHERE schemaname = current_schema()`)
	if err != nil {
		s.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	var tables []string
	for rows.Next() {
		var table string
		if err := rows.Scan(&table); err != nil {
			s.Fatal(err)
		}
		tables = append(tables, table)
	}
	if err := rows.Err(); err != nil {
		s.Fatal(err)
	}
	state := map[string]string{}
	for _, table := range tables {
		var rowsNow string
		s.scan(&rowsNow, `SELECT count(*) || ' rows ' || md5(COALESCE(string_agg(t::text, '|' ORDER BY t::text), '')) FROM `+table+` t`)
		state[table] = rowsNow
	}
	for _, table := range []string{"customers", "orders", "credit_ledger", "promo_codes", "promo_redemptions", "checkout_keys", "event_outbox"} {
		if state[table] == "" {
			s.Fatalf("table %s is not among the %d looked at", table, len(state))
		}
	}
	return state
}

// refusedForItsCurrency asserts billing's answer to an offer that the credit
// cannot pay: the code, both currencies and the quote.
func (s *keyShop) refusedForItsCurrency(rec *httptest.ResponseRecorder, total int64) {
	s.Helper()
	s.refusedAt(rec, "credit-currency", total)
	var body struct {
		CreditCurrency string `json:"credit_currency"`
		Quote          QuoteResponse
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || body.CreditCurrency != store.CreditCurrency || body.Quote.Currency != "USD" {
		s.Errorf("%s (%v): want credit kept in %s and a quote in USD", rec.Body, err, store.CreditCurrency)
	}
}

// The customer agreed to USD 13.990 and holds credit in OMR only: 13.990 of it
// is another amount, so nothing is taken and nothing is written.
func TestCheckoutCredit_OfferInAnotherCurrency_NothingWritten(t *testing.T) {
	for _, tc := range []struct {
		name, key, voucher string
	}{
		{name: "from the balance", key: "attempt-1"},
		{name: "without a key"},
		{name: "a voucher covers it", key: "attempt-1", voucher: "COVERS-ALL"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newKeyShop(t)
			s.exec(`INSERT INTO promo_codes (code, credit_omr, active, max_redemptions) VALUES ('COVERS-ALL', 20, true, 1)`)
			s.publish(inDollars)
			order := xlFor("org-a")
			order.PromoCode = tc.voucher
			order = s.quoted(order)
			if order.ExpectedCurrency != "USD" {
				t.Fatalf("the page shows %q, want USD", order.ExpectedCurrency)
			}

			before := s.everyTable()
			for range 2 {
				s.refusedForItsCurrency(s.send(tc.key, order), 13990)
			}
			if after := s.everyTable(); !reflect.DeepEqual(before, after) {
				t.Errorf("the refusal wrote:\nbefore %v\nafter  %v", before, after)
			}
			s.paid(0)
		})
	}
}

// The refusal ends nothing: once the offer is in the credit's currency, the same
// key pays one order.
func TestCheckoutCredit_TheKeyOfARefusalStaysFree(t *testing.T) {
	s := newKeyShop(t)
	s.publish(inDollars)
	s.refusedForItsCurrency(s.send("attempt-1", s.quoted(xlFor("org-a"))), 13990)
	s.publish(func(offerTree) {})
	order := s.quoted(xlFor("org-a"))
	s.sameAnswer(s.send("attempt-1", order), s.send("attempt-1", order))
	s.paid(1)
	if got := s.credit(); got != 100_000_000-13_990_000 {
		t.Errorf("credit %d, want one debit of 13990000", got)
	}
}

// An order that costs nothing takes no credit, whatever its currency. In grow
// mode its usage would be taken from the credit later, so that one is refused.
func TestCheckoutCredit_FreeOfferInAnotherCurrency(t *testing.T) {
	shop := func(t *testing.T, mode string) (*keyShop, checkoutRequest) {
		s := newKeyShop(t)
		s.publish(func(offer offerTree) {
			withGrow(t, offer)
			inDollars(offer)
			offerPackage(t, offer, "plan.xl")["price_month"] = "0.000"
		})
		order := xlFor("org-a")
		order.OverageMode = mode
		return s, s.quoted(order)
	}
	t.Run("capped", func(t *testing.T) {
		s, order := shop(t, "capped")
		before := s.credit()
		if rec := s.send("attempt-1", order); rec.Code != http.StatusOK {
			t.Fatalf("%d %s", rec.Code, rec.Body)
		}
		if got := s.credit(); got != before {
			t.Errorf("credit %d, want %d", got, before)
		}
	})
	t.Run("grow", func(t *testing.T) {
		s, order := shop(t, "grow")
		before := s.everyTable()
		s.refusedForItsCurrency(s.send("attempt-1", order), 0)
		if after := s.everyTable(); !reflect.DeepEqual(before, after) {
			t.Errorf("the refusal wrote:\nbefore %v\nafter  %v", before, after)
		}
		s.paid(0)
	})
}

// holds asserts the customer's credit in each currency, in millionths.
func (s *keyShop) holds(when string, want map[string]int64) {
	s.Helper()
	balances, err := s.h.Store.CreditBalances(context.Background(), s.customer())
	if err != nil {
		s.Fatal(err)
	}
	got := map[string]int64{}
	for _, b := range balances {
		got[b.Currency] = b.Micro
	}
	if !reflect.DeepEqual(got, want) {
		s.Errorf("%s: credit %v, want %v", when, got, want)
	}
}

func (s *keyShop) customer() (id string) {
	s.Helper()
	s.scan(&id, `SELECT id FROM customers WHERE user_id = $1`, s.user)
	return id
}

// voucher issues a voucher for one redemption.
func (s *keyShop) voucher(code string, credit int, currency string) {
	s.Helper()
	p := store.PromoCode{Code: code, CreditOMR: credit, Currency: currency, Active: true, MaxRedemptions: 1}
	if err := s.h.Store.UpsertPromoCode(context.Background(), &p); err != nil {
		s.Fatal(err)
	}
}

// credited gives the customer credit by a voucher of its own.
func (s *keyShop) credited(credit int, currency string) {
	s.Helper()
	s.voucher("GRANT-"+currency, credit, currency)
	if _, err := s.h.Store.RedeemPromoCode(context.Background(), s.customer(), "GRANT-"+currency); err != nil {
		s.Fatal(err)
	}
}

// anotherFor is a purchase of the same price as xlFor and not the same one.
func anotherFor(org string) checkoutRequest {
	req := xlFor(org)
	req.Apps = []string{"app-1"}
	return req
}

// missing asserts the answer to an order that the credit in currency does not
// cover.
func (s *keyShop) missing(rec *httptest.ResponseRecorder, micro int64, currency string) {
	s.Helper()
	if want := fmt.Sprintf(`{"currency":%q,"error":"insufficient-credit","missing_micro":%d}`, currency, micro); rec.Code != http.StatusPaymentRequired || strings.TrimSpace(rec.Body.String()) != want {
		s.Errorf("%d %s, want 402 %s", rec.Code, rec.Body, want)
	}
}

// Credit in two currencies: each offer is paid from the one in its own, once,
// and the other is the same as before.
func TestCheckoutCredit_IsSpentInItsOwnCurrency(t *testing.T) {
	s := newKeyShop(t)
	s.credited(50, "USD")
	s.holds("before", map[string]int64{"OMR": 100_000_000, "USD": 50_000_000})

	s.publish(inDollars)
	order := s.quoted(xlFor("org-a"))
	s.sameAnswer(s.send("attempt-1", order), s.send("attempt-1", order))
	s.paid(1)
	s.holds("the offer in USD", map[string]int64{"OMR": 100_000_000, "USD": 36_010_000})

	s.publish(func(offerTree) {})
	order = s.quoted(anotherFor("org-b"))
	s.sameAnswer(s.send("attempt-2", order), s.send("attempt-2", order))
	s.paid(2)
	s.holds("the offer in OMR", map[string]int64{"OMR": 86_010_000, "USD": 36_010_000})

	var orders, told string
	s.scan(&orders, `SELECT string_agg(tenant_id || ' ' || currency, ', ' ORDER BY tenant_id) FROM orders`)
	if orders != "org-a USD, org-b OMR" {
		t.Errorf("the orders are in %s", orders)
	}
	// The receipt is written from this event.
	s.scan(&told, `SELECT string_agg(ce_subject || ' ' || COALESCE(payload->>'currency', 'none') || ' ' || (payload->>'amount_baisa'), ', ' ORDER BY ce_subject)
		FROM event_outbox WHERE subject = $1`, store.OrderPlacedSubject)
	if told != "org-a USD 13990, org-b OMR 13990" {
		t.Errorf("the events of the orders name %s", told)
	}
	// The engine settles invoices in OMR from what this event names.
	if s.scan(&told, `SELECT count(*)::text FROM event_outbox WHERE subject = 'catalyst.wallet.credited.v1'`); told != "0" {
		t.Errorf("%s events of credit in USD, want none", told)
	}
}

// What is missing is counted in the currency of the offer, not from all credit.
func TestCheckoutCredit_ShortInTheCurrencyOfTheOffer(t *testing.T) {
	s := newKeyShop(t)
	s.credited(5, "USD")
	s.publish(inDollars)
	order := s.quoted(xlFor("org-a"))
	before := s.everyTable()
	for range 2 {
		s.missing(s.send("attempt-1", order), 8_990_000, "USD")
	}
	if after := s.everyTable(); !reflect.DeepEqual(before, after) {
		t.Errorf("the refusal wrote:\nbefore %v\nafter  %v", before, after)
	}
}

// Who holds no credit at all is short of the whole price, in its currency.
func TestCheckoutCredit_NoCreditAtAll(t *testing.T) {
	s := newKeyShop(t)
	s.user = s.stranger
	s.publish(inDollars)
	s.missing(s.send("attempt-1", s.quoted(xlFor("org-a"))), 13_990_000, "USD")
	s.paid(0)
}

// A voucher pays an offer in its own currency with the order, and is refused for
// one in another currency, also where the balance alone would pay.
func TestCheckoutCredit_TheVoucherHasACurrency(t *testing.T) {
	t.Run("the offer's", func(t *testing.T) {
		s := newKeyShop(t)
		s.voucher("DOLLARS", 20, "USD")
		s.publish(inDollars)
		order := xlFor("org-a")
		order.PromoCode = "DOLLARS"
		order = s.quoted(order)
		s.sameAnswer(s.send("attempt-1", order), s.send("attempt-1", order))
		s.paid(1)
		s.holds("paid", map[string]int64{"OMR": 100_000_000, "USD": 6_010_000})
	})
	t.Run("another", func(t *testing.T) {
		s := newKeyShop(t)
		s.voucher("DOLLARS", 20, "USD")
		order := xlFor("org-a")
		order.PromoCode = "DOLLARS"
		order = s.quoted(order)
		before := s.everyTable()
		rec := s.send("attempt-1", order)
		s.refusedAt(rec, "credit-currency", 13990)
		if body := rec.Body.String(); !strings.Contains(body, `"credit_currency":"USD"`) ||
			!strings.Contains(body, "This offer is priced in OMR and this voucher gives credit in USD.") {
			t.Errorf("the answer does not say what is wrong: %s", body)
		}
		if after := s.everyTable(); !reflect.DeepEqual(before, after) {
			t.Errorf("the refusal wrote:\nbefore %v\nafter  %v", before, after)
		}
		// The same key without the voucher pays from the balance.
		order.PromoCode = ""
		if rec := s.send("attempt-1", order); rec.Code != http.StatusOK {
			t.Fatalf("%d %s", rec.Code, rec.Body)
		}
		s.holds("paid", map[string]int64{"OMR": 86_010_000})
	})
	t.Run("a free offer takes none, so the voucher adds to its own", func(t *testing.T) {
		s := newKeyShop(t)
		s.voucher("RIALS", 20, "OMR")
		s.publish(func(offer offerTree) {
			inDollars(offer)
			offerPackage(t, offer, "plan.xl")["price_month"] = "0.000"
		})
		order := xlFor("org-a")
		order.PromoCode = "RIALS"
		if rec := s.send("attempt-1", s.quoted(order)); rec.Code != http.StatusOK {
			t.Fatalf("%d %s", rec.Code, rec.Body)
		}
		s.holds("ordered", map[string]int64{"OMR": 120_000_000})
		var after string
		s.scan(&after, `SELECT payload->>'balanceAfterMicro' FROM event_outbox WHERE subject = 'catalyst.wallet.credited.v1'`)
		if after != "120000000" {
			t.Errorf("the event names a balance of %s", after)
		}
	})
}

// Credit in USD for one of two orders that come at the same moment: one is
// paid, the other is short, and no OMR fills the gap.
func TestCheckoutCredit_TwoOrdersAtOnce(t *testing.T) {
	noCheckoutLimit(t)
	for range 8 {
		s := newKeyShop(t)
		s.credited(20, "USD")
		s.publish(inDollars)
		orders := []checkoutRequest{s.quoted(xlFor("org-a")), s.quoted(anotherFor("org-b"))}
		codes := map[int]int{}
		for _, rec := range s.atOnce(2, func(i int) *http.Request {
			return s.request(fmt.Sprintf("attempt-%d", i), s.user, orders[i])
		}) {
			codes[rec.Code]++
			if rec.Code != http.StatusOK {
				s.missing(rec, 7_980_000, "USD")
			}
		}
		if codes[http.StatusOK] != 1 || codes[http.StatusPaymentRequired] != 1 {
			t.Fatalf("answers %v, want one paid and one short", codes)
		}
		s.paid(1)
		s.holds("after both", map[string]int64{"OMR": 100_000_000, "USD": 6_010_000})
	}
}

// The balance names every currency, and so does each entry; the amounts beside
// them stay the OMR ones.
func TestBalance_EachCurrency(t *testing.T) {
	s := newKeyShop(t)
	s.credited(50, "USD")
	r := withCustomerClaims(httptest.NewRequest(http.MethodGet, "/billing/balance", nil), s.user, "")
	rec := httptest.NewRecorder()
	s.h.GetBalance(rec, r)
	var got struct {
		Micro   int64 `json:"credit_micro"`
		Credits []struct {
			Currency string `json:"currency"`
			Baisa    int64  `json:"credit_baisa"`
			Micro    int64  `json:"credit_micro"`
		} `json:"credits"`
		Entries []struct {
			Reason   string `json:"reason"`
			Currency string `json:"currency"`
			Baisa    int64  `json:"amount_baisa"`
		} `json:"entries"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil || rec.Code != http.StatusOK {
		t.Fatalf("%d %s (%v)", rec.Code, rec.Body, err)
	}
	if got.Micro != 100_000_000 || fmt.Sprint(got.Credits) != "[{OMR 100000 100000000} {USD 50000 50000000}]" {
		t.Errorf("balance %s", rec.Body)
	}
	if fmt.Sprint(got.Entries) != "[{promo:GRANT-USD USD 50000} {test-credit OMR 100000}]" {
		t.Errorf("entries %s", rec.Body)
	}
}

// A paid-back order and its voucher go back in the currency they came in.
func TestPayBack_InTheCurrencyOfTheOrder(t *testing.T) {
	s := newPayBackShop(t, setupFailed, isClosed)
	s.exec(`INSERT INTO promo_codes (code, credit_omr, currency, active, max_redemptions, times_redeemed) VALUES ('WELCOME', 20, 'USD', true, 1, 1)`)
	s.exec(`INSERT INTO promo_redemptions (customer_id, code) SELECT customer_id, 'WELCOME' FROM orders`)
	// As a copy of an earlier release writes it: without a currency.
	s.exec(`INSERT INTO credit_ledger (customer_id, amount_omr, reason) SELECT customer_id, 20, 'promo:WELCOME' FROM orders`)
	s.exec(`UPDATE orders SET promo_code = 'WELCOME', currency = 'USD'`)
	s.exec(`UPDATE credit_ledger SET currency = 'USD' WHERE reason = 'order-payment'`)
	s.holds("ordered", map[string]int64{"OMR": 100_000_000, "USD": 6_010_000})
	w := httptest.NewRecorder()
	s.h.AdminOrders(w, withSuperadmin(httptest.NewRequest(http.MethodGet, "/billing/admin/orders", nil)))
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"currency":"USD"`) {
		t.Errorf("the list of orders names no USD: %d %s", w.Code, w.Body)
	}
	for range 2 {
		if code, p, body := s.ask(); code != http.StatusOK || p.AmountMicroOMR != 13_990_000 || p.VoucherMicroOMR != 20_000_000 {
			t.Fatalf("%d %s", code, body)
		}
	}
	s.holds("paid back", map[string]int64{"OMR": 100_000_000, "USD": 0})
	if code, got, body := s.paidBackAs(s.user, "member", "org-a"); code != http.StatusOK || got["currency"] != "USD" {
		t.Errorf("the customer reads %d %s, want USD", code, body)
	}
}

// The form of a voucher that does not know of currencies changes the amount of
// a voucher and never its currency.
func TestIssueVoucher_TheCurrency(t *testing.T) {
	s := newKeyShop(t)
	issue := func(body string) (int, string) {
		w := httptest.NewRecorder()
		s.h.IssueVoucher(w, withSuperadmin(httptest.NewRequest(http.MethodPost, "/billing/vouchers/issue", strings.NewReader(body))))
		var got store.PromoCode
		_ = json.Unmarshal(w.Body.Bytes(), &got)
		return w.Code, got.Currency
	}
	for _, c := range []struct {
		body, want string
		code       int
	}{
		{`{"code":"SPRING2027ABCD","credit_omr":5,"active":true}`, "OMR", 200},
		{`{"code":"SUMMER2027ABCD","credit_omr":5,"active":true,"currency":" usd "}`, "USD", 200},
		{`{"code":"SUMMER2027ABCD","credit_omr":9,"active":true}`, "USD", 200},
		{`{"code":"SUMMER2027ABCD","credit_omr":9,"active":true,"currency":"dollars"}`, "", 400},
		{`{"code":"SUMMER2027ABCD","credit_omr":9,"active":true,"currency":"U$D"}`, "", 400},
	} {
		if code, currency := issue(c.body); code != c.code || currency != c.want {
			t.Errorf("%s: %d %q, want %d %q", c.body, code, currency, c.code, c.want)
		}
	}
}
