package handlers

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/openova-io/openova/core/services/shared/events"
	"github.com/openova-io/openova/core/services/shared/outbox/outboxtest"
)

// TestReadsOrganizationEvents: catalyst.tenant.deleted, in the stored form the
// outbox sends, deletes the members of the Organization it names. The
// CloudEvents form of the same event deletes nothing, without an error.
func TestReadsOrganizationEvents(t *testing.T) {
	const subject = "catalyst.tenant.deleted"
	deleter := &fakeMembersDeleter{n: 3}
	c := &MembersCleanupConsumer{deleter: deleter}
	event := outboxtest.Example(t, subject)

	if err := c.Start(context.Background(), outboxtest.AsCloudEvent(t, subject, event)); err != nil || len(deleter.calls) != 0 {
		t.Fatalf("CloudEvents form: %v, deleted %v, want it dropped", err, deleter.calls)
	}
	// The stored example is this service's order to remove; only the report of
	// the Organization controller ends the members.
	if err := c.Start(context.Background(), event); err != nil || len(deleter.calls) != 0 {
		t.Fatalf("the order: %v, deleted %v, want the members kept", err, deleter.calls)
	}
	var end events.Event
	if err := json.Unmarshal(event, &end); err != nil {
		t.Fatal(err)
	}
	end.Source, end.TenantID = organizationController, "acme"
	end.Data = json.RawMessage(`{"slug":"acme","tenant_id":"org-0001"}`)
	if err := c.Start(context.Background(), feed{&end}); err != nil {
		t.Fatalf("delivery: %v", err)
	}
	if len(deleter.calls) != 1 || deleter.calls[0] != "org-0001" {
		t.Fatalf("deleted the members of %v, want those of org-0001", deleter.calls)
	}
}
