package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/openova-io/openova/core/services/tenant/store"
)

// offer is billing's settlement offering the paid order.
func offer(t *testing.T, h *Handler, s paidStore) (code int, launched bool) {
	t.Helper()
	rec := httptest.NewRecorder()
	h.launchPaid(rec, httptest.NewRequest(http.MethodPost, "/", nil), s, "t-1", launchRequest{})
	var answer struct {
		Launched bool `json:"launched"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &answer)
	return rec.Code, answer.Launched
}

// givenUp is an order whose workflow ended before billing launched it.
func givenUp(t *testing.T) *oneTenantStore {
	t.Helper()
	s := parkedOrder()
	c := &ConsumerHandler{}
	if err := c.onProvisionFailed(context.Background(), s, ended("provision.failed", `{"error":"no answer in time"}`)); err != nil {
		t.Fatal(err)
	}
	return s
}

// The word that provisioning gave up can come before the launch. The order
// stays where it can be paid and where billing's settlement launches it, and
// that launch gets a mark, because the workflow of the first one is gone.
func TestProvisionFailedBeforeTheLaunch_BillingStillLaunchesIt(t *testing.T) {
	s := givenUp(t)
	if s.t.Status != statusPendingPayment || !s.t.LaunchGivenUp || s.reason == "" {
		t.Fatalf("status %q, given up %v, reason %q, want pending_payment, given up and why", s.t.Status, s.t.LaunchGivenUp, s.reason)
	}
	if got := paymentRefusal(&s.t); got != "" {
		t.Errorf("the payment is refused with %q, and billing has not said that it is paid", got)
	}
	prod := &recordingProducer{}
	h := &Handler{Producer: prod}
	if code, launched := offer(t, h, s); code != http.StatusOK || !launched || s.t.Status != statusProvisioning {
		t.Fatalf("the offer: %d, launched %v, status %q, want a launch", code, launched, s.t.Status)
	}
	created := eventsByType(prod.published, "tenant.created")
	if s.t.LaunchGivenUp {
		t.Error("the launched order is still called given up")
	}
	if len(created) != 1 || s.t.LaunchRun == "" {
		t.Fatalf("%d tenant.created, mark %q, want one with a mark", len(created), s.t.LaunchRun)
	}
	var sent struct {
		LaunchRun string `json:"launch_run"`
	}
	if err := json.Unmarshal(created[0].Data, &sent); err != nil || sent.LaunchRun != s.t.LaunchRun {
		t.Errorf("tenant.created carries the mark %q (%v), want %q", sent.LaunchRun, err, s.t.LaunchRun)
	}
}

// The administrator can launch it as well, once billing says that it is paid;
// it is launched with what was paid.
func TestSetStatus_LaunchesOnlyWhatBillingSaysIsPaid(t *testing.T) {
	const paid = `{"order_id":"o-1","package_sku":"plan.s","cart":{"plan_id":"s","apps":["wordpress"]}}`
	for name, tc := range map[string]struct {
		code     int
		body     string
		want     int
		launches int
	}{
		"paid":                     {http.StatusOK, paid, http.StatusOK, 1},
		"not paid":                 {http.StatusNotFound, `{"error":"no paid order"}`, http.StatusConflict, 0},
		"billing does not know":    {http.StatusInternalServerError, "", http.StatusServiceUnavailable, 0},
		"an answer without its id": {http.StatusOK, `{}`, http.StatusServiceUnavailable, 0},
	} {
		t.Run(name, func(t *testing.T) {
			billing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/billing/tenants/t-1/paid-order" || r.Header.Get("Authorization") != "the administrator" {
					t.Errorf("billing is asked at %s by %q", r.URL.Path, r.Header.Get("Authorization"))
				}
				w.WriteHeader(tc.code)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer billing.Close()
			s, prod := givenUp(t), &recordingProducer{}
			h := &Handler{Producer: prod, BillingURL: billing.URL}
			if code := setTo(h, s, statusProvisioning); code != tc.want {
				t.Errorf("answer %d, want %d", code, tc.want)
			}
			if n := len(eventsByType(prod.published, "tenant.created")); n != tc.launches {
				t.Errorf("%d launches, want %d", n, tc.launches)
			}
			if tc.launches == 0 && (s.t.Status != statusPendingPayment || !s.t.LaunchGivenUp) {
				t.Errorf("the order was changed: status %q, given up %v", s.t.Status, s.t.LaunchGivenUp)
			}
			if tc.launches == 1 && (s.got.OrderID != "o-1" || s.got.Cart == nil || len(s.got.Cart.Apps) != 1) {
				t.Errorf("launched with %+v, want what was paid", s.got)
			}
		})
	}
}

// setTo is the administrator setting a status.
func setTo(h *Handler, s adminStore, status string) int {
	rec := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodPut, "/", nil)
	r.Header.Set("Authorization", "the administrator")
	h.setStatus(rec, r, s, "t-1", status)
	return rec.Code
}

// provisioning asks for a launch and is never written as a status; and no
// status says of an order that was never launched that it runs.
func TestSetStatus_KeepsTheRecordTrue(t *testing.T) {
	for _, tc := range []struct{ from, to string }{
		{"active", statusProvisioning},
		{"suspended", statusProvisioning},
		{statusDeleted, statusProvisioning},
		{statusPendingPayment, "active"},
		{statusPendingPayment, "suspended"},
	} {
		s, prod := parkedOrder(), &recordingProducer{}
		s.t.Status = tc.from
		if code := setTo(&Handler{Producer: prod}, s, tc.to); code != http.StatusConflict || s.t.Status != tc.from || len(prod.published) != 0 {
			t.Errorf("%s set to %s: %d, status %q, %d events, want a refusal and no change", tc.from, tc.to, code, s.t.Status, len(prod.published))
		}
	}
	s := parkedOrder()
	s.t.Status = "active"
	if code := setTo(&Handler{}, s, "suspended"); code != http.StatusOK || s.t.Status != "suspended" {
		t.Errorf("active set to suspended: %d, status %q", code, s.t.Status)
	}
}

// waitingStore is a store whose launch waits for another change.
type waitingStore struct{ *oneTenantStore }

func (waitingStore) LaunchTenant(ctx context.Context, _, _, _, _ string, _ store.Commerce) (*store.Tenant, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

// A person who waits for another change is told so while he still waits.
func TestAdminRelaunch_SaysThatAnotherChangeRuns(t *testing.T) {
	rec := httptest.NewRecorder()
	begun := time.Now()
	(&Handler{}).adminRelaunch(rec, httptest.NewRequest(http.MethodPut, "/", nil), waitingStore{parkedOrder()}, "t-1", statusFailed, store.Commerce{})
	if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), "still running, try again") {
		t.Errorf("%d %s, want that another change runs", rec.Code, rec.Body)
	}
	if took := time.Since(begun); took > 2*userWait {
		t.Errorf("he waited %s", took)
	}
}

// answeringStore is a store whose every change ends with one error, at once.
type answeringStore struct {
	*oneTenantStore
	err error
}

func (s answeringStore) LaunchTenant(context.Context, string, string, string, string, store.Commerce) (*store.Tenant, error) {
	return nil, s.err
}

func (s answeringStore) UpdateTenant(context.Context, string, func(*store.Tenant) error) (*store.Tenant, error) {
	return nil, s.err
}

// The end of the wait can come back from the database, as an error of its own
// and before the handler's time is over. The person is told the same.
func TestAWaitTheDatabaseEndedIsAnsweredLikeEveryOther(t *testing.T) {
	database := errors.New("(InternalError) i/o timeout")
	inVain := answeringStore{parkedOrder(), fmt.Errorf("store: update tenant: %w: %w", store.ErrAnotherChange, database)}
	broken := answeringStore{parkedOrder(), database}
	change := func(s answeringStore) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		_, refused := changeOrganization(rec, httptest.NewRequest(http.MethodPut, "/", nil), s, "t-1", "missing", "failed", func(*store.Tenant) error { return nil })
		if refused != nil {
			t.Errorf("a failure of the store is answered here and is no refusal, got %v", refused)
		}
		return rec
	}
	relaunch := func(s answeringStore) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		(&Handler{}).adminRelaunch(rec, httptest.NewRequest(http.MethodPut, "/", nil), s, "t-1", statusFailed, store.Commerce{})
		return rec
	}
	for name, send := range map[string]func(answeringStore) *httptest.ResponseRecorder{"change": change, "relaunch": relaunch} {
		if rec := send(inVain); rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), "another change of this organization is still running, try again") {
			t.Errorf("%s, waited in vain: %d %s, want that another change runs", name, rec.Code, rec.Body)
		}
		if rec := send(broken); strings.Contains(rec.Body.String(), "another change of this organization") {
			t.Errorf("%s, the database failed: %d %s, and no other change runs", name, rec.Code, rec.Body)
		}
	}
}

// A launch that was written and never announced is announced by the next offer,
// once its own process had its time.
func TestLaunchPaid_AnnouncesWhatWasOnlyWritten(t *testing.T) {
	prod := &recordingProducer{}
	h := &Handler{Producer: prod}
	s := parkedOrder()
	ctx := context.Background()
	if got, err := s.LaunchTenant(ctx, "t-1", statusPendingPayment, statusProvisioning, "", store.Commerce{}); err != nil || got == nil {
		t.Fatal(got, err)
	}
	if code, launched := offer(t, h, s); code != http.StatusOK || launched || len(prod.published) != 0 {
		t.Fatalf("while its own process announces it: %d, launched %v, %d events", code, launched, len(prod.published))
	}
	past := time.Now().Add(-time.Second)
	s.t.AnnounceBy = &past
	if code, launched := offer(t, h, s); code != http.StatusOK || !launched || len(eventsByType(prod.published, "tenant.created")) != 1 {
		t.Fatalf("overdue: %d, launched %v, %d events, want it announced", code, launched, len(prod.published))
	}
	n := len(prod.published)
	if _, launched := offer(t, h, s); launched || len(prod.published) != n {
		t.Error("an announced launch is announced again")
	}
}
