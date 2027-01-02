package handlers

import (
	"context"
	"encoding/json"
	"log/slog"

	"github.com/openova-io/openova/core/services/billing/store"
	"github.com/openova-io/openova/core/services/shared/events"
)

// tenantDeletedPayload is the body of `tenant.deleted`, which has two senders
// (docs/contracts/C3-event-subjects.yaml). In the tenant service's event, ID and
// the envelope's TenantID are both the id of the Organization's record; the
// envelope counts when the inner id is missing. In the Organization controller's
// report both are the slug, and TenantID here is the record's id.
type tenantDeletedPayload struct {
	ID       string `json:"id"`
	Slug     string `json:"slug"`
	TenantID string `json:"tenant_id"`
}

// organizationController is the source of the event that reports a deletion the
// control plane carries out.
const organizationController = "organization-controller"

// TenantConsumer drives the `tenant.deleted` cascade in the billing service.
//
// Responsibility: record the Organization as deleted, so that its orders no
// longer count as a purchase the customer still has (store/same_purchase.go),
// and (issue #94) flip every credit-ledger entry belonging to the tenant's
// customers to status='tenant_deleted'. Rows are NOT deleted — the
// audit trail is preserved for financial reporting and eventual
// reconciliation. There is no card subscription to cancel and no second
// invoice record to void: the order is the record of what was bought.
//
// Idempotency: once the Organization is recorded and every ledger row is tagged
// both steps are no-ops, so re-delivery is safe — the at-least-once Consumer
// contract can replay this event multiple times without drift.
type TenantConsumer struct {
	Store *store.Store
}

// Start subscribes to tenant.deleted (on the canonical NATS subject
// `catalyst.tenant.deleted` OR the legacy Kafka topic
// `org.tenant.events`, depending on which transport the service was
// wired with) and dispatches the cascade. Other event types on the
// same topic are ignored — this consumer is scoped specifically to
// the billing-side cascade.
func (c *TenantConsumer) Start(ctx context.Context, consumer events.BrokerSubscriber) error {
	slog.Info("starting billing tenant-events consumer")
	return consumer.Subscribe(ctx, func(event *events.Event) error {
		if event.Type != "tenant.deleted" {
			return nil
		}
		return c.handleTenantDeleted(ctx, event)
	})
}

// handleTenantDeleted records the deletion and marks the tenant's credit ledger.
// A failure is returned so the consumer does not commit the event and it is
// re-delivered; both writes are idempotent, so the second pass is safe.
func (c *TenantConsumer) handleTenantDeleted(ctx context.Context, event *events.Event) error {
	var payload tenantDeletedPayload
	if err := json.Unmarshal(event.Data, &payload); err != nil {
		slog.Error("billing: malformed tenant.deleted payload",
			"event_id", event.ID, "error", err)
		// Malformed body is not retryable — commit so we don't wedge the
		// partition on a poison pill. The envelope TenantID might still give
		// us enough to cascade, but we play it safe.
		return nil
	}

	tenantID := payload.ID
	if tenantID == "" {
		tenantID = event.TenantID
	}
	if event.Source == organizationController {
		// Nothing here is kept by the slug, and the mark of a deletion is for
		// good: under a name it would also be the next one's who has it. The
		// tenant service sends the report again with the id of the record.
		tenantID = payload.TenantID
	}
	if tenantID == "" {
		slog.Warn("billing: tenant.deleted missing tenant id — skipping",
			"event_id", event.ID, "slug", payload.Slug)
		return nil
	}

	slog.Info("billing: cascading tenant.deleted",
		"tenant_id", tenantID, "slug", payload.Slug, "event_id", event.ID)

	if err := c.Store.MarkOrganizationDeleted(ctx, tenantID); err != nil {
		slog.Error("billing: record deleted organization failed",
			"tenant_id", tenantID, "error", err)
		return err
	}
	if err := c.markCreditLedger(ctx, tenantID); err != nil {
		slog.Error("billing: mark credit ledger failed",
			"tenant_id", tenantID, "error", err)
		return err
	}
	return nil
}

// markCreditLedger flips all ledger entries for the tenant's customers to
// the 'tenant_deleted' status. Balances are unaffected (GetCreditBalanceMicroOMR
// sums the rows regardless of status) — this is strictly an audit marker.
func (c *TenantConsumer) markCreditLedger(ctx context.Context, tenantID string) error {
	n, err := c.Store.MarkCreditLedgerTenantDeleted(ctx, tenantID)
	if err != nil {
		return err
	}
	if n > 0 {
		slog.Info("billing: marked credit ledger tenant_deleted",
			"tenant_id", tenantID, "count", n)
	}
	return nil
}
