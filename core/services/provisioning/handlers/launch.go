package handlers

import (
	"context"
	"fmt"
	"log/slog"
	"strings"

	"github.com/openova-io/openova/core/services/provisioning/store"
)

// One paid order can be launched more than once: an administrator launches a
// refused order again. Each launch is watched by its own workflow and has its
// own provision row. The tenant service gives every launch again a mark
// (launch_run) that sorts after each earlier one; the first launch has none.
// The mark travels in tenant.created, stands on the row and comes back in the
// events that end a launch, so an old workflow never judges a newer launch. It
// is a fencing token: whoever holds an older one is not listened to.
//
// Delivery is at least once, so every step here can run twice: a row ends once
// (compare-and-set in the store), and a launch that has a row starts no second
// workflow.

// provisionStore is what the handlers need from the provision records.
// *store.Store satisfies it; tests put one in memory.
type provisionStore interface {
	provisionDedupStore
	GetProvision(ctx context.Context, id string) (*store.Provision, error)
	ListProvisionsByTenant(ctx context.Context, tenantID string) ([]store.Provision, error)
	CreateProvision(ctx context.Context, p *store.Provision) error
	EndProvision(ctx context.Context, id string, p *store.Provision) (bool, error)
	SetProgress(ctx context.Context, id string, progress int) error
	UpdateStep(ctx context.Context, provisionID string, stepIndex int, step store.ProvisionStep) error
}

// provisions is the store of the provision records.
func (h *Handler) provisions() provisionStore {
	if h.Provisions != nil {
		return h.Provisions
	}
	return h.Store
}

// inFlight says whether the workflow of a provision still runs.
func inFlight(p *store.Provision) bool {
	return p.Status != "completed" && p.Status != "failed"
}

// sameOrder says whether two order ids can name one order. An order id is
// missing where the caller did not know it, and then the tenant decides.
func sameOrder(a, b string) bool {
	return a == "" || b == "" || a == b
}

// decidedLaunch returns the row that makes a new workflow for the launch run of
// an order needless, or nil: a newer launch of the order, the refusal of this
// one, or, for a launch again, the row it already has. The first launch is
// started by two triggers and keeps its own in-flight dedup.
func decidedLaunch(rows []store.Provision, orderID, run string) *store.Provision {
	for i := range rows {
		p := &rows[i]
		if !sameOrder(p.OrderID, orderID) {
			continue
		}
		if p.LaunchRun > run || (p.LaunchRun == run && (p.Refused || run != "")) {
			return p
		}
	}
	return nil
}

// newerLaunch says whether the tenant has a row of a later launch of the order.
func (h *Handler) newerLaunch(ctx context.Context, tenantID, orderID, run string) (bool, error) {
	rows, err := h.provisions().ListProvisionsByTenant(ctx, tenantID)
	if err != nil {
		return false, err
	}
	for i := range rows {
		if sameOrder(rows[i].OrderID, orderID) && rows[i].LaunchRun > run {
			return true, nil
		}
	}
	return false, nil
}

// supersede ends the rows of every earlier launch that still run. Nothing is
// published: the launch that takes their place tells the outcome.
func (h *Handler) supersede(ctx context.Context, tenantID, run string) error {
	rows, err := h.provisions().ListProvisionsByTenant(ctx, tenantID)
	if err != nil {
		return err
	}
	for i := range rows {
		p := &rows[i]
		if !inFlight(p) || p.LaunchRun >= run {
			continue
		}
		p.Status = "failed"
		if _, err := h.provisions().EndProvision(ctx, p.ID, p); err != nil {
			return err
		}
		slog.Info("provision ended: the order was launched again", "tenant_id", tenantID, "provision_id", p.ID, "launch_run", run)
	}
	return nil
}

// startLaunchedAgain starts the workflow of a launch again, once its
// Organization is accepted. The first launch gets its workflow from
// order.placed, which is not sent again: it also mails the receipt.
func (h *Handler) startLaunchedAgain(ctx context.Context, data tenantCreatedPayload, slug string) error {
	if data.LaunchRun == "" {
		return nil
	}
	if err := h.supersede(ctx, data.ID, data.LaunchRun); err != nil {
		return err
	}
	_, err := h.startProvisioning(ctx, data.ID, strings.TrimSpace(data.OrderID), data.PlanID, data.Apps, slug, data.LaunchRun)
	return err
}

// recordRefusal makes the refusal the end of the launch: the workflow that
// watches it ends without a word, and one that would start later finds the
// refusal. So the reason of the refusal stays the only one the owner is told.
func (h *Handler) recordRefusal(ctx context.Context, data tenantCreatedPayload, slug, reason string) error {
	ended, err := h.endRefused(ctx, data, reason)
	if err != nil || ended {
		return err
	}
	orderID := strings.TrimSpace(data.OrderID)
	p := &store.Provision{
		TenantID: data.ID, OrderID: orderID, PlanID: data.PlanID, Apps: append([]string{}, data.Apps...),
		Subdomain: slug, Steps: buildProvisionSteps(nil, nil, nil), LaunchRun: data.LaunchRun, Refused: true,
	}
	markProvisionFailed(p, 0, reason)
	if err := h.provisions().CreateProvision(ctx, p); err != nil {
		return err
	}
	// A workflow that started between the look and the insert saw no refusal.
	_, err = h.endRefused(ctx, data, reason)
	return err
}

// endRefused ends the running rows of the refused launch. It answers true when
// the refusal stands on a row, from now or from an earlier delivery.
func (h *Handler) endRefused(ctx context.Context, data tenantCreatedPayload, reason string) (bool, error) {
	rows, err := h.provisions().ListProvisionsByTenant(ctx, data.ID)
	if err != nil {
		return false, err
	}
	recorded := false
	for i := range rows {
		p := &rows[i]
		if p.LaunchRun != data.LaunchRun || !sameOrder(p.OrderID, strings.TrimSpace(data.OrderID)) {
			continue
		}
		if !inFlight(p) {
			recorded = recorded || p.Refused
			continue
		}
		p.Refused = true
		markProvisionFailed(p, 0, reason)
		ended, err := h.provisions().EndProvision(ctx, p.ID, p)
		if err != nil {
			return false, err
		}
		recorded = recorded || ended
	}
	return recorded, nil
}

// yieldToDecided ends a row that was inserted while its launch was refused or
// launched again. It answers true when the workflow must not start.
func (h *Handler) yieldToDecided(ctx context.Context, own *store.Provision) (bool, error) {
	rows, err := h.provisions().ListProvisionsByTenant(ctx, own.TenantID)
	if err != nil {
		return false, err
	}
	others := rows[:0]
	for _, p := range rows {
		if p.ID != own.ID {
			others = append(others, p)
		}
	}
	if decidedLaunch(others, own.OrderID, own.LaunchRun) == nil {
		return false, nil
	}
	own.Status = "failed"
	_, err = h.provisions().EndProvision(ctx, own.ID, own)
	return true, err
}

// completeProvision ends a provision as completed and says so. A row that has
// already ended says nothing.
func (h *Handler) completeProvision(ctx context.Context, provisionID, tenantID, subdomain string) {
	p, err := h.provisions().GetProvision(ctx, provisionID)
	if err != nil || p == nil {
		slog.Error("failed to get provision for completion", "error", err)
		return
	}
	p.Status = "completed"
	p.Progress = 100
	ended, err := h.provisions().EndProvision(ctx, provisionID, p)
	if err != nil {
		slog.Error("failed to mark provision as completed", "error", err)
		return
	}
	if !ended {
		slog.Info("provision completed after its end — not announced", "provision_id", provisionID, "tenant", subdomain)
		return
	}
	h.publishEvent(ctx, "provision.completed", tenantID, endOfLaunch(p, nil))
	slog.Info("provisioning completed", "provision_id", provisionID, "tenant", subdomain)
}

// endOfLaunch is the data of an event that ends the launch of p.
func endOfLaunch(p *store.Provision, more map[string]string) map[string]string {
	data := map[string]string{"provision_id": p.ID}
	for k, v := range more {
		data[k] = v
	}
	return withLaunchRun(data, p.LaunchRun)
}

// withLaunchRun adds the mark of a launch again; a first launch has none.
func withLaunchRun(data map[string]string, run string) map[string]string {
	if run != "" {
		data["launch_run"] = run
	}
	return data
}

// staleOrder says whether an event belongs to a launch that a newer one
// replaced, and otherwise takes the place of the earlier launches.
func (h *Handler) staleOrder(ctx context.Context, data tenantCreatedPayload) (bool, error) {
	newer, err := h.newerLaunch(ctx, data.ID, strings.TrimSpace(data.OrderID), data.LaunchRun)
	if err != nil {
		return false, fmt.Errorf("tenant.created %s: %w", data.Slug, err)
	}
	if newer || data.LaunchRun == "" {
		return newer, nil
	}
	return false, h.supersede(ctx, data.ID, data.LaunchRun)
}
