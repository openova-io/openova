package handlers

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

// inDollars is the same offer with every number kept and another currency.
func inDollars(offer offerTree) { offer["currency"] = "USD" }

// send posts exactly this body, also when it names no price.
func (s *keyShop) send(key string, req checkoutRequest) *httptest.ResponseRecorder {
	s.Helper()
	body, err := json.Marshal(req)
	if err != nil {
		s.Fatal(err)
	}
	signed := s.request(key, s.user, req)
	r := httptest.NewRequest(http.MethodPost, "/billing/checkout", bytes.NewReader(body)).WithContext(signed.Context())
	r.Header = signed.Header
	rec := httptest.NewRecorder()
	s.h.Checkout(rec, r)
	return rec
}

// untouched asserts that the refusal moved no money and used no voucher.
func (s *keyShop) untouched(credit int64) {
	s.Helper()
	s.paid(0)
	if got := s.credit(); got != credit {
		s.Errorf("credit %d, want %d: the refusal moved money", got, credit)
	}
	var redeemed int
	if s.scan(&redeemed, `SELECT count(*) FROM promo_redemptions`); redeemed != 0 {
		s.Error("the refusal redeemed the voucher")
	}
}

// The offer goes over to another currency and keeps its numbers: 13.990 is not
// 13.990. Also when a voucher covers the whole order and no money is missing.
func TestCheckoutTotal_SameNumberInAnotherCurrency_NothingCharged(t *testing.T) {
	for _, voucher := range []bool{false, true} {
		name := "from the balance"
		if voucher {
			name = "a voucher covers it"
		}
		t.Run(name, func(t *testing.T) {
			s := newKeyShop(t)
			order := xlFor("org-a")
			if voucher {
				s.exec(`DELETE FROM credit_ledger`)
				s.exec(`INSERT INTO promo_codes (code, credit_omr, active, max_redemptions) VALUES ('COVERS-ALL', 20, true, 1)`)
				order.PromoCode = "COVERS-ALL"
			}
			before := s.credit()
			seen := s.quoted(order)
			s.publish(inDollars)
			rec := s.send("attempt-1", seen)
			s.refusedAt(rec, "total-changed", 13990)
			var body struct{ Quote QuoteResponse }
			if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || body.Quote.Currency != "USD" {
				t.Errorf("the quote is in %q (%v), want the currency of the offer now", body.Quote.Currency, err)
			}
			s.untouched(before)
		})
	}
}

// The case of a code says nothing; another code is another currency in any case.
func TestCheckoutTotal_CurrencyCase(t *testing.T) {
	for _, tc := range []struct {
		currency string
		taken    bool
	}{{"OMR", true}, {"omr", true}, {" Omr ", true}, {"USD", false}, {"usd", false}} {
		t.Run(tc.currency, func(t *testing.T) {
			s := newKeyShop(t)
			before := s.credit()
			order := s.quoted(xlFor("org-a"))
			order.ExpectedCurrency = tc.currency
			rec := s.send("attempt-1", order)
			if !tc.taken {
				s.refusedAt(rec, "total-changed", 13990)
				s.untouched(before)
				return
			}
			if rec.Code != http.StatusOK {
				t.Fatalf("%d %s", rec.Code, rec.Body)
			}
			s.paid(1)
		})
	}
}

// A total without its currency is no total, also when its number is right.
func TestCheckoutTotal_NoCurrency_NothingCharged(t *testing.T) {
	for _, currency := range []string{"", "  "} {
		s := newKeyShop(t)
		before := s.credit()
		order := s.quoted(xlFor("org-a"))
		order.ExpectedCurrency = currency
		s.refusedAt(s.send("attempt-1", order), "total-required", 13990)
		s.untouched(before)
	}
}

// Paid, the answer lost, then the offer goes over to another currency: the
// retry gets the first answer and pays nothing, whichever price it names.
func TestCheckoutTotal_RetryAfterTheCurrencyChanged_GetsTheFirstAnswer(t *testing.T) {
	s := newKeyShop(t)
	order := s.quoted(xlFor("org-a"))
	first := s.send("attempt-1", order)
	s.publish(inDollars)
	s.sameAnswer(first, s.send("attempt-1", order))
	s.sameAnswer(first, s.send("attempt-1", s.quoted(xlFor("org-a"))))
	s.sameAnswer(first, s.send("attempt-1", xlFor("org-a")))
	s.paid(1)
}

// The usage of a grow order is billed at rates that are in no total: such an
// order needs the version of the offer its customer saw. A capped one does not.
func TestCheckoutTotal_GrowNeedsTheOfferVersion(t *testing.T) {
	dearerUsage := func(offer offerTree) {
		withGrow(t, offer)
		offer["version"] = 8
		rates := offerPackage(t, offer, "plan.xl")["grow"].(offerTree)["overage_rates"].([]any)
		rates[0].(offerTree)["price_month"] = "9.000"
	}
	shop := func(t *testing.T, mode string) (*keyShop, checkoutRequest) {
		s := newKeyShop(t)
		s.publish(func(offer offerTree) { withGrow(t, offer)["version"] = 7 })
		order := xlFor("org-a")
		order.OverageMode = mode
		return s, s.quoted(order)
	}

	t.Run("grow, the rates changed", func(t *testing.T) {
		s, order := shop(t, "grow")
		before := s.credit()
		s.publish(dearerUsage)
		s.refusedAt(s.send("attempt-1", order), "offer-changed", 13990)
		s.untouched(before)
		if rec := s.send("attempt-2", s.quoted(order)); rec.Code != http.StatusOK {
			t.Fatalf("the second yes: %d %s", rec.Code, rec.Body)
		}
		s.paid(1)
	})
	t.Run("grow, no version", func(t *testing.T) {
		s, order := shop(t, "grow")
		before := s.credit()
		order.ExpectedOfferVersion = nil
		s.refusedAt(s.send("attempt-1", order), "total-required", 13990)
		s.untouched(before)
	})
	t.Run("grow, the same offer", func(t *testing.T) {
		s, order := shop(t, "grow")
		if rec := s.send("attempt-1", order); rec.Code != http.StatusOK {
			t.Fatalf("%d %s", rec.Code, rec.Body)
		}
		s.paid(1)
	})
	t.Run("capped, the rates changed", func(t *testing.T) {
		s, order := shop(t, "capped")
		s.publish(dearerUsage)
		if rec := s.send("attempt-1", order); rec.Code != http.StatusOK {
			t.Fatalf("%d %s", rec.Code, rec.Body)
		}
		s.paid(1)
	})
}
