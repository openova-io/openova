package handlers

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/openova-io/openova/core/services/shared/events"
	"github.com/openova-io/openova/core/services/shared/outbox/outboxtest"
)

var orderedAt = time.Date(2026, 12, 28, 9, 30, 0, 0, time.UTC)

func orderAppliedEvent(t *testing.T, p events.TenantOrderAppliedPayload, at time.Time) *events.Event {
	t.Helper()
	e, err := events.NewEvent("tenant.order_applied", "tenant-service", p.ID, p)
	if err != nil {
		t.Fatal(err)
	}
	e.Timestamp = at
	return e
}

// oneEvent delivers one event to the consumer's dispatch.
type oneEvent struct{ event *events.Event }

func (o oneEvent) Subscribe(_ context.Context, handle func(*events.Event) error) error {
	return handle(o.event)
}
func (oneEvent) Close() {}

// TestOrderApplied_TheOrganizationsFileGetsThePurchase: the event reaches
// catalyst-api as one PUT with the plan, the whole commerce block and the time
// of the order, and creates nothing.
func TestOrderApplied_TheOrganizationsFileGetsThePurchase(t *testing.T) {
	h, api, pub := apiHarness(t, http.StatusOK, `{"status":"committed"}`)
	event := orderAppliedEvent(t, events.TenantOrderAppliedPayload{TenantCreatedPayload: orderPayload, OrderedAt: orderedAt}, time.Now())
	if err := h.StartConsumer(context.Background(), oneEvent{event}); err != nil {
		t.Fatal(err)
	}
	calls := api.calls()
	if len(calls) != 1 {
		t.Fatalf("%d calls to catalyst-api, want 1", len(calls))
	}
	if got, want := calls[0].method+" "+calls[0].path, "PUT /api/v1/internal/organizations/acme/order?tenant=tenant-abc"; got != want {
		t.Errorf("call = %s, want %s", got, want)
	}
	got, _ := json.Marshal(calls[0].body)
	want := `{"commerce":{"addons":["addon.backup"],"orderID":"order-1","packageSKU":"plan.m","priceSource":"offer:7"},"orderedAt":"2026-12-28T09:30:00Z","planSlug":"m"}`
	if string(got) != want {
		t.Errorf("body = %s\nwant   %s", got, want)
	}
	if n := len(pub.events()); n != 1 || orderEnd(t, pub) != "" {
		t.Errorf("%d events published, want the one that says the order is in the file", n)
	}
}

// orderEnd is the failure that provision.order_ended tells of order-1, "" for a
// success and "none" when nothing was told.
func orderEnd(t *testing.T, pub *recordingPublisher) string {
	t.Helper()
	e := pub.byType("provision.order_ended")
	if e == nil {
		return "none"
	}
	var p events.ProvisionOrderEndedPayload
	if err := json.Unmarshal(e.Data, &p); err != nil || p.OrderID != "order-1" || e.TenantID != "tenant-abc" {
		t.Fatalf("event %s of %s: %v", e.Data, e.TenantID, err)
	}
	return p.Error
}

// TestOrderApplied_TheStoredFormIsRead: the event in the form the outbox sends
// becomes one request with the plan and the time of the order; its CloudEvents
// form asks for nothing, so a wrong envelope would be seen here. Both are sent
// now: an order older than orderTooOld is not written, and the example keeps the
// day it was stored.
func TestOrderApplied_TheStoredFormIsRead(t *testing.T) {
	const subject = "catalyst.tenant.order_applied"
	h, api, _ := apiHarness(t, http.StatusOK, `{}`)
	stored := outboxtest.Example(t, subject)
	var example events.Event
	if err := json.Unmarshal(stored, &example); err != nil {
		t.Fatal(err)
	}
	was, _ := json.Marshal(example.Timestamp)
	now, _ := json.Marshal(time.Now().UTC())
	if n := bytes.Count(stored, was); n != 1 {
		t.Fatalf("the example names its time %s %d times, want once", was, n)
	}
	event := outboxtest.Wire(bytes.Replace(stored, was, now, 1))
	if err := h.StartConsumer(context.Background(), outboxtest.AsCloudEvent(t, subject, event)); err != nil {
		t.Fatal(err)
	}
	if n := len(api.calls()); n != 0 {
		t.Fatalf("CloudEvents form: %d requests, want none", n)
	}
	if err := h.StartConsumer(context.Background(), event); err != nil {
		t.Fatal(err)
	}
	calls := api.calls()
	if len(calls) != 1 || calls[0].method+" "+calls[0].path != "PUT /api/v1/internal/organizations/acme/order?tenant=org-0001" {
		t.Fatalf("requests %+v, want one PUT of the order", calls)
	}
	if b := calls[0].body; b["planSlug"] != "l" || b["orderedAt"] != "2027-01-02T03:03:00Z" {
		t.Errorf("body = %v, want plan l and the time of the order", b)
	}
}

// TestOrderApplied_ATransientAnswerComesAgain: what can succeed later naks the
// event until the bound; what cannot is acked, and never without the word that
// keeps the paid order open.
func TestOrderApplied_ATransientAnswerComesAgain(t *testing.T) {
	for _, c := range []struct {
		name   string
		status int
		answer string
		age    time.Duration
		again  bool
	}{
		{"catalyst-api is down", http.StatusServiceUnavailable, `{"error":"git-unavailable"}`, 0, true},
		{"an older catalyst-api has no such route", http.StatusNotFound, "404 page not found", 0, true},
		{"the bound is reached", http.StatusServiceUnavailable, `{"error":"git-unavailable"}`, Day2GiveUpAfter + time.Minute, false},
		{"the Organization is gone", http.StatusNotFound, `{"error":"no-organization"}`, 0, false},
		{"others write the file", http.StatusConflict, `{"error":"conflict"}`, 0, true},
		{"others write the file for hours", http.StatusConflict, `{"error":"conflict"}`, Day2GiveUpAfter + time.Minute, false},
		{"the Organization has no id", http.StatusConflict, `{"error":"organization-without-id"}`, 0, false},
		{"no right", http.StatusForbidden, `{"error":"forbidden"}`, 0, false},
		{"the plan is refused", http.StatusUnprocessableEntity, `{"error":"plan-required"}`, 0, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			h, api, pub := apiHarness(t, c.status, c.answer)
			event := orderAppliedEvent(t, events.TenantOrderAppliedPayload{TenantCreatedPayload: orderPayload, OrderedAt: orderedAt}, time.Now().Add(-c.age))
			if err := h.handleOrderApplied(context.Background(), event); (err != nil) != c.again {
				t.Errorf("error = %v, want again = %v", err, c.again)
			}
			if n := len(api.calls()); n != 1 {
				t.Errorf("%d calls, want 1", n)
			}
			if told := orderEnd(t, pub); (told == "none") != c.again || told == "" {
				t.Errorf("told %q, want a failure exactly when it does not come again", told)
			}
		})
	}
}

// TestOrderApplied_AnIncompleteEventMakesNoCall.
func TestOrderApplied_AnIncompleteEventMakesNoCall(t *testing.T) {
	noSlug, noPurchase := orderPayload, tenantCreatedPayload{ID: "tenant-abc", Slug: "acme", PlanID: "m"}
	noSlug.Slug = "../acme"
	for name, p := range map[string]events.TenantOrderAppliedPayload{
		"slug":     {TenantCreatedPayload: noSlug, OrderedAt: orderedAt},
		"purchase": {TenantCreatedPayload: noPurchase, OrderedAt: orderedAt},
		"time":     {TenantCreatedPayload: orderPayload},
	} {
		h, api, pub := apiHarness(t, http.StatusOK, `{}`)
		if err := h.handleOrderApplied(context.Background(), orderAppliedEvent(t, p, time.Now())); err != nil {
			t.Errorf("%s: %v", name, err)
		}
		if n := len(api.calls()); n != 0 {
			t.Errorf("%s: %d calls, want none", name, n)
		}
		if told := orderEnd(t, pub); p.OrderID != "" && (told == "" || told == "none") {
			t.Errorf("%s: told %q, want a failure", name, told)
		}
	}
}

// TestOrderPlaced_AChangeProvisionsNothing: an order for an Organization that
// runs starts no second provision (the handler has no store: a provision would
// panic), and an absent or null change is not one.
func TestOrderPlaced_AChangeProvisionsNothing(t *testing.T) {
	h, api, pub := apiHarness(t, http.StatusOK, `{}`)
	event := &events.Event{ID: "evt-2", Type: "order.placed", TenantID: "tenant-abc",
		Data: []byte(`{"tenant_id":"tenant-abc","order_id":"order-2","plan_id":"l","subdomain":"acme","change":{"remove_apps":[]}}`)}
	if err := h.handleOrderPlaced(context.Background(), event); err != nil {
		t.Fatal(err)
	}
	if len(api.calls()) != 0 || len(pub.events()) != 0 {
		t.Errorf("a change order made %d calls and %d events, want none", len(api.calls()), len(pub.events()))
	}
	for raw, want := range map[string]bool{"": false, "null": false, " null ": false, "{}": true} {
		if got := changesOrganization([]byte(raw)); got != want {
			t.Errorf("changesOrganization(%q) = %v, want %v", raw, got, want)
		}
	}
}

// TestOrderApplied_OneThatCameTooLateIsNotWritten: the tenant service sent it
// again meanwhile, or the customer has his money back. The answer names the time
// of the order it answers.
func TestOrderApplied_OneThatCameTooLateIsNotWritten(t *testing.T) {
	h, api, pub := apiHarness(t, http.StatusOK, `{}`)
	sent := time.Now().Add(-orderTooOld).UTC()
	event := orderAppliedEvent(t, events.TenantOrderAppliedPayload{TenantCreatedPayload: orderPayload, OrderedAt: orderedAt}, sent)
	if err := h.handleOrderApplied(context.Background(), event); err != nil {
		t.Fatal(err)
	}
	if n := len(api.calls()); n != 0 {
		t.Errorf("%d calls, want none", n)
	}
	if told := orderEnd(t, pub); told == "" || told == "none" {
		t.Errorf("told %q, want a failure", told)
	}
	var p events.ProvisionOrderEndedPayload
	if err := json.Unmarshal(pub.byType("provision.order_ended").Data, &p); err != nil || !p.AskedAt.Equal(sent) {
		t.Errorf("the answer names %v (%v), want %v", p.AskedAt, err, sent)
	}
}
