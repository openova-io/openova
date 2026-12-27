package handlers

import (
	"context"
	"testing"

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
	if err := c.Start(context.Background(), event); err != nil {
		t.Fatalf("delivery: %v", err)
	}
	if len(deleter.calls) != 1 || deleter.calls[0] != "org-0001" {
		t.Fatalf("deleted the members of %v, want those of org-0001", deleter.calls)
	}
}
