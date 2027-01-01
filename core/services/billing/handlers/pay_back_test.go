package handlers

// A paid order whose launch failed for good is paid back (BSS-629), against a
// real PostgreSQL and a stand-in of the organizations service. An order is paid
// from the wallet, so the wallet is where the money goes back to: there is no
// other payment service in this path. The tests that write need
// BILLING_TEST_PG_URL, like metering_test.go.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/openova-io/openova/core/services/billing/store"
)

var (
	setupFailed = answers(http.StatusOK, `{"launched":false,"status":"failed"}`)
	isClosed    = answers(http.StatusOK, `{"status":"deleted"}`)
	itRuns      = answers(http.StatusConflict, `{"error":"it runs","status":"active"}`)
	isUsed      = answers(http.StatusConflict, `{"error":"it has ready ones","status":"failed","applications":["nextcloud","wordpress"]}`)

	// What the organizations service shows before the confirmation.
	looksFailed = answers(http.StatusOK, `{"name":"Acme GmbH","slug":"acme","status":"failed","applications":[],"closes":true}`)
	looksUsed   = answers(http.StatusOK, `{"name":"Acme GmbH","slug":"acme","status":"failed","applications":["nextcloud","wordpress"],"closes":false}`)
	looksActive = answers(http.StatusOK, `{"name":"Acme GmbH","slug":"acme","status":"active","applications":[],"closes":false}`)
	noRecord    = answers(http.StatusNotFound, `{"error":"tenant not found"}`)
)

// payBackShop is a launchShop whose organizations service answers the closure
// with `closes` and shows the Organization with `looks`.
type payBackShop struct {
	*launchShop
	mu       sync.Mutex
	closes   http.HandlerFunc
	looks    http.HandlerFunc
	closings int
	order    string
}

func newPayBackShop(t *testing.T, launch, closes http.HandlerFunc) *payBackShop {
	s := &payBackShop{launchShop: newLaunchShop(t, launch), closes: closes, looks: looksFailed}
	rest, err := url.Parse(s.h.TenantURL)
	if err != nil {
		t.Fatal(err)
	}
	proxy := httputil.NewSingleHostReverseProxy(rest)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/tenant/internal/tenants/org-a/close-unlaunched" {
			proxy.ServeHTTP(w, r)
			return
		}
		if r.Method == http.MethodGet {
			s.looks(w, r)
			return
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		s.closings++
		s.closes(w, r)
	}))
	t.Cleanup(srv.Close)
	s.h.TenantURL = srv.URL
	s.h.InternalReviewer = fakeReviewer{user: InternalCaller}
	s.scan(&s.order, `SELECT id FROM orders`)
	return s
}

// answerClosures changes what the organizations service says from now on.
func (s *payBackShop) answerClosures(closes http.HandlerFunc) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closes = closes
}

// ask is the sovereign-admin's request.
func (s *payBackShop) ask() (int, store.PayBack, string) { return s.askFor("Acme GmbH") }

// askFor is his request with the name he typed.
func (s *payBackShop) askFor(organization string) (int, store.PayBack, string) {
	w := erasureCall(s.h, "sovereign-admin", http.MethodPost, "/billing/admin/orders/"+s.order+"/pay-back",
		fmt.Sprintf(`{"reason":"the setup failed twice","organization":%q}`, organization))
	var p store.PayBack
	_ = json.Unmarshal(w.Body.Bytes(), &p)
	return w.Code, p, w.Body.String()
}

// look is what the page reads before the confirmation.
func (s *payBackShop) look() (int, payBackPreview, string) {
	w := erasureCall(s.h, "sovereign-admin", http.MethodGet, "/billing/admin/orders/"+s.order+"/pay-back", "")
	var p payBackPreview
	_ = json.Unmarshal(w.Body.Bytes(), &p)
	return w.Code, p, w.Body.String()
}

func (s *payBackShop) sweep() {
	(&SettlementLaunchReconciler{Store: s.h.Store, Launcher: s.h, PayBacks: s.h}).Sweep(context.Background())
}

func (s *payBackShop) count(what string, want int, q string) {
	s.Helper()
	var got int
	s.scan(&got, q)
	if got != want {
		s.Errorf("%s: %d, want %d", what, got, want)
	}
}

// paidBackOnce asserts the end: the wallet has the payment again, by one entry
// of the order, and the record says who, why, when and how much.
func (s *payBackShop) paidBackOnce(when string) {
	s.Helper()
	s.is(when, store.OrderPaidBack, false, fullWallet)
	s.count(when+": entries that pay back", 1, `SELECT count(*) FROM credit_ledger WHERE reason = 'order-paid-back' AND order_id = '`+s.order+`'`)
	s.count(when+": records", 1, `SELECT count(*) FROM order_pay_backs WHERE order_id = '`+s.order+`' AND paid_at IS NOT NULL
		AND amount_micro_omr = 13990000 AND requested_by = 'admin-1' AND reason = 'the setup failed twice'`)
}

// paid is what the organizations service is told when somebody orders the name.
func (s *payBackShop) paid(when string, want bool) {
	s.Helper()
	code, body := askPaid(s.h, "org-a", "Bearer "+engineToken)
	if says := fmt.Sprintf(`{"organization_id":"org-a","paid":%v}`, want); code != http.StatusOK || body != says {
		s.Errorf("%s: %d %s, want %s", when, code, body, says)
	}
}

// notPaidBack asserts that no money moved. begun: the pay-back goes on.
func (s *payBackShop) notPaidBack(when string, begun int) {
	s.Helper()
	s.count(when+": entries that pay back", 0, `SELECT count(*) FROM credit_ledger WHERE reason IN ('order-paid-back', 'voucher-returned')`)
	s.count(when+": begun", begun, `SELECT count(*) FROM order_pay_backs WHERE paid_at IS NULL`)
	s.count(when+": paid orders", 1, `SELECT count(*) FROM orders WHERE status = 'completed'`)
}

func TestPayBack_OnlyTheSovereignAdminMayAskAndSaysWhy(t *testing.T) {
	h := &Handler{} // a call that passes the checks would panic: no store
	const path = "/billing/admin/orders/11111111-1111-1111-1111-111111111111/pay-back"
	for _, role := range []string{"", "customer", "org-admin"} {
		if w := erasureCall(h, role, http.MethodPost, path, `{"reason":"x"}`); w.Code != http.StatusForbidden {
			t.Errorf("role %q: %d, want 403", role, w.Code)
		}
		if w := erasureCall(h, role, http.MethodGet, path, ""); w.Code != http.StatusForbidden {
			t.Errorf("role %q looks: %d, want 403", role, w.Code)
		}
	}
	for _, body := range []string{``, `{}`, `{"reason":"  "}`, `{"reason":"` + strings.Repeat("x", 501) + `"}`, `{"reason":"x","amount":5}`} {
		if w := erasureCall(h, "sovereign-admin", http.MethodPost, path, body); w.Code != http.StatusBadRequest {
			t.Errorf("body %.40q: %d, want 400", body, w.Code)
		}
	}
}

// The setup failed for good, with a part of the applications or none: the whole
// price goes back once, whatever is repeated, and the order is never launched
// again.
func TestPayBack_AFailedLaunchIsPaidBackOnce(t *testing.T) {
	s := newPayBackShop(t, setupFailed, isClosed)
	s.is("the setup failed", "completed", true, afterXL)
	code, first, body := s.ask()
	if code != http.StatusOK || first.OrderID != s.order || first.TenantID != "org-a" || first.AmountMicroOMR != 13_990_000 || first.PaidAt == nil {
		t.Fatalf("%d %s, want the record of the pay-back", code, body)
	}
	s.paidBackOnce("asked once")

	if code, again, body := s.ask(); code != http.StatusOK || !again.PaidAt.Equal(*first.PaidAt) {
		t.Errorf("the repeat: %d %s, want the same record", code, body)
	}
	if late, err := s.h.Store.PayOrderBack(context.Background(), &first); err != nil || !late.PaidAt.Equal(*first.PaidAt) {
		t.Errorf("an attempt that comes after the end: %+v, %v, want the same record", late, err)
	}
	// The client repeats its checkout, too: it is told what it was told, and
	// neither pays nor moves money.
	s.post("k1", xlFor("org-a"))
	s.debited(1)
	calls, closings := s.calls, s.closings
	s.launch = answers(http.StatusOK, `{"launched":true,"status":"provisioning"}`)
	s.sweep()
	s.paidBackOnce("after the repeats")
	if s.calls != calls || s.closings != closings {
		t.Errorf("%d launches and %d closures after the end, want none", s.calls-calls, s.closings-closings)
	}
	if paid, err := s.h.Store.PaidOrderOfTenant(context.Background(), "org-a"); err != nil || paid != nil {
		t.Errorf("the order still counts as paid: %v, %v", paid, err)
	}
	if err := s.h.Store.WithdrawPayBack(context.Background(), s.order, 1); err != nil {
		t.Fatal(err)
	}
	s.paidBackOnce("withdrawn after its end")
}

// Its Organization was deleted after a launch of it was taken: until now nobody
// could act on that mark.
func TestPayBack_AnOrganizationDeletedAfterItsLaunch(t *testing.T) {
	s := newPayBackShop(t, setupFailed, noRecord)
	s.looks = noRecord
	s.reportedDeleted("org-a")
	s.launch = answers(http.StatusOK, `{"launched":false,"status":"deleted"}`)
	s.sweep()
	s.ended = true
	s.is("deleted", "completed", false, afterXL)
	if code, p, body := s.look(); code != http.StatusOK || p.Refused != "" || p.Deletes || p.LaunchStartedAt == nil {
		t.Errorf("%d %s; want nothing left to delete, and when a launch was taken", code, body)
	}
	if code, _, body := s.askFor(""); code != http.StatusOK {
		t.Fatalf("%d %s", code, body)
	}
	s.ended = false
	s.paidBackOnce("asked")
}

// The question to the organizations service has no usable answer: no money
// moves, nothing launches the order meanwhile, and the sweep ends it. Until then
// the order counts as paid where its name is asked for: with the record of the
// Organization gone, no sweep could end it.
func TestPayBack_ALostAnswerIsAskedAgain(t *testing.T) {
	for name, lost := range map[string]http.HandlerFunc{
		"503":                    answers(http.StatusServiceUnavailable, `{"error":"the removal could not be announced, try again"}`),
		"no record, not deleted": answers(http.StatusNotFound, `{"error":"tenant not found"}`),
		"404 of a proxy":         answers(http.StatusNotFound, `not found`),
		"200 of something else":  answers(http.StatusOK, `{}`),
		"closed, answer cut": func(w http.ResponseWriter, _ *http.Request) {
			c, _, err := http.NewResponseController(w).Hijack()
			if err == nil {
				_ = c.Close()
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			s := newPayBackShop(t, setupFailed, lost)
			if code, p, body := s.ask(); code != http.StatusAccepted || p.PaidAt != nil {
				t.Fatalf("%d %s, want 202", code, body)
			}
			s.notPaidBack("asked", 1)
			s.paid("asked", true)
			calls := s.calls
			s.sweep()
			if s.calls != calls {
				t.Error("an order that is being paid back was offered to a launch")
			}
			if paid, err := s.h.Store.PaidOrderOfTenant(context.Background(), "org-a"); err != nil || paid != nil {
				t.Errorf("an administrator may launch it: %v, %v", paid, err)
			}
			orders, err := s.h.Store.ListRecentOrders(context.Background())
			if err != nil || len(orders) != 1 || !orders[0].PayingBack || orders[0].LaunchWaits {
				t.Errorf("the list: %+v, %v; want the order as being paid back", orders, err)
			}
			s.notPaidBack("swept", 1)
			s.paid("swept", true)
			s.answerClosures(func(w http.ResponseWriter, r *http.Request) {
				s.paid("while it is closed", true)
				isClosed(w, r)
			})
			s.sweep()
			s.paidBackOnce("the answer came")
			s.paid("the answer came", false)
		})
	}
}

// The name is asked for while the pay-back begins, is asked for twice, waits and
// ends: "not paid" is never said before the Organization is closed for good.
func TestPayBack_TheNameIsAskedForMeanwhile(t *testing.T) {
	s := newPayBackShop(t, setupFailed, noBroker)
	var closed atomic.Bool
	askName := func() {
		for range 25 {
			code, body := askPaid(s.h, "org-a", "Bearer "+engineToken)
			// Read after the answer: a closure that came first is seen.
			if code != http.StatusOK || strings.Contains(body, `"paid":false`) && !closed.Load() {
				t.Errorf("%d %s before the Organization was closed", code, body)
			}
		}
	}
	atOnce := func(do func()) {
		var wg sync.WaitGroup
		for _, f := range []func(){do, askName, do, askName} {
			wg.Add(1)
			go func() {
				defer wg.Done()
				f()
			}()
		}
		wg.Wait()
	}
	atOnce(func() {
		if code, _, body := s.ask(); code != http.StatusAccepted {
			t.Errorf("%d %s, want 202", code, body)
		}
	})
	s.notPaidBack("begun twice", 1)
	s.paid("begun twice", true)
	s.answerClosures(func(w http.ResponseWriter, r *http.Request) {
		closed.Store(true)
		isClosed(w, r)
	})
	atOnce(s.sweep)
	s.paidBackOnce("swept twice")
	s.paid("swept twice", false)
}

// The question to the organizations service hangs: the person is told in time
// that the pay-back began, his repeat moves nothing, and the sweep ends it once.
func TestPayBack_ATimedOutRequestIsRepeated(t *testing.T) {
	s := newPayBackShop(t, setupFailed, func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() })
	for range 2 {
		began := time.Now()
		if code, _, body := s.ask(); code != http.StatusAccepted {
			t.Fatalf("%d %s, want 202", code, body)
		}
		if took := time.Since(began); took > 3*time.Second {
			t.Errorf("answered after %s; the console waits 3 seconds", took)
		}
		s.notPaidBack("no answer", 1)
	}
	s.answerClosures(isClosed)
	if code, _, body := s.ask(); code != http.StatusOK {
		t.Fatalf("%d %s, want 200", code, body)
	}
	s.sweep()
	s.paidBackOnce("repeated")
}

// A launch that succeeded wins: the Organization is kept, and so is the money.
func TestPayBack_ALateLaunchWins(t *testing.T) {
	for _, late := range []bool{false, true} {
		t.Run(fmt.Sprintf("after the pay-back began=%v", late), func(t *testing.T) {
			s := newPayBackShop(t, setupFailed, itRuns)
			if late {
				s.answerClosures(noBroker)
				s.ask()
				s.notPaidBack("begun", 1)
				s.answerClosures(itRuns)
				s.sweep()
			} else if code, _, body := s.ask(); code != http.StatusConflict || !strings.Contains(body, "nothing was paid back") {
				t.Errorf("%d %s, want 409", code, body)
			}
			s.notPaidBack("it runs", 0)
			s.launch = answers(http.StatusOK, `{"launched":false,"status":"active"}`)
			s.sweep()
			s.is("active", "completed", false, afterXL)
			closings := s.closings
			if code, _, body := s.ask(); code != http.StatusConflict || !strings.Contains(body, "launched and ran") || s.closings != closings {
				t.Errorf("after it ran: %d %s, %d closures; want 409 without a question", code, body, s.closings-closings)
			}
			s.notPaidBack("asked after it ran", 0)
		})
	}
}

// An older attempt was told that the Organization runs, a newer one that it is
// closed: the closure is final, so the older one takes nothing away.
func TestPayBack_AnOlderAttemptDoesNotWithdrawANewerOne(t *testing.T) {
	s := newPayBackShop(t, setupFailed, nil)
	s.answerClosures(func(w http.ResponseWriter, r *http.Request) {
		if _, ok, err := s.h.Store.TryPayBack(r.Context(), s.order); err != nil || !ok {
			t.Error(ok, err)
		}
		itRuns(w, r)
	})
	if code, _, body := s.ask(); code != http.StatusConflict {
		t.Fatalf("%d %s", code, body)
	}
	s.notPaidBack("withdrawn by the older", 1)
	s.answerClosures(isClosed)
	s.sweep()
	s.paidBackOnce("the newer went on")
}

// The closure is confirmed, and an attempt that was told otherwise took the
// record away before the money moved: the closure counts, with its record.
func TestPayBack_AWithdrawnRecordIsWrittenAgainAfterTheClosure(t *testing.T) {
	s := newPayBackShop(t, setupFailed, nil)
	s.answerClosures(func(w http.ResponseWriter, r *http.Request) {
		if err := s.h.Store.WithdrawPayBack(r.Context(), s.order, 1); err != nil {
			t.Error(err)
		}
		isClosed(w, r)
	})
	if code, _, body := s.ask(); code != http.StatusOK {
		t.Fatalf("%d %s", code, body)
	}
	s.paidBackOnce("closed")
}

// The process ends between any two steps; the next one goes on.
func TestPayBack_ACrashBetweenAnyTwoStepsIsPickedUp(t *testing.T) {
	ctx := context.Background()
	for name, until := range map[string]func(s *payBackShop, p *store.PayBack){
		"begun": func(*payBackShop, *store.PayBack) {},
		"asked": func(s *payBackShop, p *store.PayBack) { _, _, _ = s.h.Store.TryPayBack(ctx, p.OrderID) },
		"closed": func(s *payBackShop, p *store.PayBack) {
			_, _, _ = s.h.Store.TryPayBack(ctx, p.OrderID)
			if err := s.h.closeOrganization(ctx, p.TenantID, p.Change); err != nil {
				s.Fatal(err)
			}
		},
		"closed, and billing was told": func(s *payBackShop, _ *store.PayBack) { s.reportedDeleted("org-a") },
		"the money transaction was cut": func(s *payBackShop, p *store.PayBack) {
			s.exec(`ALTER TABLE order_pay_backs ADD CONSTRAINT cut CHECK (paid_at IS NULL)`)
			if _, err := s.h.Store.PayOrderBack(ctx, p); err == nil {
				s.Fatal("a cut transaction reports success")
			}
			s.exec(`ALTER TABLE order_pay_backs DROP CONSTRAINT cut`)
		},
	} {
		t.Run(name, func(t *testing.T) {
			s := newPayBackShop(t, setupFailed, isClosed)
			p, err := s.h.Store.BeginPayBack(ctx, strings.ToUpper(s.order), "admin-1", "the setup failed twice")
			if err != nil {
				t.Fatal(err)
			}
			until(s, p)
			s.notPaidBack("cut", 1)
			s.sweep()
			s.paidBackOnce("the next sweep")
		})
	}
}

// The request, its repeat and the sweep at the same moment, all closed: the
// money moves once.
func TestPayBack_AtTheSameMoment(t *testing.T) {
	s := newPayBackShop(t, setupFailed, isClosed)
	var all sync.WaitGroup
	for i := range 8 {
		all.Add(1)
		go func() {
			defer all.Done()
			if i%2 == 0 {
				s.sweepPayBacks()
			} else if code, _, body := s.ask(); code != http.StatusOK {
				t.Errorf("%d %s, want 200", code, body)
			}
		}()
	}
	all.Wait()
	s.paidBackOnce("all of them")
}

func (s *payBackShop) sweepPayBacks() { s.h.resumePayBacks(context.Background(), 10) }

// A billing of the release before pays the deleted Organization's order back
// while a pay-back of it is open: the record is ended with that amount.
func TestPayBack_PaidBackByTheReleaseBeforeMeanwhile(t *testing.T) {
	s := newPayBackShop(t, setupFailed, noBroker)
	s.ask()
	s.exec(`INSERT INTO credit_ledger (customer_id, amount_omr, amount_micro_omr, reason, order_id)
		SELECT customer_id, 0, 13990000, 'order-paid-back', id FROM orders`)
	s.exec(`UPDATE orders SET status = 'refunded'`)
	s.answerClosures(isClosed)
	s.sweep()
	s.paidBackOnce("swept")
}

// What billing pays back by itself is in the same record.
func TestPayBack_WhatBillingPaysBackIsRecorded(t *testing.T) {
	s := newPayBackShop(t, noBroker, isClosed)
	s.launch = answers(http.StatusOK, `{"launched":false,"status":"deleted"}`)
	s.sweep()
	s.is("deleted before any launch", store.OrderPaidBack, false, fullWallet)
	s.count("records", 1, `SELECT count(*) FROM order_pay_backs WHERE order_id = '`+s.order+`' AND requested_by = 'billing'
		AND paid_at IS NOT NULL AND amount_micro_omr = 13990000`)
}

func TestPayBack_WhatIsNotOneToPayBack(t *testing.T) {
	for name, tc := range map[string]struct {
		change string
		why    string
	}{
		"not paid":                        {`UPDATE orders SET status = 'pending'`, "not a paid order"},
		"no Organization":                 {`UPDATE orders SET tenant_id = ''`, "not a paid order"},
		"paid back before the record was": {`UPDATE orders SET status = 'refunded'`, "already paid back"},
		"deleted, and nobody knows more":  {`UPDATE orders SET launch_state = 'gone'`, "not known"},
		"no payment in the ledger":        {`DELETE FROM credit_ledger WHERE reason = 'order-payment'`, "no full payment"},
	} {
		t.Run(name, func(t *testing.T) {
			s := newPayBackShop(t, setupFailed, isClosed)
			s.exec(tc.change)
			if code, _, body := s.ask(); code != http.StatusConflict || !strings.Contains(body, tc.why) || s.closings != 0 {
				t.Errorf("%d %s, %d closures; want 409, %q and none", code, body, s.closings, tc.why)
			}
			s.count("records", 0, `SELECT count(*) FROM order_pay_backs`)
			s.count("entries", 0, `SELECT count(*) FROM credit_ledger WHERE reason = 'order-paid-back'`)
		})
	}
	s := newPayBackShop(t, setupFailed, isClosed)
	for _, s.order = range []string{"not-an-id", "11111111-1111-1111-1111-111111111111"} {
		if code, _, body := s.ask(); code != http.StatusNotFound {
			t.Errorf("%s: %d %s, want 404", s.order, code, body)
		}
	}
}

// The pay-back deletes the Organization for good, so the request carries its name,
// compared on the server with the name of this moment.
func TestPayBack_TheNameIsTyped(t *testing.T) {
	s := newPayBackShop(t, setupFailed, isClosed)
	code, p, body := s.look()
	if code != http.StatusOK || !p.Deletes || p.Refused != "" || p.Organization == nil || p.Organization.Name != "Acme GmbH" ||
		p.Organization.Slug != "acme" || p.OrderID != s.order || p.LaunchStartedAt == nil {
		t.Errorf("%d %s; want the Organization that is deleted", code, body)
	}
	for _, typed := range []string{"", "Acme", "acme", "ACME GMBH", "Acme GmbH and more"} {
		if code, _, body := s.askFor(typed); code != http.StatusBadRequest || !strings.Contains(body, "nothing was paid back") {
			t.Errorf("typed %q: %d %s, want 400", typed, code, body)
		}
	}
	s.notPaidBack("not confirmed", 0)
	// It got another name after the page was read: the one that was typed is not
	// the one that would be deleted.
	s.looks = answers(http.StatusOK, `{"name":"Other GmbH","slug":"acme","status":"failed","applications":[],"closes":true}`)
	if code, _, body := s.ask(); code != http.StatusBadRequest {
		t.Errorf("renamed: %d %s, want 400", code, body)
	}
	if s.closings != 0 {
		t.Errorf("%d closures without a confirmation, want none", s.closings)
	}
	s.notPaidBack("renamed", 0)
	s.looks = looksFailed
	if code, _, body := s.askFor(" Acme GmbH "); code != http.StatusOK {
		t.Fatalf("%d %s, want 200", code, body)
	}
	s.paidBackOnce("confirmed")
	if code, p, body := s.look(); code != http.StatusOK || !strings.Contains(p.Refused, "already paid back") || p.Deletes {
		t.Errorf("after the end: %d %s", code, body)
	}
}

// A setup is marked failed when one Application takes over ten minutes. When the
// customer uses the Organization, nothing begins; when an Application comes up
// between the look and the closure, the closure is refused and the pay-back is
// withdrawn.
func TestPayBack_AnOrganizationInUseIsKept(t *testing.T) {
	for name, tc := range map[string]struct {
		looks, closes http.HandlerFunc
		why           string
		closings      int
	}{
		"in use":                {looksUsed, isClosed, "nextcloud, wordpress", 0},
		"active":                {looksActive, isClosed, `\"active\"`, 0},
		"it came up at the end": {looksFailed, isUsed, "nextcloud, wordpress", 1},
		"no record of it":       {noRecord, isClosed, "not known that it was deleted", 0},
	} {
		t.Run(name, func(t *testing.T) {
			s := newPayBackShop(t, setupFailed, tc.closes)
			s.looks = tc.looks
			code, _, body := s.ask()
			if code != http.StatusConflict || !strings.Contains(body, tc.why) || !strings.Contains(body, "nothing was paid back") || s.closings != tc.closings {
				t.Errorf("%d %s after %d closures; want 409, %q and %d", code, body, s.closings, tc.why, tc.closings)
			}
			s.notPaidBack("kept", 0)
			if code, p, body := s.look(); tc.closings == 0 && (code != http.StatusOK || p.Refused == "" || p.Deletes) {
				t.Errorf("before the confirmation: %d %s; want the reason", code, body)
			}
			s.is("kept", "completed", true, afterXL)
		})
	}
}

// Nobody knows what would be deleted: nothing begins.
func TestPayBack_AnUnreadOrganizationBeginsNothing(t *testing.T) {
	for name, looks := range map[string]http.HandlerFunc{
		"503":                         answers(http.StatusServiceUnavailable, `{"error":"the Applications of the Organization cannot be read, try again"}`),
		"a release without the route": answers(http.StatusMethodNotAllowed, "Method Not Allowed"),
		"an answer without a name":    answers(http.StatusOK, `{"status":"failed","closes":true}`),
		"an answer without a verdict": answers(http.StatusOK, `{"name":"Acme GmbH","status":"failed"}`),
		"no answer":                   func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() },
	} {
		t.Run(name, func(t *testing.T) {
			s := newPayBackShop(t, setupFailed, isClosed)
			s.looks = looks
			began := time.Now()
			if code, _, body := s.ask(); code != http.StatusServiceUnavailable || !strings.Contains(body, "nothing was paid back") || s.closings != 0 {
				t.Errorf("%d %s after %d closures, want 503 and none", code, body, s.closings)
			}
			if took := time.Since(began); took > 3*time.Second {
				t.Errorf("answered after %s; the console waits 3 seconds", took)
			}
			if code, _, body := s.look(); code != http.StatusServiceUnavailable {
				t.Errorf("before the confirmation: %d %s, want 503", code, body)
			}
			s.notPaidBack("not read", 0)
		})
	}
}

// withVoucher redeems the voucher WELCOME of 20 OMR with the order, as the
// checkout does it.
func (s *payBackShop) withVoucher() {
	s.Helper()
	s.exec(`INSERT INTO promo_codes (code, credit_omr, active, max_redemptions, times_redeemed) VALUES ('WELCOME', 20, true, 1, 1)`)
	s.exec(`INSERT INTO promo_redemptions (customer_id, code) SELECT customer_id, 'WELCOME' FROM orders`)
	s.exec(`INSERT INTO credit_ledger (customer_id, amount_omr, reason) SELECT customer_id, 20, 'promo:WELCOME' FROM orders`)
	s.exec(`UPDATE orders SET promo_code = 'WELCOME'`)
}

// walletIs asserts the balance of the credit account, in micro-OMR.
func (s *payBackShop) walletIs(when string, want int64) {
	s.Helper()
	var balance int64
	s.scan(&balance, `SELECT SUM(amount_omr::bigint * 1000000 + amount_micro_omr) FROM credit_ledger`)
	if balance != want {
		s.Errorf("%s: balance %d, want %d", when, balance, want)
	}
}

// reversed asserts that every entry of a pay-back names the entries it
// reverses, and that each side is exactly the other one: their sum is zero.
func (s *payBackShop) reversed(when, reversal string, want int) {
	s.Helper()
	s.count(when+": reversals of "+reversal, want, `SELECT count(*) FROM credit_ledger WHERE reason = '`+reversal+`'`)
	s.count(when+": exact reversals of "+reversal, want, `SELECT count(*) FROM credit_ledger r WHERE r.reason = '`+reversal+`'
		AND 0 = r.amount_omr::bigint * 1000000 + r.amount_micro_omr + (
			SELECT SUM(l.amount_omr::bigint * 1000000 + l.amount_micro_omr) FROM credit_ledger l
			 WHERE l.customer_id = r.customer_id AND r.metadata->'reverses' ? l.id::text)`)
}

// The credit of the voucher of the order goes back to the voucher, whole or not
// at all; the wallet never falls below zero and never keeps what went back.
func TestPayBack_TheVoucherOfTheOrder(t *testing.T) {
	for name, tc := range map[string]struct {
		change   string
		returned bool
		balance  int64
	}{
		"goes back": {`SELECT 1`, true, fullWallet},
		"its rest was spent": {`INSERT INTO credit_ledger (customer_id, amount_omr, reason)
			SELECT id, -101, 'spent' FROM customers`, false, 19_000_000},
		"retired": {`UPDATE promo_codes SET deleted_at = now()`, false, fullWallet + 20_000_000},
		"stopped": {`UPDATE promo_codes SET active = false`, false, fullWallet + 20_000_000},
	} {
		t.Run(name, func(t *testing.T) {
			s := newPayBackShop(t, setupFailed, isClosed)
			s.withVoucher()
			s.exec(tc.change)
			code, p, body := s.ask()
			if code != http.StatusOK || (p.VoucherCode == "WELCOME") != tc.returned || (p.VoucherMicroOMR == 20_000_000) != tc.returned {
				t.Fatalf("%d %s, want returned %v", code, body, tc.returned)
			}
			s.ask()
			s.sweep()
			s.walletIs("paid back", tc.balance)
			left := 1
			if tc.returned {
				left = 0
			}
			s.count("redemptions", left, `SELECT count(*) FROM promo_redemptions`)
			s.count("times redeemed", left, `SELECT times_redeemed FROM promo_codes`)
			s.count("entries of the voucher's return", 1-left, `SELECT count(*) FROM credit_ledger WHERE reason = 'voucher-returned' AND order_id = '`+s.order+`'`)
			if tc.returned {
				ctx := context.Background()
				var customer string
				s.scan(&customer, `SELECT id FROM customers`)
				if credit, err := s.h.Store.RedeemPromoCode(ctx, customer, "WELCOME"); err != nil || credit != 20 {
					t.Errorf("the voucher is not redeemable again: %d, %v", credit, err)
				}
			}
		})
	}
}

// What goes back is what the ledger holds, not what a definition says today: the
// voucher, the price of the order's line and the order's own columns may all
// have changed since the purchase.
func TestPayBack_TheAmountsAreThoseOfTheLedger(t *testing.T) {
	for name, change := range map[string]string{
		"the voucher was raised":     `UPDATE promo_codes SET credit_omr = 50`,
		"the voucher was lowered":    `UPDATE promo_codes SET credit_omr = 5`,
		"the voucher is worth none":  `UPDATE promo_codes SET credit_omr = 0`,
		"the order's price was cut":  `UPDATE orders SET amount_baisa = 9000, amount_omr = 9`,
		"the order's price is zero":  `UPDATE orders SET amount_baisa = 0, amount_omr = 0`,
		"nothing changed":            `SELECT 1`,
		"paid in whole units before": `UPDATE credit_ledger SET amount_omr = -13, amount_micro_omr = -990000 WHERE reason = 'order-payment'`,
	} {
		t.Run(name, func(t *testing.T) {
			s := newPayBackShop(t, setupFailed, isClosed)
			s.withVoucher()
			s.exec(change)
			code, p, body := s.ask()
			if code != http.StatusOK || p.AmountMicroOMR != 13_990_000 || p.VoucherMicroOMR != 20_000_000 {
				t.Fatalf("%d %s, want 13.990 and the voucher's 20 of the purchase", code, body)
			}
			s.walletIs("paid back", fullWallet)
			s.reversed("paid back", "order-paid-back", 1)
			s.reversed("paid back", "voucher-returned", 1)
		})
	}
}

// orderAgain redeems the voucher again, now worth credit OMR, with a second order of 3 OMR.
func (s *payBackShop) orderAgain(credit int) {
	s.Helper()
	ctx := context.Background()
	s.exec(fmt.Sprintf(`UPDATE promo_codes SET credit_omr = %d`, credit))
	var customer string
	s.scan(&customer, `SELECT id FROM customers`)
	if _, err := s.h.Store.RedeemPromoCode(ctx, customer, "WELCOME"); err != nil {
		s.Fatal(err)
	}
	s.exec(`INSERT INTO orders (customer_id, tenant_id, plan_id, amount_omr, amount_baisa, status, promo_code, launch_state)
		SELECT customer_id, 'org-a', plan_id, 3, 3000, 'completed', 'WELCOME', 'waits' FROM orders`)
	s.scan(&s.order, `SELECT id FROM orders WHERE amount_baisa = 3000`)
	if err := s.h.Store.SpendCredit(ctx, customer, s.order, 3000); err != nil {
		s.Fatal(err)
	}
}

// The same voucher is redeemed again after its return, at another value, with
// another order: the second pay-back reverses the second entry.
func TestPayBack_AVoucherReturnedTwice(t *testing.T) {
	s := newPayBackShop(t, setupFailed, isClosed)
	s.withVoucher()
	if code, _, body := s.ask(); code != http.StatusOK {
		t.Fatalf("%d %s", code, body)
	}
	s.orderAgain(7)
	code, p, body := s.ask()
	if code != http.StatusOK || p.AmountMicroOMR != 3_000_000 || p.VoucherMicroOMR != 7_000_000 {
		t.Fatalf("%d %s, want 3 and the voucher's 7", code, body)
	}
	s.walletIs("both paid back", fullWallet)
	s.reversed("both paid back", "order-paid-back", 2)
	s.reversed("both paid back", "voucher-returned", 2)
	s.count("times redeemed", 0, `SELECT times_redeemed FROM promo_codes`)
}

// No ledger entry says what the voucher gave: nothing is taken for it.
func TestPayBack_AVoucherWithoutItsEntry(t *testing.T) {
	s := newPayBackShop(t, setupFailed, isClosed)
	s.withVoucher()
	s.exec(`DELETE FROM credit_ledger WHERE reason = 'promo:WELCOME'`)
	if code, p, body := s.ask(); code != http.StatusOK || p.VoucherCode != "" {
		t.Fatalf("%d %s, want no voucher returned", code, body)
	}
	s.walletIs("paid back", fullWallet)
	s.count("redemptions", 1, `SELECT count(*) FROM promo_redemptions`)
}

// The second redemption has no entry: the one of the first, which its return
// reversed, is not taken a second time.
func TestPayBack_AnEntryIsReversedOnce(t *testing.T) {
	s := newPayBackShop(t, setupFailed, isClosed)
	s.withVoucher()
	if code, _, body := s.ask(); code != http.StatusOK {
		t.Fatalf("%d %s", code, body)
	}
	s.orderAgain(7)
	s.exec(`DELETE FROM credit_ledger WHERE reason = 'promo:WELCOME' AND amount_omr = 7`)
	if code, p, body := s.ask(); code != http.StatusOK || p.VoucherCode != "" {
		t.Fatalf("%d %s, want no voucher returned", code, body)
	}
	s.walletIs("both paid back", fullWallet)
	s.reversed("both paid back", "voucher-returned", 1)
}

// Sixteen requests and sweeps while the organizations service first keeps the
// Organization and then closes it: withdrawals cross begun and paid ones. A
// panic of any of them ends the test run.
func TestPayBack_WithdrawalsAtTheSameMoment(t *testing.T) {
	s := newPayBackShop(t, setupFailed, nil)
	began, closed := time.Now(), false
	s.answerClosures(func(w http.ResponseWriter, r *http.Request) { // under s.mu
		if closed = closed || time.Since(began) >= 15*time.Millisecond; closed {
			isClosed(w, r)
			return
		}
		itRuns(w, r)
	})
	var all sync.WaitGroup
	for i := range 16 {
		all.Add(1)
		go func() {
			defer all.Done()
			time.Sleep(time.Duration(i*2) * time.Millisecond)
			if i%4 == 0 {
				s.sweepPayBacks()
			} else if code, _, body := s.ask(); code != http.StatusOK && code != http.StatusConflict {
				t.Errorf("%d %s, want 200 or 409", code, body)
			}
		}()
	}
	all.Wait()
	s.ask()
	s.paidBackOnce("all of them")
}

// Another request withdrew the record before this one asked: nobody goes on with
// it, so the answer is a refusal and not "it began".
func TestPayBack_WithdrawnByAnotherRequest(t *testing.T) {
	ctx := context.Background()
	s := newPayBackShop(t, setupFailed, isClosed)
	p, err := s.h.Store.BeginPayBack(ctx, s.order, "admin-1", "the setup failed twice")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.h.Store.WithdrawPayBack(ctx, s.order, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := s.h.finishPayBack(ctx, p); !errors.Is(err, errWithdrawn) || s.closings != 0 {
		t.Errorf("%v after %d closures, want errWithdrawn and none", err, s.closings)
	}
	s.notPaidBack("withdrawn", 0)
}

// A withdrawal and the money's transaction at the same moment wait for each
// other on the row of the customer.
func TestPayBack_AWithdrawalWaitsForTheCustomersRow(t *testing.T) {
	ctx := context.Background()
	s := newPayBackShop(t, setupFailed, isClosed)
	p, err := s.h.Store.BeginPayBack(ctx, s.order, "admin-1", "the setup failed twice")
	if err != nil {
		t.Fatal(err)
	}
	money, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := money.ExecContext(ctx, `SELECT 1 FROM customers FOR UPDATE`); err != nil {
		t.Fatal(err)
	}
	short, cancel := context.WithTimeout(ctx, 300*time.Millisecond)
	defer cancel()
	if err := s.h.Store.WithdrawPayBack(short, s.order, 0); err == nil {
		t.Error("the withdrawal did not wait for the customer's row")
	}
	if err := money.Rollback(); err != nil {
		t.Fatal(err)
	}
	s.count("records under the money's transaction", 1, `SELECT count(*) FROM order_pay_backs`)
	for range 20 {
		n, _, err := s.h.Store.TryPayBack(ctx, s.order)
		if err != nil {
			t.Fatal(err)
		}
		var all sync.WaitGroup
		all.Add(2)
		go func() {
			defer all.Done()
			if err := s.h.Store.WithdrawPayBack(ctx, s.order, n); err != nil {
				t.Error(err)
			}
		}()
		go func() {
			defer all.Done()
			if _, err := s.h.Store.PayOrderBack(ctx, p); err != nil {
				t.Error(err)
			}
		}()
		all.Wait()
	}
	s.paidBackOnce("both")
}

// A redemption, a checkout's debit and a pay-back of one customer take the
// customer's row first and the voucher's after it: none of them waits for the
// other in a circle.
func TestPayBack_ARedemptionAtTheSameMoment(t *testing.T) {
	ctx := context.Background()
	for range 10 {
		s := newPayBackShop(t, setupFailed, isClosed)
		s.withVoucher()
		s.exec(`UPDATE promo_codes SET max_redemptions = 0`)
		var customer string
		s.scan(&customer, `SELECT id FROM customers`)
		var all sync.WaitGroup
		for range 6 {
			all.Add(1)
			go func() {
				defer all.Done()
				var refused *store.PromoCodeError
				if _, err := s.h.Store.RedeemPromoCode(ctx, customer, "WELCOME"); err != nil && !errors.As(err, &refused) {
					t.Errorf("the redemption: %v", err)
				}
			}()
		}
		all.Add(1)
		go func() {
			defer all.Done()
			if code, _, body := s.ask(); code != http.StatusOK {
				t.Errorf("the pay-back: %d %s", code, body)
			}
		}()
		all.Wait()
	}
}
