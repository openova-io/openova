package handlers

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strings"
	"testing"
)

// The checkout asks for a while after its first question whether the
// Organization waits for a payment. Deleted meanwhile, it is not paid for.
func TestCheckout_DeletedAfterTheFirstQuestion_NothingIsDebited(t *testing.T) {
	for name, gone := range map[string]http.HandlerFunc{
		"the record is gone":     answers(http.StatusNotFound, `{"error":"tenant not found"}`),
		"the record is deleted":  answers(http.StatusOK, `{"status":"deleted","payment_refusal":"This Organization was deleted."}`),
		"only the state is said": answers(http.StatusOK, `{"status":"deleted"}`),
	} {
		t.Run(name, func(t *testing.T) {
			s := newKeyShop(t)
			s.post("k1", xlFor("org-c"))
			s.debited(1)
			s.reportedDeleted("org-c")
			s.status["org-c"] = func(w http.ResponseWriter, r *http.Request) {
				s.status["org-a"] = gone
				answers(http.StatusOK, `{"status":"deleted"}`)(w, r)
			}
			rec := s.post("k2", xlFor("org-a"))
			if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "Nothing was charged") {
				t.Errorf("status %d %s, want 409 and nothing charged", rec.Code, rec.Body)
			}
			s.debited(1)
		})
	}
}

// The repeat of a request pays while the first one still asks: the first one
// gets the answer of that payment, not a refusal.
func TestCheckout_PaidByItsRepeatMeanwhile_SameAnswer(t *testing.T) {
	s := newKeyShop(t)
	s.post("k1", xlFor("org-c"))
	s.reportedDeleted("org-c")
	var repeat *httptest.ResponseRecorder
	s.status["org-c"] = func(w http.ResponseWriter, r *http.Request) {
		if repeat == nil {
			repeat = httptest.NewRecorder()
			repeat = s.post("k2", xlFor("org-a"))
			s.status["org-a"] = answers(http.StatusOK, `{"status":"provisioning","payment_refusal":"This order is already paid."}`)
		}
		answers(http.StatusOK, `{"status":"deleted"}`)(w, r)
	}
	first := s.post("k2", xlFor("org-a"))
	if repeat.Code != http.StatusOK || first.Code != http.StatusOK || !bytes.Equal(first.Body.Bytes(), repeat.Body.Bytes()) {
		t.Errorf("the repeat got %d %s, the first %d %s; want the same paid answer", repeat.Code, repeat.Body, first.Code, first.Body)
	}
	s.debited(2)
}

// launchShop is a keyShop whose tenant service answers a launch with `launch`.
type launchShop struct {
	*keyShop
	launch http.HandlerFunc
	calls  int
	ended  bool // the order is expected to be marked for a person to decide
}

func newLaunchShop(t *testing.T, launch http.HandlerFunc) *launchShop {
	s := &launchShop{keyShop: newKeyShop(t), launch: launch}
	rest, err := url.Parse(s.h.TenantURL)
	if err != nil {
		t.Fatal(err)
	}
	proxy := httputil.NewSingleHostReverseProxy(rest)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/launch") {
			s.calls++
			s.launch(w, r)
			return
		}
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	s.h.TenantURL = srv.URL
	if rec := s.post("k1", xlFor("org-a")); rec.Code != http.StatusOK {
		t.Fatalf("checkout: %d %s", rec.Code, rec.Body)
	}
	return s
}

func (s *launchShop) sweep() {
	(&SettlementLaunchReconciler{Store: s.h.Store, Launcher: s.h}).Sweep(context.Background())
}

// is asserts what the sovereign-admin and the customer see of the order.
func (s *launchShop) is(when, status string, waits bool, balanceMicro int64) {
	s.Helper()
	orders, err := s.h.Store.ListRecentOrders(context.Background())
	if err != nil {
		s.Fatal(err)
	}
	raw, _ := json.Marshal(orders)
	var seen []struct {
		TenantID string `json:"tenant_id"`
		Status   string `json:"status"`
		Waits    bool   `json:"launch_waits"`
		Ended    bool   `json:"deleted_after_launch"`
	}
	_ = json.Unmarshal(raw, &seen)
	found := false
	for _, o := range seen {
		if o.TenantID == "org-a" {
			found = true
			if o.Ended != s.ended {
				s.Errorf("%s: marked as deleted after its launch: %v, want %v", when, o.Ended, s.ended)
			}
			if o.Status != status || o.Waits != waits {
				s.Errorf("%s: the order is %s, waits %v; want %s, %v", when, o.Status, o.Waits, status, waits)
			}
		}
	}
	if !found {
		s.Errorf("%s: the order is not in the list", when)
	}
	var balance int64
	s.scan(&balance, `SELECT SUM(amount_micro_omr) FROM credit_ledger`)
	if balance != balanceMicro {
		s.Errorf("%s: balance %d, want %d", when, balance, balanceMicro)
	}
}

const (
	fullWallet = 100_000_000
	afterXL    = fullWallet - 13_990_000
)

var noBroker = answers(http.StatusServiceUnavailable, `{"error":"the Organization could not be launched, try again"}`)

// No age ends a paid order, and neither does a setup that only started: it is
// offered until its Organization runs, and seen while nothing sets that up.
func TestPaidOrder_IsOfferedAndSeenUntilItRuns(t *testing.T) {
	s := newLaunchShop(t, noBroker)
	s.is("after the payment", "completed", true, afterXL)
	s.exec(`UPDATE orders SET created_at = now() - interval '30 days'`)
	s.exec(`INSERT INTO orders (customer_id, tenant_id, plan_id, apps, addons, amount_omr, amount_baisa, status)
	        SELECT customer_id, 'later-' || n, plan_id, apps, addons, 0, 0, 'pending' FROM orders, generate_series(1, 60) n`)
	s.sweep()
	s.is("after 30 days", "completed", true, afterXL)
	s.exec(`DELETE FROM orders WHERE tenant_id LIKE 'later-%'`)
	s.launch = answers(http.StatusOK, `{"launched":true,"status":"provisioning"}`)
	calls := s.calls
	s.sweep()
	s.is("being set up", "completed", false, afterXL)
	s.launch = answers(http.StatusOK, `{"launched":false,"status":"failed"}`)
	s.sweep()
	s.is("the setup failed", "completed", true, afterXL)
	s.launch = answers(http.StatusOK, `{"launched":false,"status":"active"}`)
	s.sweep()
	s.is("active", "completed", false, afterXL)
	s.sweep()
	if s.calls != calls+3 {
		t.Errorf("%d offers after the broker came back, want 3: the order of an active Organization is closed", s.calls-calls)
	}
}

// Deleted before its launch, the Organization can never be launched: exactly
// what was paid goes back, once.
func TestPaidOrder_OfADeletedOrganizationIsPaidBackOnce(t *testing.T) {
	for name, tc := range map[string]struct {
		answer   http.HandlerFunc
		reported bool
	}{
		"the record says deleted":                    {answers(http.StatusOK, `{"launched":false,"status":"deleted"}`), false},
		"no record, and billing heard of a deletion": {answers(http.StatusNotFound, `{"error":"tenant not found"}`), true},
	} {
		t.Run(name, func(t *testing.T) {
			s := newLaunchShop(t, noBroker)
			s.launch = tc.answer
			if tc.reported {
				s.sweep()
				s.is("no record and no word of a deletion", "completed", true, afterXL)
				s.reportedDeleted("org-a")
			}
			s.sweep()
			s.is("deleted", "refunded", false, fullWallet)
			s.sweep()
			s.is("the next sweep", "refunded", false, fullWallet)
		})
	}
	t.Run("deleted after it ran: the customer had it", func(t *testing.T) {
		s := newLaunchShop(t, answers(http.StatusOK, `{"launched":false,"status":"active"}`))
		s.launch = answers(http.StatusOK, `{"launched":false,"status":"deleted"}`)
		s.sweep()
		s.is("deleted", "completed", false, afterXL)
	})
	t.Run("between the last question and the debit", func(t *testing.T) {
		newLaunchShop(t, answers(http.StatusOK, `{"launched":false,"status":"deleted"}`)).
			is("at once", "refunded", false, fullWallet)
	})
	t.Run("an order from before the column may have been launched: no money moves", func(t *testing.T) {
		s := newLaunchShop(t, noBroker)
		s.exec(`UPDATE orders SET launch_state = '', launch_tried_at = NULL`)
		s.launch = answers(http.StatusOK, `{"launched":false,"status":"deleted"}`)
		s.sweep()
		s.is("deleted", "completed", false, afterXL)
	})
	t.Run("such an order, deleted while it waited: no money moves, and a person is told", func(t *testing.T) {
		s := newLaunchShop(t, noBroker)
		s.exec(`UPDATE orders SET launch_state = '', launch_tried_at = NULL`)
		s.launch = answers(http.StatusOK, `{"launched":false,"status":"pending_payment"}`)
		s.sweep()
		s.is("waiting", "completed", true, afterXL)
		s.launch, s.ended = answers(http.StatusOK, `{"launched":false,"status":"deleted"}`), true
		s.sweep()
		s.is("deleted", "completed", false, afterXL)
		s.sweep()
		s.is("the next sweep", "completed", false, afterXL)
	})
}

// Once a launch was taken the customer may have used the Organization, also when
// its setup was called failed or never called finished. Deleting it moves no
// money: the order stays marked, however old it is, and a person decides.
func TestPaidOrder_DeletedAfterItsLaunchWasTaken_NoMoneyMoves(t *testing.T) {
	taken := `{"launched":true,"status":"provisioning"}`
	deleted := answers(http.StatusOK, `{"launched":false,"status":"deleted"}`)
	for name, tc := range map[string]struct {
		said []string // the answers to the offers, the checkout's first
		last http.HandlerFunc
	}{
		"never called finished":      {[]string{taken}, deleted},
		"its launch was not seen":    {[]string{`{"launched":false,"status":"provisioning"}`}, deleted},
		"its setup is called failed": {[]string{taken, `{"launched":false,"status":"failed"}`}, deleted},
		"only seen as failed":        {[]string{`{"launched":false,"status":"failed"}`}, deleted},
		"suspended":                  {[]string{`{"launched":false,"status":"suspended"}`}, deleted},
		"its launch was taken back":  {[]string{taken, `{"launched":false,"status":"pending_payment"}`}, deleted},
		"its record is gone":         {[]string{taken}, answers(http.StatusNotFound, `{"error":"tenant not found"}`)},
	} {
		t.Run(name, func(t *testing.T) {
			s := newLaunchShop(t, answers(http.StatusOK, tc.said[0]))
			for _, answer := range tc.said[1:] {
				s.launch = answers(http.StatusOK, answer)
				s.sweep()
			}
			s.exec(`UPDATE orders SET created_at = now() - interval '60 days'`)
			s.exec(`INSERT INTO orders (customer_id, tenant_id, plan_id, apps, addons, amount_omr, amount_baisa, status)
			        SELECT customer_id, 'later-' || n, plan_id, apps, addons, 0, 0, 'pending' FROM orders, generate_series(1, 60) n`)
			s.reportedDeleted("org-a")
			s.launch, s.ended = tc.last, true
			s.sweep()
			s.is("deleted", "completed", false, afterXL)
			calls := s.calls
			s.sweep()
			s.is("the next sweep", "completed", false, afterXL)
			if s.calls != calls {
				t.Errorf("the order of a deleted Organization is offered again")
			}
		})
	}
}

// The launch is announced and no offer of it is ever answered with 200: the
// Organization is being used all the same, so deleting it moves no money.
func TestPaidOrder_AnnouncedAndNeverAnswered_NoMoneyMoves(t *testing.T) {
	announced := answers(http.StatusServiceUnavailable, `{"error":"the Organization could not be launched, try again","announced":true}`)
	for name, later := range map[string]http.HandlerFunc{
		"announced by every offer":      announced,
		"later the broker is not there": noBroker,
	} {
		t.Run(name, func(t *testing.T) {
			s := newLaunchShop(t, announced)
			s.launch = later
			for _, days := range []string{"30 days", "60 days"} {
				s.exec(`UPDATE orders SET created_at = now() - interval '` + days + `'`)
				s.sweep()
				s.is("after "+days, "completed", true, afterXL)
			}
			s.launch, s.ended = answers(http.StatusOK, `{"launched":false,"status":"deleted"}`), true
			s.sweep()
			s.is("deleted", "completed", false, afterXL)
			calls := s.calls
			s.sweep()
			s.is("the next sweep", "completed", false, afterXL)
			if s.calls != calls {
				t.Errorf("the order of a deleted Organization is offered again")
			}
		})
	}
}

// Only the tenant service's own word closes an order.
func TestPaidOrder_StaysOpenOnAnyOtherAnswer(t *testing.T) {
	for name, answer := range map[string]http.HandlerFunc{
		"a 404 from something on the way": answers(http.StatusNotFound, `not found`),
		"a 404 without a reason":          answers(http.StatusNotFound, `{}`),
		"a 200 that is no answer":         answers(http.StatusOK, `<html>`),
		"it waits for its payment":        answers(http.StatusOK, `{"launched":false,"status":"pending_payment"}`),
		"its setup failed":                answers(http.StatusOK, `{"launched":false,"status":"failed"}`),
	} {
		t.Run(name, func(t *testing.T) {
			s := newLaunchShop(t, answer)
			s.reportedDeleted("org-a")
			s.sweep()
			s.is("after the sweep", "completed", true, afterXL)
		})
	}
}
