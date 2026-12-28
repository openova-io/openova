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

// startProgress is startProvisioning.
type startProgress func(ctx context.Context, tenantID, orderID, planID string, apps []string, subdomain string) (*store.Provision, error)

// followCorrectedOrder follows the installation of an order that was sent
// again with a corrected owner's address (ACC-646). The record of the first
// attempt waits for an Organization that could not come, or has already given
// up on it: it is ended, and a new one starts with the plan and the
// Applications the first one held, which the event does not carry. Without a
// first record there is nothing to start: order.placed starts it.
//
// An event that is delivered twice starts the progress again and changes
// nothing else.
func followCorrectedOrder(ctx context.Context, records progressRecords, start startProgress, tenantID string) error {
	tenantID = strings.TrimSpace(tenantID)
	first, err := records.GetProvisionByTenant(ctx, tenantID)
	if err != nil {
		return fmt.Errorf("corrected order %s: %w", tenantID, err)
	}
	if first == nil {
		return nil
	}
	if _, err := records.ReapStaleInFlightProvision(ctx, tenantID, 0); err != nil {
		return fmt.Errorf("corrected order %s: %w", tenantID, err)
	}
	if _, err := start(ctx, tenantID, first.OrderID, first.PlanID, first.Apps, first.Subdomain); err != nil {
		return fmt.Errorf("corrected order %s: %w", tenantID, err)
	}
	slog.Info("corrected order: its installation is followed again", "tenant_id", tenantID, "first_provision_id", first.ID)
	return nil
}
