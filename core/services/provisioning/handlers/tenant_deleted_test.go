// tenant_deleted_test.go — CTL-207: deleting a tenant removes what it owns.
// The Organization is deleted through catalyst-api's internal route, the path
// that owns it, and provision.tenant_removed (on which the tenant service
// hard-deletes the record) is emitted only after that route answered done. A
// failing step keeps the record and the event stays open until it is done.

package handlers

import (
	"context"
	"net/http"
	"testing"

	"github.com/openova-io/openova/core/services/shared/events"
)

func tenantDeletedEvent(t *testing.T) *events.Event {
	t.Helper()
	e, err := events.NewEvent("tenant.deleted", "tenant-service", "org-a", tenantDeletedData{ID: "org-a", Slug: "acme"})
	if err != nil {
		t.Fatal(err)
	}
	return e
}

func removedEvents(p *recordingPublisher) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	n := 0
	for _, e := range p.captured {
		if e.Type == "provision.tenant_removed" {
			n++
		}
	}
	return n
}

// TestTenantDeleted_RemovedOnlyAfterTheOrganizationIsDeleted — catalyst-api
// down (503), then up (202): the first delivery is not acknowledged and
// reports nothing; the redelivery deletes the Organization once and only then
// reports the tenant removed.
func TestTenantDeleted_RemovedOnlyAfterTheOrganizationIsDeleted(t *testing.T) {
	a, api := sequenceClient(t, answer{http.StatusServiceUnavailable, `{"error":"intent-not-ready"}`}, answer{http.StatusAccepted, `{"changeId":"c1"}`})
	pub := &recordingPublisher{}
	h := withOutbox(&Handler{OrganizationAPI: a, Producer: pub})
	ev := tenantDeletedEvent(t)
	if err := h.handleTenantDeleted(context.Background(), ev); err == nil {
		t.Fatal("catalyst-api answered 503: handled, want an error so the event comes again")
	}
	if n := removedEvents(pub); n != 0 {
		t.Fatalf("catalyst-api answered 503: %d tenant_removed, want none (the record stays)", n)
	}
	if err := h.handleTenantDeleted(context.Background(), ev); err != nil {
		t.Fatalf("catalyst-api answered 202: %v", err)
	}
	if n := removedEvents(pub); n != 1 {
		t.Fatalf("after the deletion: %d tenant_removed, want 1", n)
	}
	calls := api.calls()
	if len(calls) != 2 || calls[1].method != http.MethodDelete || calls[1].path != "/api/v1/internal/organizations/acme" {
		t.Fatalf("calls %v, want two DELETEs of /api/v1/internal/organizations/acme", calls)
	}
}

// TestTenantDeleted_FailingStepKeepsTheRecord — a refusal, an old catalyst-api
// and catalyst-api not configured report nothing removed and leave the removal
// open; an Organization already absent (200) is removed.
func TestTenantDeleted_FailingStepKeepsTheRecord(t *testing.T) {
	for _, c := range []struct {
		name    string
		answer  answer
		wantErr bool
		removed int
	}{
		{"refused", answer{http.StatusConflict, `{"error":"organization-busy"}`}, true, 0},
		{"old catalyst-api", answer{http.StatusNotFound, "404 page not found"}, true, 0},
		{"already absent", answer{http.StatusOK, `{"status":"absent"}`}, false, 1},
	} {
		a, _ := sequenceClient(t, c.answer)
		pub := &recordingPublisher{}
		h := withOutbox(&Handler{OrganizationAPI: a, Producer: pub})
		err := h.handleTenantDeleted(context.Background(), tenantDeletedEvent(t))
		if (err != nil) != c.wantErr {
			t.Errorf("%s: error %v, want an error %v", c.name, err, c.wantErr)
		}
		if n := removedEvents(pub); n != c.removed {
			t.Errorf("%s: %d tenant_removed, want %d", c.name, n, c.removed)
		}
	}
	pub := &recordingPublisher{}
	if err := withOutbox(&Handler{Producer: pub}).handleTenantDeleted(context.Background(), tenantDeletedEvent(t)); err == nil || removedEvents(pub) != 0 {
		t.Errorf("no catalyst-api client: error %v and %d tenant_removed, want an error and none", err, removedEvents(pub))
	}
}
