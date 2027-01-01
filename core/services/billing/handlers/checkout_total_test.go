package handlers

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

// atShownTotal is the request as the page sends it: with the price its customer
// is shown, unless the test names one. Without a readable offer there is none.
func atShownTotal(h *Handler, req checkoutRequest) checkoutRequest {
	if req.ExpectedTotalBaisa != nil || req.AsksOnly {
		return req
	}
	topology, err := normalizeTopology(req.Topology)
	if err != nil {
		return req
	}
	if priced, err := h.priceOrder(context.Background(), req.pricing(topology)); err == nil {
		req.ExpectedTotalBaisa, req.ExpectedCurrency, req.ExpectedOfferVersion = &priced.TotalBaisa, priced.Currency, &priced.OfferVersion
	}
	return req
}

// publish puts another offer in the place of the one billing prices from.
func (s *keyShop) publish(change func(offer offerTree)) {
	s.Helper()
	offer := readOfferTree(s.T)
	change(offer)
	s.h.Packages = offerClient(s.T, offer)
}

// reprice publishes an offer in which plan XL costs another price.
func (s *keyShop) reprice(omr string) {
	s.Helper()
	s.publish(func(offer offerTree) { offerPackage(s.T, offer, "plan.xl")["price_month"] = omr })
}

// quoted is the order of plan XL at the total the page shows now.
func (s *keyShop) quoted(req checkoutRequest) checkoutRequest {
	s.Helper()
	body, err := json.Marshal(req)
	if err != nil {
		s.Fatal(err)
	}
	rec := httptest.NewRecorder()
	s.h.Quote(rec, httptest.NewRequest(http.MethodPost, "/billing/quote", bytes.NewReader(body)))
	var quote QuoteResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &quote); err != nil || rec.Code != http.StatusOK {
		s.Fatalf("quote: %d %s (%v)", rec.Code, rec.Body, err)
	}
	req.ExpectedTotalBaisa, req.ExpectedCurrency, req.ExpectedOfferVersion = &quote.AmountBaisa, quote.Currency, &quote.OfferVersion
	return req
}

// refusedAt asserts the refusal with its code and the total the answer names.
func (s *keyShop) refusedAt(rec *httptest.ResponseRecorder, code string, total int64) {
	s.Helper()
	var body struct {
		Error, Code string
		Quote       *QuoteResponse
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		s.Fatalf("%d %s: %v", rec.Code, rec.Body, err)
	}
	if rec.Code != http.StatusConflict || body.Error == "" || body.Code != code || body.Quote == nil || body.Quote.AmountBaisa != total {
		s.Fatalf("%d %s, want 409 with the code %s and a quote of %d", rec.Code, rec.Body, code, total)
	}
}

func (s *keyShop) credit() int64 {
	s.Helper()
	var micro int64
	s.scan(&micro, `SELECT COALESCE(SUM(amount_omr::bigint * 1000000 + amount_micro_omr), 0) FROM credit_ledger`)
	return micro
}

// The price changes between the page and the order, up or down: nothing is
// charged and the voucher stays whole; the second yes, at the new total, orders.
func TestCheckoutTotal_ChangedAfterTheQuote_NothingChargedUntilTheSecondYes(t *testing.T) {
	for _, tc := range []struct {
		name, price string
		total       int64
	}{{"dearer", "15.500", 15500}, {"cheaper", "9.250", 9250}} {
		t.Run(tc.name, func(t *testing.T) {
			s := newKeyShop(t)
			s.exec(`INSERT INTO promo_codes (code, credit_omr, active, max_redemptions) VALUES ('SEEN-TOTAL', 5, true, 1)`)
			order := xlFor("org-a")
			order.PromoCode = "SEEN-TOTAL"
			before := s.credit()

			first := s.quoted(order)
			s.reprice(tc.price)
			s.refusedAt(s.post("attempt-1", first), "total-changed", tc.total)
			s.paid(0)
			if got := s.credit(); got != before {
				t.Errorf("credit %d, want %d: the refusal moved money", got, before)
			}
			var redeemed int
			s.scan(&redeemed, `SELECT count(*) FROM promo_redemptions`)
			if redeemed != 0 {
				t.Errorf("the refusal redeemed the voucher")
			}

			second := s.quoted(order)
			if rec := s.post("attempt-2", second); rec.Code != http.StatusOK {
				t.Fatalf("the second yes: %d %s", rec.Code, rec.Body)
			}
			s.paid(1)
			if got, want := s.credit(), before+5_000_000-tc.total*1000; got != want {
				t.Errorf("credit %d after the order, want %d", got, want)
			}
		})
	}
}

// Nothing changed: the order is taken as before, at the total of the quote.
func TestCheckoutTotal_Unchanged_IsOrderedAtOnce(t *testing.T) {
	s := newKeyShop(t)
	before := s.credit()
	if rec := s.post("attempt-1", s.quoted(xlFor("org-a"))); rec.Code != http.StatusOK {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	s.paid(1)
	if got := before - s.credit(); got != 13_990_000 {
		t.Errorf("debited %d, want 13990000", got)
	}
}

// A request that names no total is not charged: what its customer saw is not
// known. Nothing is written, also no customer row for a user who has none.
func TestCheckoutTotal_NotSent_NothingCharged(t *testing.T) {
	s := newKeyShop(t)
	r := s.request("attempt-1", s.stranger, xlFor("org-a"))
	body, _ := json.Marshal(xlFor("org-a"))
	bare := httptest.NewRequest(http.MethodPost, "/billing/checkout", bytes.NewReader(body)).WithContext(r.Context())
	bare.Header = r.Header
	rec := httptest.NewRecorder()
	s.h.Checkout(rec, bare)
	s.refusedAt(rec, "total-required", 13990)
	s.paid(0)
	var customers int
	if s.scan(&customers, `SELECT count(*) FROM customers`); customers != 1 {
		t.Errorf("%d customers, want the 1 there was: the refusal wrote a customer row", customers)
	}
}

// The order is paid and its answer lost, then the price changes: the repeat gets
// the first answer, whichever total it names.
func TestCheckoutTotal_RepeatOfAPaidOrder_GetsTheFirstAnswer(t *testing.T) {
	s := newKeyShop(t)
	order := s.quoted(xlFor("org-a"))
	first := s.post("attempt-1", order)
	s.reprice("15.500")
	s.sameAnswer(first, s.post("attempt-1", order))
	s.sameAnswer(first, s.post("attempt-1", s.quoted(xlFor("org-a"))))
	s.paid(1)
}
