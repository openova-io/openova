package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/openova-io/openova/core/services/shared/events"
	"github.com/openova-io/openova/core/services/shared/respond"
	"github.com/openova-io/openova/core/services/tenant/catalog"
	"github.com/openova-io/openova/core/services/tenant/store"
)

// orderChange marks an order as a change of an Organization that runs. The
// order's apps are the applications that shall be there, its add-ons are the
// whole list afterwards, and RemoveApps names the applications that go. The
// removal is a list of its own on purpose: an order may be applied hours after
// it was placed, and an application installed in between is never taken for one
// the customer gave up.
type orderChange struct {
	RemoveApps []string `json:"remove_apps"`
}

// The states the record keeps of an application that is on its way in or out.
const (
	appStateInstalling   = "installing"
	appStateUninstalling = "uninstalling"
)

// orderCheckRequest is what billing asks before it debits an order.
type orderCheckRequest struct {
	PackageSKU string       `json:"package_sku"`
	Apps       []string     `json:"apps"`
	Addons     []string     `json:"addons"`
	Change     *orderChange `json:"change"`
}

// OrderCheck handles POST /tenant/orgs/{id}/order-check: may the signed-in
// person place this order for this Organization, and can it be delivered? It
// writes nothing. The billing service asks it with the customer's own token
// before anything is debited, so a refusal costs nothing. 200 is a yes; 403 is
// no right to order; 409 and 422 name what the order gets wrong. A yes also
// says whether an earlier purchase was launched and which order the record
// holds, so billing can refuse a second one while a paid order is on its way.
func (h *Handler) OrderCheck(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if _, ok := h.requireOwnerOrAdmin(w, r, id); !ok {
		return
	}
	var req orderCheckRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&req); err != nil {
		respond.Error(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	t, err := h.Store.GetTenant(r.Context(), id)
	if err != nil {
		respond.Error(w, http.StatusInternalServerError, "failed to fetch organization")
		return
	}
	if t == nil || t.Status == "deleted" {
		respond.Error(w, http.StatusNotFound, "organization not found")
		return
	}
	if req.Change != nil && t.Status != "active" {
		refuseChange(w, "organization-not-ready", "The organization is not running yet, or it is suspended. Its plan can be changed when it runs.")
		return
	}
	if !h.checkWishedApps(r.Context(), w, req.Apps) {
		return
	}
	pkg, ok := h.planOfOffer(r.Context(), w, req.PackageSKU)
	if !ok {
		return
	}
	for _, sku := range events.BSSAddonSKUs(req.Addons) {
		if !slices.Contains(pkg.Addons, sku) {
			refuseWish(w, "addon-unknown", fmt.Sprintf("The add-on %q is not offered with this plan.", sku))
			return
		}
	}
	if t.Status == "active" && !h.checkChange(r.Context(), w, t, req, pkg) {
		return
	}
	respond.OK(w, map[string]any{
		"status": "ok", "launched": t.Status != statusPendingPayment, "order_id": t.OrderID,
	})
}

// checkChange checks the applications an order leaves on an Organization that
// runs: each ordered one can be installed, none that goes is needed by one that
// stays, and together they fit the ordered plan. An order without a change
// leaves the applications as they are, so only the plan is judged.
func (h *Handler) checkChange(ctx context.Context, w http.ResponseWriter, t *store.Tenant, req orderCheckRequest, pkg *catalog.Package) bool {
	known, err := h.listApps(ctx)
	if err != nil {
		slog.Error("order check: read catalog", "error", err)
		respond.Error(w, http.StatusBadGateway, "failed to look up apps")
		return false
	}
	var ordered, gone []string
	if req.Change != nil {
		ordered, gone = req.Apps, req.Change.RemoveApps
	}
	for _, sent := range gone {
		if slices.Contains(ordered, sent) {
			refuseWish(w, "app-conflict", fmt.Sprintf("The order both keeps and removes the app %q.", sent))
			return false
		}
	}
	plan := planAppChange(t, ordered, gone, known)
	switch {
	case len(plan.undeployable) > 0:
		refuseWish(w, "app-not-deployable", fmt.Sprintf("The app %q cannot be installed yet.", plan.undeployable[0]))
		return false
	case len(plan.leaving) > 0:
		refuseChange(w, "app-changing", fmt.Sprintf("The app %q is being removed. Order it again when it is gone.", plan.leaving[0]))
		return false
	case len(plan.needed) > 0:
		refuseWish(w, "app-needed", fmt.Sprintf("The app %q is needed by another app of the organization.", plan.needed[0]))
		return false
	}
	byID := make(map[string]*catalog.App, len(known))
	for i := range known {
		byID[known[i].ID] = &known[i]
	}
	if over, suggest := overCapacity(plan.result, nil, byID, pkg.Limits(), known); over {
		respond.JSON(w, http.StatusConflict, map[string]any{
			"error":              "plan capacity exceeded",
			"message":            "The apps of the organization would not fit this plan. Remove an app or choose a larger plan.",
			"upgrade_suggestion": suggest,
		})
		return false
	}
	return true
}

func refuseChange(w http.ResponseWriter, code, message string) {
	respond.JSON(w, http.StatusConflict, map[string]any{"error": code, "message": message})
}

func (h *Handler) listApps(ctx context.Context) ([]catalog.App, error) {
	if h.Catalog == nil {
		return nil, errors.New("no catalog reader configured")
	}
	return h.Catalog.ListApps(ctx)
}

// appInstall is one ordered application with the ids and slugs to deploy: its
// own and those of its dependencies that are not there yet.
type appInstall struct {
	target *catalog.App
	ids    []string
	slugs  []string
}

// appRemoval is one application that goes. entry is the value the record holds
// for it, which is an id or, from an old cart, a slug.
type appRemoval struct {
	target *catalog.App
	entry  string
}

// appChange is the difference between an Organization's applications and an order.
type appChange struct {
	install []appInstall
	remove  []appRemoval
	// result is the catalog ids that are there afterwards.
	result []string
	// What stands in the way, as slugs: cannot be installed; is just being
	// removed; is needed by an application that stays.
	undeployable, leaving, needed []string
}

// planAppChange computes the difference. Pure, so the check before the debit
// and the settlement use one rule. An app the catalog does not know and the
// withdrawn "sandbox" are left alone. An app still marked installing is in the
// difference again: its request may not have reached the event bus, and
// provisioning drops a repeat by its idempotency key.
func planAppChange(t *store.Tenant, ordered, gone []string, known []catalog.App) appChange {
	find := func(entry string) *catalog.App {
		for i := range known {
			if known[i].ID == entry || known[i].Slug == entry {
				return &known[i]
			}
		}
		return nil
	}
	var out appChange
	entries := map[string]string{} // catalog id -> the record's entry
	for _, entry := range t.Apps {
		if a := find(entry); a != nil {
			entries[a.ID] = entry
			out.result = append(out.result, a.ID)
		}
	}

	for _, sent := range gone {
		a := find(sent)
		if a == nil || a.Slug == "sandbox" {
			continue
		}
		entry, there := entries[a.ID]
		if !there {
			continue
		}
		out.remove = append(out.remove, appRemoval{target: a, entry: entry})
		out.result = slices.DeleteFunc(out.result, func(id string) bool { return id == a.ID })
	}

	for _, sent := range ordered {
		a := find(sent)
		if a == nil || a.Slug == "sandbox" {
			continue
		}
		if entry, there := entries[a.ID]; there {
			switch t.AppStates[entry] {
			case appStateUninstalling:
				out.leaving = append(out.leaving, a.Slug)
				continue
			case appStateInstalling:
			default:
				continue
			}
		}
		if !a.Deployable {
			out.undeployable = append(out.undeployable, a.Slug)
			continue
		}
		in := appInstall{target: a, ids: []string{a.ID}, slugs: []string{a.Slug}}
		for _, slug := range a.Dependencies {
			dep := find(slug)
			if dep == nil {
				continue
			}
			if entry, there := entries[dep.ID]; there && t.AppStates[entry] != appStateInstalling {
				continue
			}
			in.ids = append(in.ids, dep.ID)
			in.slugs = append(in.slugs, dep.Slug)
		}
		out.install = append(out.install, in)
		for _, id := range in.ids {
			if !slices.Contains(out.result, id) {
				out.result = append(out.result, id)
			}
		}
	}

	// An application that goes while one that stays needs it stays too.
	out.remove = slices.DeleteFunc(out.remove, func(rm appRemoval) bool {
		stays := slices.ContainsFunc(out.result, func(id string) bool {
			a := find(id)
			return a != nil && slices.Contains(a.Dependencies, rm.target.Slug)
		})
		if stays {
			out.needed = append(out.needed, rm.target.Slug)
			if !slices.Contains(out.result, rm.target.ID) {
				out.result = append(out.result, rm.target.ID)
			}
		}
		return stays
	})
	return out
}

// applyLaterOrder brings a settled order to an Organization that already runs:
// the plan, the add-ons and the overage terms go to provisioning as one event,
// a change order's applications as day-2 installs and removals, and the record
// is written LAST. The record's order time is the done mark: a failure before
// it leaves the mark unset, the caller answers 500, and billing's reconciler
// offers the order again. Every step before it can be repeated: the event
// carries a whole state, and an app change carries a key made of the order.
func (h *Handler) applyLaterOrder(ctx context.Context, id string, req launchRequest) error {
	if h.DayTwoLocks != nil {
		release := h.DayTwoLocks.acquire(id)
		defer release()
	}
	t, err := h.Store.GetTenant(ctx, id)
	if err != nil {
		return fmt.Errorf("read the organization: %w", err)
	}
	if t == nil || t.Status == "deleted" || t.Status == statusPendingPayment {
		return nil
	}
	after, delta, ok := laterOrder(*t, req)
	if !ok || (t.OrderedAt != nil && !t.OrderedAt.Before(*delta.OrderedAt)) {
		return nil // no order, or this one or a later one is already applied
	}

	if err := h.publishOrderApplied(ctx, after, *delta.OrderedAt); err != nil {
		return err
	}
	if req.Change != nil {
		if err := h.applyAppChange(ctx, &after, req); err != nil {
			return err
		}
	}
	changed, err := h.Store.ApplyOrder(ctx, id, delta)
	if err != nil {
		return fmt.Errorf("record the order: %w", err)
	}
	if changed {
		slog.Info("internal launch: a later order was applied to a launched Org",
			"tenant_id", id, "order_id", delta.OrderID, "package_sku", delta.PackageSKU)
	}
	return nil
}

// publishOrderApplied hands the purchase as it stands after the order to
// provisioning, which has it written to the Organization's desired state: the
// quota follows the plan from there.
func (h *Handler) publishOrderApplied(ctx context.Context, t store.Tenant, at time.Time) error {
	evt, err := events.NewEvent("tenant.order_applied", "tenant-service", t.ID, events.TenantOrderAppliedPayload{
		TenantCreatedPayload: purchasePayload(&t),
		OrderedAt:            at,
	})
	if err != nil {
		return fmt.Errorf("build tenant.order_applied: %w", err)
	}
	return h.publishTenantEvent(ctx, evt)
}

func (h *Handler) publishTenantEvent(ctx context.Context, evt *events.Event) error {
	pubCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	if err := h.Producer.Publish(pubCtx, "org.tenant.events", evt); err != nil {
		return fmt.Errorf("publish %s: %w", evt.Type, err)
	}
	return nil
}

// applyAppChange queues the installs and removals of a change order. What
// cannot be done any more (the catalog or the applications changed since the
// check) is logged and skipped: the plan the customer paid for is not held back
// by it, and an application others need is never removed.
func (h *Handler) applyAppChange(ctx context.Context, t *store.Tenant, req launchRequest) error {
	if len(req.Apps) == 0 && len(req.Change.RemoveApps) == 0 {
		return nil
	}
	known, err := h.listApps(ctx)
	if err != nil {
		return fmt.Errorf("read the catalog: %w", err)
	}
	plan := planAppChange(t, req.Apps, req.Change.RemoveApps, known)
	if len(plan.undeployable)+len(plan.leaving)+len(plan.needed) > 0 {
		slog.Warn("internal launch: part of an order's app changes does not apply any more",
			"tenant_id", t.ID, "order_id", req.OrderID,
			"undeployable", plan.undeployable, "being_removed", plan.leaving, "needed", plan.needed)
	}
	orderID := strings.TrimSpace(req.OrderID)
	apps := slices.Clone(t.Apps)

	for _, rm := range plan.remove {
		if err := h.Store.SetAppState(ctx, t.ID, rm.entry, appStateUninstalling); err != nil {
			return fmt.Errorf("mark %s as uninstalling: %w", rm.target.Slug, err)
		}
		apps = slices.DeleteFunc(apps, func(e string) bool { return e == rm.entry })
		evt, err := events.NewEvent("tenant.app_uninstall_requested", "tenant-service", t.ID, map[string]any{
			"tenant_id":       t.ID,
			"tenant_slug":     t.Subdomain,
			"plan_id":         t.PlanID,
			"app_slug":        rm.target.Slug,
			"app_id":          rm.entry,
			"idempotency_key": orderID + ":remove:" + rm.target.Slug,
			"apps":            slices.Clone(apps),
		})
		if err != nil {
			return fmt.Errorf("build the removal of %s: %w", rm.target.Slug, err)
		}
		if err := h.publishTenantEvent(ctx, evt); err != nil {
			return err
		}
	}

	for _, in := range plan.install {
		states := make(map[string]string, len(in.ids))
		for _, id := range in.ids {
			states[id] = appStateInstalling
			if !slices.Contains(apps, id) {
				apps = append(apps, id)
			}
		}
		if err := h.Store.AtomicAppendApps(ctx, t.ID, in.ids, states); err != nil {
			return fmt.Errorf("mark %s as installing: %w", in.target.Slug, err)
		}
		evt, err := events.NewEvent("tenant.app_install_requested", "tenant-service", t.ID, map[string]any{
			"tenant_id":       t.ID,
			"tenant_slug":     t.Subdomain,
			"plan_id":         t.PlanID,
			"app_slug":        in.target.Slug,
			"app_id":          in.target.ID,
			"idempotency_key": orderID + ":install:" + in.target.Slug,
			"deploy_ids":      in.ids,
			"deploy_slugs":    in.slugs,
			"apps":            slices.Clone(apps),
			"parent_domain":   t.ParentDomain,
		})
		if err != nil {
			return fmt.Errorf("build the install of %s: %w", in.target.Slug, err)
		}
		if err := h.publishTenantEvent(ctx, evt); err != nil {
			return err
		}
	}
	return nil
}

// laterOrder is what a settled order changes on an Organization that already
// runs, and the Organization after it: its plan and package, its overage terms
// and its add-ons. A change order names the whole purchase: its add-ons and its
// overage terms replace the former ones, also with fewer or none. Any other
// order adds its add-ons. The apps are not written here: applyAppChange
// installs and removes them. False when the body does not name an order with a
// package and its time.
func laterOrder(t store.Tenant, req launchRequest) (store.Tenant, store.Commerce, bool) {
	if strings.TrimSpace(req.PackageSKU) == "" || strings.TrimSpace(req.OrderID) == "" || req.OrderedAt == nil {
		return t, store.Commerce{}, false
	}
	at := req.OrderedAt.UTC()
	t.AddOns = slices.Clone(t.AddOns)
	hadGrow := t.GrowCeiling != nil || t.SpendLimitMonth != ""
	if req.Change != nil && events.NormaliseOverageMode(req.OverageMode) != "" {
		t.GrowCeiling, t.SpendLimitMonth = nil, ""
	}
	req.OrderedAt = nil // merges the add-ons, leaves the apps
	delta := applyLaunchCommerce(&t, req)
	if req.Change != nil {
		delta.Addons = nil
		delta.ReplaceAddons = append([]string{}, events.BSSAddonSKUs(req.Addons)...)
		t.AddOns = delta.ReplaceAddons
		delta.ClearGrow = hadGrow && delta.OverageMode != ""
	}
	t.OrderedAt, delta.OrderedAt = &at, &at
	return t, delta, true
}
