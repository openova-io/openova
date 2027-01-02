package handlers

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/openova-io/openova/core/services/shared/events"
)

const paidPlanS = `{"order_id":"o-1","package_sku":"plan.s","addons":[],"cart":{"plan_id":"s","apps":["wordpress"],"addons":[]}}`

// paidPlanSOrder is the record of a paid order for plan s that has the status
// given; its record was changed since to plan xl with an add-on, and has one
// application more.
func paidPlanSOrder(status string) *oneTenantStore {
	s := parkedOrder()
	s.t.Status, s.t.OrderID, s.t.PackageSKU = status, "o-1", "plan.s"
	return s
}

// sentLaunch is the one tenant.created that went out.
func sentLaunch(t *testing.T, prod *recordingProducer) events.TenantCreatedPayload {
	t.Helper()
	created := eventsByType(prod.published, "tenant.created")
	if len(created) != 1 {
		t.Fatalf("%d launches announced, want 1", len(created))
	}
	var p events.TenantCreatedPayload
	if err := json.Unmarshal(created[0].Data, &p); err != nil {
		t.Fatal(err)
	}
	return p
}

// "Launch again" launches what billing says was paid, whatever the record says
// meanwhile, and nothing without billing's word. The applications have no
// price: one the owner added stays.
func TestSetStatus_LaunchesAgainWhatWasPaid(t *testing.T) {
	for name, tc := range map[string]struct {
		code int
		body string
		want int
	}{
		"paid":                  {http.StatusOK, paidPlanS, http.StatusOK},
		"not paid":              {http.StatusNotFound, `{"error":"no paid order"}`, http.StatusConflict},
		"billing does not know": {http.StatusInternalServerError, "", http.StatusServiceUnavailable},
	} {
		for _, from := range []string{statusFailed, statusProvisioning} {
			t.Run(name+", "+from, func(t *testing.T) {
				billing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					w.WriteHeader(tc.code)
					_, _ = w.Write([]byte(tc.body))
				}))
				defer billing.Close()
				s, prod := paidPlanSOrder(from), &recordingProducer{}
				before := s.t
				if code := setTo(&Handler{Producer: prod, BillingURL: billing.URL}, s, statusProvisioning); code != tc.want {
					t.Fatalf("launch again: %d, want %d", code, tc.want)
				}
				if tc.want != http.StatusOK {
					if len(prod.published) != 0 || !reflect.DeepEqual(s.t, before) {
						t.Errorf("refused, and %d events went out and the record is %+v", len(prod.published), s.t)
					}
					return
				}
				p := sentLaunch(t, prod)
				if p.PlanID != "s" || p.PackageSKU != "plan.s" || p.OrderID != "o-1" || len(p.Addons) != 0 {
					t.Errorf("launched with plan %q, package %q, add-ons %v of order %q, want plan s and no add-on", p.PlanID, p.PackageSKU, p.Addons, p.OrderID)
				}
				if want := []string{"wordpress", "nextcloud"}; !reflect.DeepEqual(p.Apps, want) {
					t.Errorf("the applications are %v, want %v", p.Apps, want)
				}
			})
		}
	}
}

// A record that claims a payment is not believed, also when it names no order.
func TestSetStatus_ARecordsOwnClaimOfAPaymentIsNoPayment(t *testing.T) {
	billing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}))
	defer billing.Close()
	s, prod := paidPlanSOrder(statusFailed), &recordingProducer{}
	s.t.OrderID, s.t.PrepaidAmount = "", "5.990"
	if code := setTo(&Handler{Producer: prod, BillingURL: billing.URL}, s, statusProvisioning); code != http.StatusConflict || len(prod.published) != 0 {
		t.Errorf("%d and %d events, want 409 and none", code, len(prod.published))
	}
}

// A record can lack the order that billing holds as paid. Billing is asked at
// every launch again: what it holds as paid is launched, and without its word
// nothing is, also not a record that names no order.
func TestSetStatus_AsksBillingAlsoWhereTheRecordNamesNoOrder(t *testing.T) {
	for name, tc := range map[string]struct {
		code        int
		body        string
		want        int
		plan, order string
	}{
		"paid":                  {http.StatusOK, paidPlanS, http.StatusOK, "s", "o-1"},
		"never settled":         {http.StatusNotFound, `{"error":"no paid order"}`, http.StatusConflict, "", ""},
		"billing does not know": {http.StatusInternalServerError, "", http.StatusServiceUnavailable, "", ""},
	} {
		for _, from := range []string{statusFailed, statusProvisioning} {
			t.Run(name+", "+from, func(t *testing.T) {
				asked := 0
				billing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					asked++
					w.WriteHeader(tc.code)
					_, _ = w.Write([]byte(tc.body))
				}))
				defer billing.Close()
				s, prod := paidPlanSOrder(from), &recordingProducer{}
				s.t.OrderID = ""
				before := s.t
				if code := setTo(&Handler{Producer: prod, BillingURL: billing.URL}, s, statusProvisioning); code != tc.want || asked != 1 {
					t.Fatalf("launch again: %d with %d questions to billing, want %d with one", code, asked, tc.want)
				}
				if tc.want != http.StatusOK {
					if len(prod.published) != 0 || !reflect.DeepEqual(s.t, before) {
						t.Errorf("refused, and %d events went out and the record is %+v", len(prod.published), s.t)
					}
					return
				}
				if p := sentLaunch(t, prod); p.PlanID != tc.plan || p.OrderID != tc.order {
					t.Errorf("launched plan %q of order %q, want %q of %q", p.PlanID, p.OrderID, tc.plan, tc.order)
				}
			})
		}
	}
}

// The next offer of the order announces what was paid too, when the process of
// the launch ended before it did and the record was changed since.
func TestLaunchPaid_FinishesWithWhatWasPaid(t *testing.T) {
	s, prod := paidPlanSOrder(statusProvisioning), &recordingProducer{}
	past := time.Now().Add(-time.Second)
	s.t.AnnounceBy = &past
	var paid launchRequest
	if err := json.Unmarshal([]byte(paidPlanS), &paid); err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	(&Handler{Producer: prod}).launchPaid(rec, httptest.NewRequest(http.MethodPost, "/", nil), s, "t-1", paid)
	if rec.Code != http.StatusOK {
		t.Fatalf("the offer: %d %s", rec.Code, rec.Body)
	}
	if p := sentLaunch(t, prod); p.PlanID != "s" || len(p.Addons) != 0 {
		t.Errorf("announced plan %q with the add-ons %v, want plan s and none", p.PlanID, p.Addons)
	}
	if s.t.PlanID != "s" || len(s.t.Apps) != 2 {
		t.Errorf("the record holds plan %q and %v, want plan s and both applications", s.t.PlanID, s.t.Apps)
	}
}

// What was paid for and does not run yet keeps its plan and its add-ons: the
// change is refused in plain words and nothing of it is written. Once it runs,
// the plan is changed by an order (order_wish_test.go).
func TestUpdateOrganization_KeepsWhatWasPaidUntilItRuns(t *testing.T) {
	plan := func(p string) orgUpdate { return orgUpdate{PlanID: &p} }
	name := "Acme and Sons"
	for _, tc := range []struct {
		what    string
		status  string
		order   string
		body    orgUpdate
		refused int
	}{
		{"plan, failed", statusFailed, "o-1", plan("m"), http.StatusConflict},
		{"plan, being launched", statusProvisioning, "o-1", plan("m"), http.StatusConflict},
		{"add-ons", statusFailed, "o-1", orgUpdate{AddOns: []string{"addon.backup", "addon.more"}}, http.StatusConflict},
		{"the plan it has", statusFailed, "o-1", plan("xl"), 0},
		{"name", statusFailed, "o-1", orgUpdate{Name: &name}, 0},
		{"plan, not paid yet", statusPendingPayment, "", plan("m"), http.StatusBadRequest},
		{"plan, never ordered", statusFailed, "", plan("m"), http.StatusBadRequest},
	} {
		t.Run(tc.what, func(t *testing.T) {
			s := paidPlanSOrder(tc.status)
			s.t.OrderID = tc.order
			before := s.t
			want := s.t
			tc.body.applyTo(&want, nil)
			rec := httptest.NewRecorder()
			updateOrganization(rec, httptest.NewRequest(http.MethodPut, "/", nil), s, "t-1", tc.body, nil)
			if tc.refused != 0 {
				says := "once it runs. Nothing was changed"
				if tc.refused == http.StatusBadRequest {
					says = "changed by an order or by a sovereign-admin"
				}
				if rec.Code != tc.refused || !strings.Contains(rec.Body.String(), says) || !reflect.DeepEqual(s.t, before) {
					t.Errorf("%d %s, record %+v, want %d in plain words and no change", rec.Code, rec.Body, s.t, tc.refused)
				}
				return
			}
			if rec.Code != http.StatusOK || !reflect.DeepEqual(s.t, want) {
				t.Errorf("%d %s, record %+v, want the change", rec.Code, rec.Body, s.t)
			}
		})
	}
}
