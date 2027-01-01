// order_applied.go: a settled order changed the purchase of an Organization
// that already runs (tenant.order_applied). The Organization's file is
// catalyst-api's: this consumer hands it the plan and the commerce block of the
// whole purchase with one call, and the quota follows the file.

package handlers

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/openova-io/openova/core/services/shared/events"
)

// orderRequest is the body of PUT /api/v1/internal/organizations/<slug>/order:
// the purchase as it stands after the order, never a difference.
type orderRequest struct {
	PlanSlug  string         `json:"planSlug"`
	Commerce  map[string]any `json:"commerce"`
	OrderedAt time.Time      `json:"orderedAt"`
}

// applyOrder writes the purchase of the Organization slug, whose id is id,
// through catalyst-api. nil: committed, or nothing to commit (the order was
// already there, or a later one is). Any other answer, or none, is a
// *changeError classified like a day-2 change (transientChange). A conflict is
// transient here as well: others wrote the file at the same time, and nothing
// is wrong with the order.
func (a *OrganizationAPI) applyOrder(ctx context.Context, slug, id string, body orderRequest) error {
	path, err := organizationPath(slug, id, "/order")
	if err != nil {
		return err
	}
	status, answer, err := a.call(ctx, http.MethodPut, path, body)
	err = changeAnswer("write the order of the Organization "+slug, status, answer, err)
	var refused *changeError
	if errors.As(err, &refused) && refused.code == "conflict" {
		refused.transient = true
	}
	return err
}

// orderTooOld is when an order is not written any more, whatever held it up. The
// tenant service sends it again 7 hours after it went out (orderOutcomeWait), or
// lets it be paid back then, and relies on the former one having no effect.
const orderTooOld = Day2GiveUpAfter + 30*time.Minute

// orderEnded tells the tenant service what became of a paid order; failure is
// "" when the Organization's file carries it. The tenant service keeps the order
// open until it hears that, so an event that names its order never ends without
// this answer.
func (h *Handler) orderEnded(ctx context.Context, event *events.Event, orderID, failure string) error {
	if event.TenantID == "" || orderID == "" {
		return nil
	}
	return h.publishEvent(ctx, "provision.order_ended", event.TenantID, events.ProvisionOrderEndedPayload{OrderID: orderID, Error: failure, AskedAt: event.Timestamp})
}

// handleOrderApplied is the consumer of tenant.order_applied. A transient
// answer naks the event until Day2GiveUpAfter has passed since the order went
// out. After that, and after a refusal, the answer is a failure: the order
// stays open and the tenant service sends it again.
func (h *Handler) handleOrderApplied(ctx context.Context, event *events.Event) error {
	var data events.TenantOrderAppliedPayload
	if err := json.Unmarshal(event.Data, &data); err != nil {
		slog.Error("tenant.order_applied consumer: malformed payload", "tenant_id", event.TenantID, "event_id", event.ID, "error", err)
		return nil // Acked; redelivery won't help a bad payload.
	}
	slug := strings.TrimSpace(data.Slug)
	commerce, ok := organizationCommerceBlock(data.TenantCreatedPayload)
	if !validTenantSlug(slug) || !ok || data.OrderedAt.IsZero() {
		slog.Error("tenant.order_applied consumer: refused, it names no slug, no purchase or no time of the order",
			"tenant_id", data.ID, "slug", slug, "event_id", event.ID)
		return h.orderEnded(ctx, event, data.OrderID, "the order names no address, no purchase or no time")
	}
	if h.OrganizationAPI == nil {
		return errors.New("tenant.order_applied: the catalyst-api client is not configured")
	}
	if told, err := h.answered(ctx, "provision.order_ended"); err != nil || told {
		return err
	}
	if time.Since(event.Timestamp) >= orderTooOld {
		slog.Error("tenant.order_applied consumer: too old, it is not written; the order stays open", "slug", slug, "order_id", data.OrderID, "sent_at", event.Timestamp)
		return h.orderEnded(ctx, event, data.OrderID, "provisioning got the order too late")
	}
	err := h.OrganizationAPI.applyOrder(ctx, slug, strings.TrimSpace(data.ID), orderRequest{
		PlanSlug: strings.ToLower(strings.TrimSpace(data.PlanID)), Commerce: commerce, OrderedAt: data.OrderedAt,
	})
	if err == nil {
		slog.Info("tenant.order_applied consumer: the Organization's file carries the order", "slug", slug, "tenant_id", data.ID, "order_id", data.OrderID, "plan", data.PlanID)
		return h.orderEnded(ctx, event, data.OrderID, "")
	}
	if transientChange(err) && time.Since(event.Timestamp) < Day2GiveUpAfter {
		slog.Warn("tenant.order_applied consumer: not written yet; the event comes again", "slug", slug, "order_id", data.OrderID, "error", err)
		return err
	}
	slog.Error("tenant.order_applied consumer: a paid order is not in the Organization's file; it stays open", "slug", slug, "tenant_id", data.ID, "order_id", data.OrderID, "plan", data.PlanID, "error", err)
	return h.orderEnded(ctx, event, data.OrderID, err.Error())
}

// changesOrganization reports whether an order.placed is for an Organization
// that already runs (orderPlacedData.Change).
func changesOrganization(change json.RawMessage) bool {
	c := bytes.TrimSpace(change)
	return len(c) > 0 && !bytes.Equal(c, []byte("null"))
}
