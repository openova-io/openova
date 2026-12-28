package handlers

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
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

// givenUp is a paid order whose workflow ended before billing launched it.
func givenUp(t *testing.T) *oneTenantStore {
	t.Helper()
	s := parkedOrder()
	c := &ConsumerHandler{}
	if err := c.onProvisionFailed(context.Background(), s, ended("provision.failed", `{"error":"no answer in time"}`)); err != nil {
		t.Fatal(err)
	}
	return s
}

// The word that provisioning gave up can come before the launch. The order is
// paid: it stays where billing's settlement launches it, and that launch gets a
// mark, because the workflow of the first one is gone.
func TestProvisionFailedBeforeTheLaunch_BillingStillLaunchesIt(t *testing.T) {
	s := givenUp(t)
	if s.t.Status != statusPendingPayment || !s.t.LaunchGivenUp || s.reason == "" {
		t.Fatalf("status %q, given up %v, reason %q, want pending_payment, given up and why", s.t.Status, s.t.LaunchGivenUp, s.reason)
	}
	if got := paymentRefusal(&s.t); got != paymentRefusedPaid {
		t.Errorf("a second payment is refused with %q, want %q", got, paymentRefusedPaid)
	}
	prod := &recordingProducer{}
	h := &Handler{Producer: prod}
	if code, launched := offer(t, h, s); code != http.StatusOK || !launched || s.t.Status != statusProvisioning {
		t.Fatalf("the offer: %d, launched %v, status %q, want a launch", code, launched, s.t.Status)
	}
	created := eventsByType(prod.published, "tenant.created")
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

// The administrator can launch it as well.
func TestProvisionFailedBeforeTheLaunch_TheAdministratorCanLaunchIt(t *testing.T) {
	s := givenUp(t)
	if !relaunchable(&s.t) {
		t.Fatal("a paid order that was given up cannot be launched again")
	}
	if relaunchable(&parkedOrder().t) {
		t.Error("an order nobody paid can be launched")
	}
	prod := &recordingProducer{}
	h := &Handler{Producer: prod}
	rec := httptest.NewRecorder()
	h.adminRelaunch(rec, httptest.NewRequest(http.MethodPut, "/", nil), s, "t-1", s.t.Status)
	if rec.Code != http.StatusOK || s.t.Status != statusProvisioning || len(eventsByType(prod.published, "tenant.created")) != 1 {
		t.Errorf("%d, status %q, want the launch", rec.Code, s.t.Status)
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
