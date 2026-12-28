package handlers

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/openova-io/openova/core/services/provisioning/store"
)

// progressRecords is the part of the store a corrected order needs.
type progressRecords interface {
	GetProvisionByTenant(ctx context.Context, tenantID string) (*store.Provision, error)
	ReapStaleInFlightProvision(ctx context.Context, tenantID string, staleAfter time.Duration) (int, error)
}

// correctedOrders follows the installation of an order that was sent again
// with a corrected owner's address (ACC-646).
type correctedOrders struct {
	records progressRecords
	start   func(ctx context.Context, order store.Provision) (*store.Provision, error) // startProvision
}

func (h *Handler) correctedOrders() *correctedOrders {
	if h.corrected != nil {
		return h.corrected
	}
	return &correctedOrders{records: h.Store, start: h.startProvision}
}

// follow ends the record of the first attempt, which waits for an Organization
// that could not come or has already given up on it, and starts a new one with
// the plan and the Applications the first one held, which the event does not
// carry. Without a first record there is nothing to start: order.placed starts
// it.
//
// The new record carries the event, so the same event delivered twice finds it
// and starts nothing, unless again is set. started says that a new record
// began here.
func (c *correctedOrders) follow(ctx context.Context, tenantID, eventID string, again bool) (started bool, err error) {
	tenantID = strings.TrimSpace(tenantID)
	last, err := c.records.GetProvisionByTenant(ctx, tenantID)
	if err != nil {
		return false, fmt.Errorf("corrected order %s: %w", tenantID, err)
	}
	if last == nil || (!again && eventID != "" && last.CorrectedBy == eventID) {
		return false, nil
	}
	if err := c.end(ctx, tenantID); err != nil {
		return false, err
	}
	if _, err := c.start(ctx, store.Provision{
		TenantID: tenantID, OrderID: last.OrderID, PlanID: last.PlanID, Apps: last.Apps, Subdomain: last.Subdomain, CorrectedBy: eventID,
	}); err != nil {
		return false, fmt.Errorf("corrected order %s: %w", tenantID, err)
	}
	slog.Info("corrected order: its installation is followed again", "tenant_id", tenantID, "last_provision_id", last.ID)
	return true, nil
}

// end ends the running record of an order. Its workflow then fails nothing.
func (c *correctedOrders) end(ctx context.Context, tenantID string) error {
	if _, err := c.records.ReapStaleInFlightProvision(ctx, strings.TrimSpace(tenantID), 0); err != nil {
		return fmt.Errorf("corrected order %s: %w", tenantID, err)
	}
	return nil
}
