package orgstream

import (
	"testing"

	"github.com/openova-io/openova/core/services/shared/outbox/outboxtest"
)

// TestReadsOrganizationEvents: the two day-2 events, in the stored form the
// outbox sends, wake the stream of the Organization they name and no other. The
// CloudEvents form of the same event names no Organization and wakes none.
func TestReadsOrganizationEvents(t *testing.T) {
	for _, subject := range []string{
		"catalyst.tenant.app_install_requested",
		"catalyst.tenant.app_uninstall_requested",
	} {
		t.Run(subject, func(t *testing.T) {
			bus := liveBus()
			sig, _, leave, ok := bus.Join("org-0001")
			if !ok {
				t.Fatal("the bus is not live")
			}
			defer leave()
			other, _, leaveOther, _ := bus.Join("org-0002")
			defer leaveOther()
			woken := func(ch <-chan struct{}) bool {
				select {
				case <-ch:
					return true
				default:
					return false
				}
			}
			event := outboxtest.Example(t, subject)

			bus.deliver(subject, outboxtest.AsCloudEvent(t, subject, event))
			if woken(sig) {
				t.Fatal("the CloudEvents form woke the stream: this test would not see a wrong envelope")
			}
			bus.deliver(subject, event)
			if !woken(sig) {
				t.Error("the stream of org-0001 was not woken")
			}
			if woken(other) {
				t.Error("the stream of another Organization was woken")
			}
		})
	}
}
