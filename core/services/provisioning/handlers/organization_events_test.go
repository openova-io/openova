package handlers

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/openova-io/openova/core/services/shared/outbox/outboxtest"
)

// TestReadsOrganizationEvents: each of the four Organization events, in the
// stored form the outbox sends, makes catalyst-api be asked for the change it
// names. A consumer drops an event of an unknown type without an error, so the
// request is asserted, not the absence of an error; the CloudEvents form of the
// same event asks for nothing.
func TestReadsOrganizationEvents(t *testing.T) {
	const org = "/api/v1/internal/organizations"
	for _, c := range []struct {
		subject      string
		status       int
		method, path string
		body         map[string]any // the fields the request must carry
		publishes    string
		once         bool // a second delivery asks for nothing: its Job is complete
	}{
		{
			subject: "catalyst.tenant.created", status: http.StatusCreated,
			method: http.MethodPost, path: org,
			body: map[string]any{
				"slug": "acme", "tenantID": "org-0001", "ownerEmail": "owner@example.com",
				"eventID": "01JGFJJZ00ABCDEFGHJKMNPQR1",
			},
			publishes: "provision.org_created",
		},
		{
			subject: "catalyst.tenant.deleted", status: http.StatusOK,
			method: http.MethodDelete, path: org + "/acme?tenant=org-0001",
			publishes: "provision.tenant_removed",
		},
		{
			subject: "catalyst.tenant.app_install_requested", status: http.StatusCreated,
			method: http.MethodPost, path: org + "/acme/applications",
			body: map[string]any{"product": "wordpress"}, once: true,
		},
		{
			subject: "catalyst.tenant.app_uninstall_requested", status: http.StatusOK,
			method: http.MethodDelete, path: org + "/acme/applications/wordpress", once: true,
		},
	} {
		t.Run(c.subject, func(t *testing.T) {
			h, api, pub := apiHarness(t, c.status, `{}`)
			h.Jobs = newMemJobs()
			// The waits of an accepted day-2 change end with the test.
			t.Cleanup(func() { h.day2Cancels.CancelAllFor("acme") })
			event := outboxtest.Example(t, c.subject)

			if err := h.StartConsumer(context.Background(), outboxtest.AsCloudEvent(t, c.subject, event)); err != nil {
				t.Fatalf("CloudEvents form: %v", err)
			}
			if n := len(api.calls()); n != 0 {
				t.Fatalf("CloudEvents form: %d requests, want none: this test would not see a wrong envelope", n)
			}

			if err := h.StartConsumer(context.Background(), event); err != nil {
				t.Fatalf("delivery: %v", err)
			}
			calls := api.calls()
			if len(calls) != 1 || calls[0].method != c.method || calls[0].path != c.path {
				t.Fatalf("requests %+v, want one %s %s", calls, c.method, c.path)
			}
			for k, want := range c.body {
				if got := calls[0].body[k]; got != want {
					t.Errorf("request %s = %v, want %v", k, got, want)
				}
			}
			if c.publishes != "" {
				if e := pub.byType(c.publishes); e == nil || e.TenantID != "org-0001" {
					t.Errorf("published %+v, want %s of org-0001", e, c.publishes)
				}
			}

			// Delivery is at-least-once: the same event a second time.
			if err := h.StartConsumer(context.Background(), event); err != nil {
				t.Fatalf("second delivery: %v", err)
			}
			calls = api.calls()
			if c.once {
				if len(calls) != 1 {
					t.Errorf("second delivery: %d requests in all, want 1", len(calls))
				}
				return
			}
			// Created and deleted are asked again; catalyst-api knows the
			// request, so it must be the same one.
			first, _ := json.Marshal(calls[0].body)
			last, _ := json.Marshal(calls[len(calls)-1].body)
			if len(calls) != 2 || calls[1].path != c.path || string(first) != string(last) {
				t.Errorf("second delivery: requests %+v, want the same one again", calls)
			}
		})
	}
}
