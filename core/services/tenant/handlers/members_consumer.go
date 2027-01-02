package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"time"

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

// endedRecords is the narrow slice of store.Organizations this consumer needs.
type endedRecords interface {
	GetTenant(ctx context.Context, id string) (*store.Tenant, error)
	TenantsBySlug(ctx context.Context, slug string) ([]store.Tenant, error)
	Change(ctx context.Context, id string, c store.Change) (*store.Tenant, error)
	DeleteMembersByTenant(ctx context.Context, tenantID string) (n int64, applied bool, err error)
	Remove(ctx context.Context, id string) (bool, error)
}

// MembersCleanupConsumer ends what this service keeps of an Organization that
// the control plane deletes: its members, and with its record its name.
//
// It acts once the Organization controller REPORTS the deletion, not when this
// service orders it: a refused deletion leaves the Organization running, and its
// owner must still find it and read why. In between, requireMembership gives no
// role on a record whose status is "deleted", so a leftover row opens nothing.
//
// A deletion this service ordered has the status "deleted" already; its record
// goes with provision.tenant_removed, and provision.tenant_failed writes on it
// why the removal failed. Nobody here ordered a deletion that began elsewhere
// (the sovereign-admin console, the Organization object itself), so nothing else
// would ever end that record. Every step is idempotent.
type MembersCleanupConsumer struct {
	// Store is wired from main.
	Store records
	// Producer takes the report of an Organization without its record's id on
	// to the other services once the record is found. nil: such a report ends
	// nothing.
	Producer events.BrokerPublisher
	// ended is the test seam. Defaults to Store when nil.
	ended endedRecords
}

func (c *MembersCleanupConsumer) organizations() endedRecords {
	if c.ended != nil {
		return c.ended
	}
	return c.Store.Organizations(nil)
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

// handleTenantDeleted ends the record a report names. An order ends nothing. A
// malformed payload is committed past (log + nil return) so we don't wedge the
// partition on a poison pill. A real DB error propagates so the consumer
// redelivers and the cleanup eventually succeeds.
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
	if payload.TenantID == "" {
		return c.nameTheRecord(ctx, event, payload)
	}
	return c.end(ctx, event, payload)
}

// endedBy says whether a deletion of the time at is the end of the record t.
// Only an Organization that ran ends with it: a record before or during its
// launch, or whose launch failed, holds an order that may be paid, and the
// launch or the pay-back decides on that. A record that changed after the
// deletion was restored, or belongs to a new Organization of the name.
func endedBy(t *store.Tenant, at time.Time) bool {
	switch t.Status {
	case statusActive, "suspended", "deletion_failed":
		return !t.UpdatedAt.After(at)
	}
	return false
}

var errNotEnded = errors.New("the record is not ended by this event")

// end ends the record the report names. The report can arrive late or again, so
// every step asks the store for the record as it is at that moment.
func (c *MembersCleanupConsumer) end(ctx context.Context, event *events.Event, payload tenantDeletedPayload) error {
	id := payload.TenantID
	log := slog.With("tenant_id", id, "slug", payload.Slug, "event_id", event.ID)
	orgs := c.organizations()
	t, err := orgs.GetTenant(ctx, id)
	if err != nil {
		log.Error("tenant-members-cleanup: read the record failed", "error", err)
		return err
	}
	remove := false
	switch {
	case t == nil: // gone, or never known here: a member row may still be left
	case payload.Slug != "" && t.Slug != "" && t.Slug != payload.Slug:
		log.Error("tenant-members-cleanup: the report names the record of another Organization; nothing is removed",
			"record_slug", t.Slug)
		return nil
	case t.Status == statusDeleted:
		// Written after the deletion: by the step below, which did not get
		// further, or by an order that came too late to do anything.
		remove = t.UpdatedAt.After(event.Timestamp)
	default:
		_, err := orgs.Change(ctx, id, store.Change{Edit: func(now *store.Tenant) error {
			if !endedBy(now, event.Timestamp) {
				return errNotEnded
			}
			now.Status = statusDeleted
			return nil
		}})
		switch {
		case errors.Is(err, errNotEnded):
			log.Warn("tenant-members-cleanup: the record is newer than the deletion or its launch is not done; it stays",
				"status", t.Status, "updated_at", t.UpdatedAt, "event_time", event.Timestamp)
			return nil
		case err != nil && !errors.Is(err, store.ErrTenantNotFound):
			log.Error("tenant-members-cleanup: end the record failed", "error", err)
			return err
		}
		remove = true
	}

	// The store decides this together with the status, so a restore in the same
	// moment is seen too.
	n, applied, err := orgs.DeleteMembersByTenant(ctx, id)
	if err != nil {
		log.Error("tenant-members-cleanup: delete members failed", "error", err)
		return err
	}
	if !applied {
		log.Info("tenant-members-cleanup: tenant was restored, members stay")
		return nil
	}
	if remove {
		if remove, err = orgs.Remove(ctx, id); err != nil {
			log.Error("tenant-members-cleanup: remove the record failed", "error", err)
			return err
		}
	}
	log.Info("tenant-members-cleanup: complete", "deleted_members", n, "record_removed", remove)
	return nil
}

// nameTheRecord finds the record of an Organization that carried no record id
// and sends its report again with that id, for this service and for those that
// keep their records by it and know no names (billing, domain, provisioning).
//
// It stays the controller's report, of the same time: as an order of this
// service, late or repeated, it could delete a new Organization of the name.
// Its event id is its own, and the same at each repeat.
func (c *MembersCleanupConsumer) nameTheRecord(ctx context.Context, event *events.Event, payload tenantDeletedPayload) error {
	log := slog.With("slug", payload.Slug, "event_id", event.ID)
	if c.Producer == nil || payload.Slug == "" {
		log.Warn("tenant-members-cleanup: the report names no record, skipping")
		return nil
	}
	named, err := c.organizations().TenantsBySlug(ctx, payload.Slug)
	if err != nil {
		log.Error("tenant-members-cleanup: find the record of a name failed", "error", err)
		return err
	}
	var record *store.Tenant
	for i := range named {
		if !endedBy(&named[i], event.Timestamp) {
			continue
		}
		if record != nil {
			log.Error("tenant-members-cleanup: two records have the name of a deleted Organization; nothing is removed",
				"tenant_id", record.ID, "other", named[i].ID)
			return nil
		}
		record = &named[i]
	}
	if record == nil {
		log.Info("tenant-members-cleanup: no record here ended with this Organization", "records_of_the_name", len(named))
		return nil
	}
	payload.TenantID = record.ID
	data, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	full := *event
	full.ID, full.Data = event.ID+"-"+record.ID, data
	pubCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	if err := c.Producer.Publish(pubCtx, "org.tenant.events", &full); err != nil {
		log.Error("tenant-members-cleanup: send the report with the record's id failed", "tenant_id", record.ID, "error", err)
		return err
	}
	log.Info("tenant-members-cleanup: sent the report again with the record's id", "tenant_id", record.ID)
	return nil
}
