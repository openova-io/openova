package handlers

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/openova-io/openova/core/services/tenant/store"
)

func closeFor(h *Handler, s recordChanger) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	h.closeUnlaunched(rec, httptest.NewRequest(http.MethodPost, "/", nil), s, "t-1")
	return rec
}

// An Organization that nobody can use is closed, and what a launch left of it is
// removed; one that runs or is being set up is kept as it is.
func TestCloseUnlaunched_OnlyWhatDoesNotRun(t *testing.T) {
	for from, closes := range map[string]bool{
		statusPendingPayment: true, statusFailed: true, statusDeleted: true,
		statusProvisioning: false, statusActive: false, "suspended": false,
	} {
		t.Run(from, func(t *testing.T) {
			prod := &recordingProducer{}
			s := parkedOrder()
			s.t.Status = from
			rec := closeFor(&Handler{Producer: prod}, s)
			removed := len(eventsByType(prod.published, "tenant.deleted"))
			if closes && (rec.Code != http.StatusOK || s.t.Status != statusDeleted || !s.t.PaidBack || removed != 1) {
				t.Errorf("%d %s, status %q, paid back %v, %d removals; want it closed", rec.Code, rec.Body, s.t.Status, s.t.PaidBack, removed)
			}
			if !closes && (rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), `"status":"`+from+`"`) ||
				s.t.Status != from || s.t.PaidBack || removed != 0) {
				t.Errorf("%d %s, status %q, paid back %v, %d removals; want a refusal with the status", rec.Code, rec.Body, s.t.Status, s.t.PaidBack, removed)
			}
		})
	}
}

// Billing takes 200 for "nothing of it is left running", so it does not get one
// before the removal is announced; the repeat announces it.
func TestCloseUnlaunched_TheRemovalIsAnnouncedBeforeTheAnswer(t *testing.T) {
	s := parkedOrder()
	if rec := closeFor(&Handler{Producer: deadProducer{}}, s); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("without a broker: %d %s, want 503", rec.Code, rec.Body)
	}
	prod := &recordingProducer{}
	if rec := closeFor(&Handler{Producer: prod}, s); rec.Code != http.StatusOK || len(eventsByType(prod.published, "tenant.deleted")) != 1 {
		t.Errorf("the repeat: %d %s, %d removals", rec.Code, rec.Body, len(eventsByType(prod.published, "tenant.deleted")))
	}
}

// After the closure nothing brings the Organization back: not billing's offer,
// not an administrator, not the late end of the launch.
func TestCloseUnlaunched_NothingBringsItBack(t *testing.T) {
	prod := &recordingProducer{}
	h := &Handler{Producer: prod}
	s := refusedLaunch(t, h)
	if rec := closeFor(h, s); rec.Code != http.StatusOK {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	created := len(eventsByType(prod.published, "tenant.created"))
	if _, launched := offer(t, h, s); launched {
		t.Error("billing's offer launched it")
	}
	for _, status := range []string{statusProvisioning, statusActive, "suspended", statusPendingPayment, statusFailed} {
		if code := setTo(h, s, status); code != http.StatusConflict {
			t.Errorf("set to %s: %d, want 409", status, code)
		}
	}
	if err := (&ConsumerHandler{}).onProvisionCompleted(context.Background(), s, ended("provision.completed", `{}`)); err != nil {
		t.Fatal(err)
	}
	if s.t.Status != statusDeleted || len(eventsByType(prod.published, "tenant.created")) != created {
		t.Errorf("status %q, %d launches; want deleted and %d", s.t.Status, len(eventsByType(prod.published, "tenant.created")), created)
	}
	if code := setTo(h, s, statusDeleted); code != http.StatusOK {
		t.Errorf("deleted again: %d, want 200", code)
	}
}

// The launch that is written first wins: billing is told, and keeps the money.
func TestCloseUnlaunched_AfterALaunchAgain(t *testing.T) {
	h := &Handler{Producer: &recordingProducer{}}
	s := refusedLaunch(t, h)
	if again, err := h.launchFrom(context.Background(), s, "t-1", statusFailed, store.Commerce{}); err != nil || again == nil {
		t.Fatal(again, err)
	}
	if rec := closeFor(h, s); rec.Code != http.StatusConflict || s.t.Status != statusProvisioning {
		t.Errorf("%d %s, status %q; want 409 and the launch kept", rec.Code, rec.Body, s.t.Status)
	}
}
