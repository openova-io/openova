package handlers

import (
	"context"
	"encoding/json"
	"log/slog"

	"github.com/openova-io/openova/core/services/shared/events"
	"github.com/openova-io/openova/core/services/tenant/store"
)

// organizationController is the source of the tenant.deleted event that reports
// a deletion the control plane carries out. The same type from the tenant
// service is the order, which can still be refused.
const organizationController = "organization-controller"

// tenantDeletedPayload is the body of tenant.deleted. TenantID is the id of the
// Organization's record; the Organization controller sends it from the
// Organization's label and leaves it out where there is none (ID is then only
// the slug).
type tenantDeletedPayload struct {
	ID       string `json:"id"`
	Slug     string `json:"slug"`
	TenantID string `json:"tenant_id"`
}

// membersDeleter is the narrow slice of the store this consumer needs. An
// interface keeps unit tests free of FerretDB.
type membersDeleter interface {
	GetTenant(ctx context.Context, id string) (*store.Tenant, error)
	DeleteMembersByTenant(ctx context.Context, tenantID string) (int64, error)
}

// MembersCleanupConsumer drives the member-cleanup half of the
// tenant.deleted cascade (issue #96).
//
// It purges the member rows once the Organization controller REPORTS the
// deletion, not when the tenant service orders it: a refused deletion leaves the
// Organization running, and its owner must still find it and read why. In
// between, requireMembership gives no role on a record whose status is
// "deleted", so a leftover row opens nothing. The hard delete on
// provision.tenant_removed (DeleteTenant) does the same cascade; both are
// idempotent.
type MembersCleanupConsumer struct {
	// Store is wired from main. members() is the only collection touched.
	Store *store.Store
	// deleter is the test seam. Defaults to Store when nil.
	deleter membersDeleter
}

func (c *MembersCleanupConsumer) membersDeleter() membersDeleter {
	if c.deleter != nil {
		return c.deleter
	}
	return c.Store
}

// Start subscribes to tenant.deleted (on the canonical NATS subject
// `catalyst.tenant.deleted` OR the legacy Kafka topic
// `org.tenant.events`) and dispatches the cleanup.
func (c *MembersCleanupConsumer) Start(ctx context.Context, consumer events.BrokerSubscriber) error {
	slog.Info("starting tenant members-cleanup consumer")
	return consumer.Subscribe(ctx, func(event *events.Event) error {
		if event.Type != "tenant.deleted" {
			return nil
		}
		return c.handleTenantDeleted(ctx, event)
	})
}

// handleTenantDeleted purges the member rows of the record a report names. An
// order, and a report without the record's id, purge nothing. A malformed
// payload is committed past (log + nil return) so we don't wedge the partition
// on a poison pill. A real DB error propagates so the consumer redelivers and
// the member purge eventually succeeds.
//
// The event may arrive late or again, after the Organization was restored
// (AdminUpdateStatus) or its deletion failed; any status but deleted means
// that, and the members stay.
func (c *MembersCleanupConsumer) handleTenantDeleted(ctx context.Context, event *events.Event) error {
	var payload tenantDeletedPayload
	if err := json.Unmarshal(event.Data, &payload); err != nil {
		slog.Error("tenant-members-cleanup: malformed tenant.deleted payload",
			"event_id", event.ID, "error", err)
		return nil
	}
	if event.Source != organizationController {
		return nil
	}
	tenantID := payload.TenantID
	if tenantID == "" {
		slog.Warn("tenant-members-cleanup: the report names no record, skipping",
			"slug", payload.Slug, "event_id", event.ID)
		return nil
	}

	tenant, err := c.membersDeleter().GetTenant(ctx, tenantID)
	if err != nil {
		slog.Error("tenant-members-cleanup: read tenant failed",
			"tenant_id", tenantID, "error", err)
		return err
	}
	if tenant != nil && tenant.Status != "deleted" {
		slog.Info("tenant-members-cleanup: tenant was restored, members stay",
			"tenant_id", tenantID, "status", tenant.Status, "event_id", event.ID)
		return nil
	}

	slog.Info("tenant-members-cleanup: cascading tenant.deleted",
		"tenant_id", tenantID, "slug", payload.Slug, "event_id", event.ID)

	n, err := c.membersDeleter().DeleteMembersByTenant(ctx, tenantID)
	if err != nil {
		slog.Error("tenant-members-cleanup: delete members failed",
			"tenant_id", tenantID, "error", err)
		return err
	}
	slog.Info("tenant-members-cleanup: complete",
		"tenant_id", tenantID, "deleted_members", n)
	return nil
}
