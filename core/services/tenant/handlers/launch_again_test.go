package handlers

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
	"time"

	"github.com/openova-io/openova/core/services/shared/events"
	"github.com/openova-io/openova/core/services/tenant/store"
)

func ended(typ, data string) *events.Event {
	return &events.Event{ID: "e", Type: typ, TenantID: "t-1", Data: json.RawMessage(data)}
}

// refusedLaunch is a paid tenant whose first launch provisioning refused.
func refusedLaunch(t *testing.T, h *Handler) *oneTenantStore {
	t.Helper()
	s := parkedOrder()
	if _, err := h.launchFrom(context.Background(), s, "t-1", statusPendingPayment, store.Commerce{}); err != nil {
		t.Fatal(err)
	}
	if err := onOrgCreateFailed(context.Background(), s, ended("provision.org_create_failed",
		`{"slug":"acme","reason":"the plan has no quota"}`)); err != nil {
		t.Fatal(err)
	}
	return s
}

// press is "launch again"; every press has a mark of its own.
func press(t *testing.T, h *Handler, s *oneTenantStore) {
	t.Helper()
	time.Sleep(2 * time.Millisecond)
	rec := httptest.NewRecorder()
	h.adminRelaunch(rec, httptest.NewRequest(http.MethodPut, "/", nil), s, "t-1", s.t.Status, store.Commerce{})
	if rec.Code != http.StatusOK || s.t.Status != statusProvisioning || s.t.LaunchRun == "" {
		t.Fatalf("launch again = %d, status %q, mark %q", rec.Code, s.t.Status, s.t.LaunchRun)
	}
}

// The workflow of a refused launch gives up later, and events come more than
// once: the tenant keeps the reason of the refusal.
func TestRefusedLaunch_KeepsItsReason(t *testing.T) {
	s := refusedLaunch(t, &Handler{Producer: &recordingProducer{}})
	c := &ConsumerHandler{}
	for range 2 {
		if err := c.onProvisionFailed(context.Background(), s, ended("provision.failed", `{"error":"timed out"}`)); err != nil {
			t.Fatal(err)
		}
		if s.t.Status != statusFailed || s.reason != "the plan has no quota" {
			t.Fatalf("status %q, reason %q, want failed with the reason of the refusal", s.t.Status, s.reason)
		}
	}
}

// A launch again starts the workflow that ends in "ready": provisioning starts
// it from a tenant.created with a mark (TestLaunchedAgain_StartsItsWorkflowOnce
// there). order.placed is not sent again, it mails the receipt.
func TestAdminRelaunch_StartsTheWorkflow(t *testing.T) {
	prod := &recordingProducer{}
	h := &Handler{Producer: prod}
	s := refusedLaunch(t, h)
	for _, e := range eventsByType(prod.published, "tenant.created") {
		var p events.TenantCreatedPayload
		if err := json.Unmarshal(e.Data, &p); err != nil || p.LaunchRun != "" || p.Apps != nil {
			t.Errorf("the first launch names the mark %q and the applications %v (%v), want none", p.LaunchRun, p.Apps, err)
		}
	}
	prod.published = nil
	press(t, h, s)

	started := false
	for _, e := range prod.published {
		switch e.Type {
		case "tenant.created":
			var p events.TenantCreatedPayload
			if err := json.Unmarshal(e.Data, &p); err != nil {
				t.Fatal(err)
			}
			started = p.LaunchRun != "" && p.LaunchRun == s.t.LaunchRun && reflect.DeepEqual(p.Apps, s.t.Apps)
		case "order.placed":
			t.Error("the receipt goes out a second time")
		}
	}
	if !started {
		t.Error("nothing starts the workflow of the launch again: it can never end in ready")
	}
	if err := (&ConsumerHandler{}).onProvisionCompleted(context.Background(), s,
		ended("provision.completed", `{"launch_run":"`+s.t.LaunchRun+`"}`)); err != nil {
		t.Fatal(err)
	}
	if s.t.Status != statusActive || s.reason != "" {
		t.Errorf("status %q, reason %q, want active", s.t.Status, s.reason)
	}
}

// What an earlier launch still sends does not judge the present one.
func TestLaunchedAgain_AnEarlierLaunchDoesNotJudgeIt(t *testing.T) {
	ctx, c := context.Background(), &ConsumerHandler{}
	h := &Handler{Producer: &recordingProducer{}}
	s := refusedLaunch(t, h)
	press(t, h, s)
	second := s.t.LaunchRun
	press(t, h, s) // it is stuck: pressed again
	for _, run := range []string{"", second} {
		data := `{"error":"timed out","reason":"no quota","launch_run":"` + run + `"}`
		for name, tell := range map[string]func() error{
			"failed":    func() error { return c.onProvisionFailed(ctx, s, ended("provision.failed", data)) },
			"completed": func() error { return c.onProvisionCompleted(ctx, s, ended("provision.completed", data)) },
			"refused":   func() error { return onOrgCreateFailed(ctx, s, ended("provision.org_create_failed", data)) },
		} {
			if err := tell(); err != nil {
				t.Fatal(err)
			}
			if s.t.Status != statusProvisioning || s.reason != "" {
				t.Fatalf("%s of launch %q: status %q, reason %q, want provisioning", name, run, s.t.Status, s.reason)
			}
		}
	}
	if err := c.onProvisionFailed(ctx, s, ended("provision.failed", `{"error":"no node","launch_run":"`+s.t.LaunchRun+`"}`)); err != nil {
		t.Fatal(err)
	}
	if s.t.Status != statusFailed || s.reason != "no node" {
		t.Errorf("its own failure: status %q, reason %q", s.t.Status, s.reason)
	}
}

// The end of a workflow changes a tenant that waits for it and no other.
func TestEndOfWorkflow_OnlyAWaitingTenant(t *testing.T) {
	for _, tc := range []struct{ status, completed, failed string }{
		{statusProvisioning, statusActive, statusFailed},
		// A paid order that is not launched yet stays where billing launches it.
		{statusPendingPayment, statusActive, statusPendingPayment},
		{statusFailed, statusActive, statusFailed},
		{statusActive, statusActive, statusActive},
		{"suspended", "suspended", "suspended"},
		{statusDeleted, statusDeleted, statusDeleted},
	} {
		c, ctx := &ConsumerHandler{}, context.Background()
		s := &oneTenantStore{t: store.Tenant{ID: "t-1", Status: tc.status}}
		if err := c.onProvisionCompleted(ctx, s, ended("provision.completed", `{}`)); err != nil || s.t.Status != tc.completed {
			t.Errorf("%s, completed: %q (%v), want %q", tc.status, s.t.Status, err, tc.completed)
		}
		s = &oneTenantStore{t: store.Tenant{ID: "t-1", Status: tc.status}}
		if err := c.onProvisionFailed(ctx, s, ended("provision.failed", `{}`)); err != nil || s.t.Status != tc.failed {
			t.Errorf("%s, failed: %q (%v), want %q", tc.status, s.t.Status, err, tc.failed)
		}
	}
}

// A stuck launch that could not be announced again says failed, so that the
// administrator sees it: nobody works on it.
func TestAdminRelaunch_OfAStuckOneNotAnnounced(t *testing.T) {
	h := &Handler{Producer: deadProducer{}}
	s := &oneTenantStore{t: store.Tenant{ID: "t-1", Status: statusProvisioning}}
	rec := httptest.NewRecorder()
	h.adminRelaunch(rec, httptest.NewRequest(http.MethodPut, "/", nil), s, "t-1", statusProvisioning, store.Commerce{})
	if rec.Code != http.StatusServiceUnavailable || s.t.Status != statusFailed || s.reason == "" {
		t.Errorf("%d, status %q, reason %q, want 503, failed and why", rec.Code, s.t.Status, s.reason)
	}
}

// Provisioning refuses the launch again too: its refusal carries the mark of
// that launch and ends it. The refusal of the first launch, sent once more,
// ends nothing.
func TestLaunchedAgain_ItsOwnRefusalEndsIt(t *testing.T) {
	h := &Handler{Producer: &recordingProducer{}}
	s := refusedLaunch(t, h)
	press(t, h, s)
	if err := onOrgCreateFailed(context.Background(), s, ended("provision.org_create_failed",
		`{"reason":"the plan has no quota"}`)); err != nil || s.t.Status != statusProvisioning {
		t.Fatalf("the refusal of the first launch: status %q (%v), want provisioning", s.t.Status, err)
	}
	data, err := json.Marshal(map[string]string{"reason": "the name is taken", "launch_run": s.t.LaunchRun})
	if err != nil {
		t.Fatal(err)
	}
	if err := onOrgCreateFailed(context.Background(), s, ended("provision.org_create_failed", string(data))); err != nil {
		t.Fatal(err)
	}
	if s.t.Status != statusFailed || s.reason != "the name is taken" {
		t.Errorf("status %q, reason %q, want failed with the reason of this launch", s.t.Status, s.reason)
	}
}

// Two administrators saw "failed" and both press: one launch, and the second
// is told that the status changed.
func TestAdminRelaunch_TheSecondOfTwoPressesIsRefused(t *testing.T) {
	prod := &recordingProducer{}
	h := &Handler{Producer: prod}
	s := refusedLaunch(t, h)
	prod.published = nil
	press(t, h, s)
	mark := s.t.LaunchRun
	time.Sleep(2 * time.Millisecond)
	rec := httptest.NewRecorder()
	h.adminRelaunch(rec, httptest.NewRequest(http.MethodPut, "/", nil), s, "t-1", statusFailed, store.Commerce{})
	if rec.Code != http.StatusConflict || s.t.LaunchRun != mark {
		t.Errorf("the second press = %d, mark %q, want 409 and the mark %q", rec.Code, s.t.LaunchRun, mark)
	}
	if n := len(eventsByType(prod.published, "tenant.created")); n != 1 {
		t.Errorf("%d launches announced, want 1", n)
	}
}
