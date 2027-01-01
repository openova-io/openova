package handlers

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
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

// The customer agreed to USD 13.990 and his credit is kept in OMR: 13.990 of it
// is another amount, so nothing is taken and nothing is written.
func TestCheckoutCredit_OfferInAnotherCurrency_NothingWritten(t *testing.T) {
	for _, tc := range []struct {
		name, key, voucher string
		newCustomer        bool
	}{
		{name: "from the balance", key: "attempt-1"},
		{name: "without a key"},
		{name: "a voucher covers it", key: "attempt-1", voucher: "COVERS-ALL"},
		{name: "a customer billing does not know yet", key: "attempt-1", newCustomer: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newKeyShop(t)
			s.exec(`INSERT INTO promo_codes (code, credit_omr, active, max_redemptions) VALUES ('COVERS-ALL', 20, true, 1)`)
			if tc.newCustomer {
				s.user = s.stranger
			}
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
