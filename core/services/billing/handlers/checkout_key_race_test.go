package handlers

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
)

func noCheckoutLimit(t *testing.T) {
	t.Helper()
	old := globalCheckoutRateLimiter.max
	globalCheckoutRateLimiter.max = 100000
	t.Cleanup(func() { globalCheckoutRateLimiter.max = old })
}

func (s *keyShop) atOnce(n int, build func(i int) *http.Request) []*httptest.ResponseRecorder {
	s.db.SetMaxOpenConns(20)
	recs := make([]*httptest.ResponseRecorder, n)
	reqs := make([]*http.Request, n)
	for i := range reqs {
		reqs[i] = build(i)
	}
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range reqs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			recs[i] = httptest.NewRecorder()
			s.h.Checkout(recs[i], reqs[i])
		}()
	}
	close(start)
	wg.Wait()
	return recs
}

func TestCheckoutKey_TwentyAtOnce(t *testing.T) {
	noCheckoutLimit(t)
	for round := 0; round < 10; round++ {
		for _, key := range []string{"k", ""} {
			s := newKeyShop(t)
			recs := s.atOnce(20, func(int) *http.Request { return s.request(key, s.user, xlFor("org-a")) })
			for _, r := range recs {
				s.sameAnswer(recs[0], r)
			}
			s.paid(1)
		}
	}
}

// A new customer without a row, with a voucher that pays the order, 20 at once.
func TestCheckoutKey_TwentyAtOnce_NewCustomerWithVoucher(t *testing.T) {
	noCheckoutLimit(t)
	for round := 0; round < 5; round++ {
		s := newKeyShop(t)
		s.exec(`INSERT INTO promo_codes (code, credit_omr, active, max_redemptions) VALUES ('WELCOME', 100, true, 50)`)
		req := xlFor("org-a")
		req.PromoCode = "WELCOME"
		recs := s.atOnce(20, func(int) *http.Request { return s.request("k", s.stranger, req) })
		for _, r := range recs {
			s.sameAnswer(recs[0], r)
		}
		s.paid(1)
		var used, red, cust int
		s.scan(&used, `SELECT times_redeemed FROM promo_codes`)
		s.scan(&red, `SELECT count(*) FROM promo_redemptions`)
		s.scan(&cust, `SELECT count(*) FROM customers`)
		if used != 1 || red != 1 || cust != 2 {
			t.Errorf("redeemed %d, redemptions %d, customers %d", used, red, cust)
		}
	}
}

// 20 different purchases, credit for 7 (100 / 13.990): never below zero.
func TestCheckoutKey_TwentyKeysNeverOverdraw(t *testing.T) {
	noCheckoutLimit(t)
	s := newKeyShop(t)
	owned := map[string]map[string]string{}
	for i := 0; i < 20; i++ {
		owned[fmt.Sprintf("org-%d", i)] = map[string]string{s.user: "owner"}
	}
	srv, launches := tenantStandIn(t, owned)
	s.h.TenantURL, s.launches = srv.URL, launches
	recs := s.atOnce(20, func(i int) *http.Request {
		req := xlFor(fmt.Sprintf("org-%d", i))
		req.Apps = []string{fmt.Sprintf("app-%d", i)}
		return s.request(fmt.Sprintf("k%d", i), s.user, req)
	})
	paid := 0
	for _, r := range recs {
		switch r.Code {
		case 200:
			paid++
		case 402:
		default:
			t.Errorf("status %d %s", r.Code, r.Body)
		}
	}
	var bal int64
	s.scan(&bal, `SELECT COALESCE(sum(amount_omr),0)*1000000+COALESCE(sum(amount_micro_omr),0) FROM credit_ledger`)
	if paid != 7 || bal < 0 {
		t.Errorf("paid %d orders, balance %d", paid, bal)
	}
	s.paid(paid)
}

// Same key at once with two contents: one order, the others 422.
func TestCheckoutKey_SameKeyTwoContentsAtOnce(t *testing.T) {
	noCheckoutLimit(t)
	s := newKeyShop(t)
	recs := s.atOnce(20, func(i int) *http.Request {
		r := xlFor("org-a")
		if i%2 == 1 {
			r.PlanID = "m"
		}
		return s.request("k", s.user, r)
	})
	n := map[int]int{}
	for _, r := range recs {
		n[r.Code]++
	}
	if n[200] != 10 || n[422] != 10 {
		t.Errorf("statuses %v", n)
	}
	s.paid(1)
}

// A repeat under a new key, here without its used-up voucher, is the same
// purchase: it pays nothing.
func TestCheckoutKey_ANewKeyIsTheSamePurchase(t *testing.T) {
	s := newKeyShop(t)
	s.exec(`INSERT INTO promo_codes (code, credit_omr, active, max_redemptions) VALUES ('ONCE', 50, true, 1)`)
	req := xlFor("org-a")
	req.PromoCode = "ONCE"
	first := s.post("key-1", req)
	s.sameAnswer(first, s.post("key-1", req))
	s.paid(1)
	s.saysOrdered(s.post("key-2", xlFor("org-a")), "org-a")
	s.paid(1)
}
