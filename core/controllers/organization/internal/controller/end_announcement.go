// end_announcement.go: the end of an Organization is announced until the
// message system has confirmed it (SVC-649).
//
// Every service that keeps something of an Organization hears of its end by one
// event, tenant.deleted. The controller has no database to note an unsent event
// in, so the Organization itself is that note: EndAnnouncementFinalizer keeps
// the object until the message system has confirmed the event. That is
// at-least-once delivery, the finalizer in the part of an outbox row. A repeat
// carries the same id, so a consumer that keeps the ids it has handled sees one
// event.
package controller

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	orgapi "github.com/openova-io/openova/core/controllers/organization/internal/orgapi"
	"github.com/openova-io/openova/core/controllers/pkg/natsbus"
)

const (
	// EndAnnouncementFinalizer holds a deleted Organization until the message
	// system has confirmed tenant.deleted. Every Organization carries it where a
	// message system is configured, so also one that no other finalizer holds.
	EndAnnouncementFinalizer = "orgs.openova.io/end-announcement"

	// EndAnnouncementWaitReason is the reason of condition TeardownConditionType
	// while a deleted Organization waits for that confirmation.
	EndAnnouncementWaitReason = "WaitingForMessageSystem"

	// endAnnouncementWaitMessage is the same on every pass, so the status is
	// written once; the error of each attempt is in the log.
	endAnnouncementWaitMessage = "waiting for the message system (NATS) to confirm the event tenant.deleted, by which the other services learn that the Organization has ended; " +
		"it is sent again with growing pauses, and the Organization is removed once it is confirmed"

	// endAnnouncementTimeout bounds one attempt.
	endAnnouncementTimeout = 5 * time.Second
)

// ensureEndAnnouncementFinalizer adds the finalizer if missing. Returns true
// when the caller should patch the CR.
func ensureEndAnnouncementFinalizer(org *orgapi.Organization) bool {
	if containsFinalizer(org.Finalizers, EndAnnouncementFinalizer) {
		return false
	}
	org.Finalizers = append(org.Finalizers, EndAnnouncementFinalizer)
	return true
}

// removeEndAnnouncementFinalizer drops the finalizer. Returns true when the
// caller should patch the CR.
func removeEndAnnouncementFinalizer(org *orgapi.Organization) bool {
	before := len(org.Finalizers)
	org.Finalizers = slices.DeleteFunc(org.Finalizers, func(f string) bool { return f == EndAnnouncementFinalizer })
	return len(org.Finalizers) != before
}

// announceEnd publishes tenant.deleted and returns nil only when the message
// system has confirmed it. The provisioning service then runs its half of the
// teardown: it prunes the Organization's directory in the org-tenants Git
// inventory, which nothing else does (#5364).
//
// Without a message system (NATS_URL unset) there is nobody to tell: nil.
//
// The payload's id and slug are the Organization's slug, tenant_id is the
// tenant's own id from the Organization's label ("" when it has none). The
// consumer deletes only the Organization of that tenant: the slug may belong to
// a new Organization when the event is delivered.
func (r *Reconciler) announceEnd(ctx context.Context, org *orgapi.Organization) error {
	if r.TenantEventPublisher == nil {
		return nil
	}
	slug := org.Spec.Slug
	if slug == "" {
		slug = org.Name
	}
	ev, err := natsbus.NewEvent("tenant.deleted", "organization-controller", slug,
		map[string]string{
			"id":        slug,
			"slug":      slug,
			"tenant_id": strings.TrimSpace(org.Labels[orgTenantIDLabel]),
		})
	if err != nil {
		return fmt.Errorf("build tenant.deleted: %w", err)
	}
	// One Organization ends once: its event has one id, on every attempt.
	ev.ID = uuid.NewSHA1(uuid.NameSpaceOID, []byte("tenant.deleted/"+string(org.UID))).String()

	ctx, cancel := context.WithTimeout(ctx, endAnnouncementTimeout)
	defer cancel()
	if err := r.TenantEventPublisher.Publish(ctx, natsbus.SubjectTenantDeleted, ev); err != nil {
		return fmt.Errorf("announce the end of Organization %s: %w", slug, err)
	}
	r.Log.Info("tenant.deleted is confirmed by the message system",
		"organization", slug, "event_id", ev.ID, "subject", natsbus.SubjectTenantDeleted)
	return nil
}

// waitForAnnouncement says in the status what the deletion waits for and hands
// the error to the work queue, whose pauses grow with every failed pass.
func (r *Reconciler) waitForAnnouncement(ctx context.Context, org *orgapi.Organization, err error) error {
	r.noteTeardown(ctx, org, EndAnnouncementWaitReason, endAnnouncementWaitMessage)
	return err
}
