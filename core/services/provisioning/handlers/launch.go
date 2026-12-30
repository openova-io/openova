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
// Delivery is at least once, so every step here can run twice: a launch that has
// a row starts no second workflow, and a row that has ended is not ended again.
// The database reads a row and writes it back in two steps, so two writers of
// one row in the same moment can lose one of the two writes. An INSERT cannot be
// lost, so a decision that ends a launch from outside stands on a row of its own,
// and a workflow looks at the other rows before it speaks (overruled).

// provisionStore is what the handlers need from the provision records.
// *store.Store satisfies it; tests put one in memory.
type provisionStore interface {
	provisionDedupStore
	GetProvision(ctx context.Context, id string) (*store.Provision, error)
	GetProvisionByTenant(ctx context.Context, tenantID string) (*store.Provision, error)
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
// one, or the row this launch already has.
//
// The first launch (run is empty) is started by two triggers, and a trigger that
// finds its row still running goes on to dedupProvisionCreate, which also clears
// the row of a workflow that died. So a first launch is decided once it has
// ended (endedLaunch).
func decidedLaunch(rows []store.Provision, orderID, run string) *store.Provision {
	for i := range rows {
		p := &rows[i]
		if !sameOrder(p.OrderID, orderID) {
			continue
		}
		if p.LaunchRun > run || (p.LaunchRun == run && (p.Refused || run != "" || endedLaunch(p, orderID))) {
			return p
		}
	}
	return nil
}

// endedLaunch says whether p is the ended launch of this very order. The order
// is named, not guessed: without an id nothing tells this launch from the next
// one of the Organization. Ready or failed is the same here, because an event
// that comes again is not a wish to try again; that wish is "launch again" and
// carries a mark of its own. A failed row without a key was abandoned, not ended
// (store.ReapStaleInFlightProvision).
func endedLaunch(p *store.Provision, orderID string) bool {
	if orderID == "" || p.OrderID != orderID {
		return false
	}
	return p.Status == "completed" || (p.Status == "failed" && p.LaunchKey != "")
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
//
// The refusal has a row of its own, which no workflow writes. The row of a
// running workflow is ended too, but a step written in the same moment can put
// its old copy back (store.EndProvision), and then only the refusal's own row
// still tells (overruled).
func (h *Handler) recordRefusal(ctx context.Context, data tenantCreatedPayload, slug, reason string) error {
	rows, err := h.provisions().ListProvisionsByTenant(ctx, data.ID)
	if err != nil {
		return err
	}
	recorded := false
	for i := range rows {
		recorded = recorded || (rows[i].Refused && ofLaunch(&rows[i], data))
	}
	if !recorded {
		p := &store.Provision{
			TenantID: data.ID, OrderID: strings.TrimSpace(data.OrderID), PlanID: data.PlanID, Apps: append([]string{}, data.Apps...),
			Subdomain: slug, Steps: buildProvisionSteps(nil, nil, nil), LaunchRun: data.LaunchRun, Refused: true,
		}
		markProvisionFailed(p, 0, reason)
		if err := h.provisions().CreateProvision(ctx, p); err != nil {
			return err
		}
	}
	return h.endRefused(ctx, data, reason)
}

// ofLaunch says whether p is a row of the launch that data asks for.
func ofLaunch(p *store.Provision, data tenantCreatedPayload) bool {
	return p.LaunchRun == data.LaunchRun && sameOrder(p.OrderID, strings.TrimSpace(data.OrderID))
}

// endRefused ends the running rows of the refused launch. It looks after the
// refusal's own row was inserted: a workflow that starts later finds that row.
func (h *Handler) endRefused(ctx context.Context, data tenantCreatedPayload, reason string) error {
	rows, err := h.provisions().ListProvisionsByTenant(ctx, data.ID)
	if err != nil {
		return err
	}
	for i := range rows {
		p := &rows[i]
		if !inFlight(p) || !ofLaunch(p, data) {
			continue
		}
		p.Refused = true
		markProvisionFailed(p, 0, reason)
		if _, err := h.provisions().EndProvision(ctx, p.ID, p); err != nil {
			return err
		}
	}
	return nil
}

// overruled says whether another row of the tenant takes the word from the
// workflow of own: the refusal of its launch, or a newer launch. A workflow
// asks right before it publishes its end, because its own row can have lost
// that mark. When the rows cannot be read it speaks: an owner who is told
// nothing at all is worse off than one who is told twice.
func (h *Handler) overruled(ctx context.Context, own *store.Provision) bool {
	rows, err := h.provisions().ListProvisionsByTenant(ctx, own.TenantID)
	if err != nil {
		slog.Error("cannot see whether the launch was refused or replaced; its end is announced", "provision_id", own.ID, "error", err)
		return false
	}
	for i := range rows {
		p := &rows[i]
		if p.ID == own.ID || !sameOrder(p.OrderID, own.OrderID) {
			continue
		}
		if p.LaunchRun > own.LaunchRun || (p.LaunchRun == own.LaunchRun && p.Refused) {
			return true
		}
	}
	return false
}

// yieldToDecided ends a row that was inserted while its launch was refused or
// launched again. It answers true when the workflow must not start. After an
// error the caller returns it, so that the event comes again; the row is then
// remembered as one whose workflow never started (takeUnstarted), or the next
// delivery would take it for a launch that is under way.
func (h *Handler) yieldToDecided(ctx context.Context, own *store.Provision) (yielded bool, err error) {
	defer func() {
		if err != nil {
			h.unstarted.Store(own.ID, true)
		}
	}()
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

// takeUnstarted returns the running row of this launch whose workflow never
// started, or nil. One caller gets it. The memory is this process's: a restart
// between the two deliveries loses it, as it loses every running workflow.
func (h *Handler) takeUnstarted(rows []store.Provision, orderID, run string) *store.Provision {
	for i := range rows {
		p := &rows[i]
		if !inFlight(p) || p.LaunchRun != run || !sameOrder(p.OrderID, orderID) {
			continue
		}
		if _, ok := h.unstarted.LoadAndDelete(p.ID); ok {
			return p
		}
	}
	return nil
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
	if h.overruled(ctx, p) {
		slog.Info("provision completed for a launch that was refused or replaced — not announced", "provision_id", provisionID, "tenant", subdomain)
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
