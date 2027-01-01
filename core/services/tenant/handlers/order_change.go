package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"time"

	"github.com/openova-io/openova/core/services/shared/events"
	"github.com/openova-io/openova/core/services/shared/respond"
	"github.com/openova-io/openova/core/services/tenant/catalog"
	"github.com/openova-io/openova/core/services/tenant/store"
)

// A change order is an order for an Organization that runs: another plan, its
// whole list of add-ons, and the applications that come and go. Billing asks
// OrderCheck before it debits one, and offers the settled one to the internal
// launch route until the record names it (applyChangeOrder).

// orderChange marks an order as a change of an Organization that runs. The
// order's cart names the applications that shall be there, RemoveApps those
// that go. The removal is a list of its own on purpose: an order may be applied
// hours after it was placed, and an application installed in between is never
// taken for one the customer gave up.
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
	Topology   string       `json:"topology"`
	Change     *orderChange `json:"change"`
}

// OrderCheck handles POST /tenant/orgs/{id}/order-check: may the signed-in
// person order this change for this Organization, and can it be delivered? It
// writes nothing. Billing asks it with the customer's own token before anything
// is debited, so a refusal costs nothing. 200 is a yes and names the order the
// record holds, so that billing refuses a second order while a paid one is on
// its way; 403 is no right to order; 409 and 422 name what the order gets wrong.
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
	t, err := h.organizations().GetTenant(r.Context(), id)
	if err != nil {
		storeFailed(w, err, "failed to fetch organization")
		return
	}
	if t == nil || t.Status == statusDeleted {
		respond.Error(w, http.StatusNotFound, "organization not found")
		return
	}
	if req.Change == nil {
		refuseWish(w, "change-required", "This Organization exists already. Order a change of it instead of a new one.")
		return
	}
	if t.Status != statusActive {
		refuseChange(w, "organization-not-ready", "The Organization does not run at the moment. Its plan can be changed when it runs.")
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
	if (t.Topology == topologyStandby) != (req.Topology == topologyStandby) {
		refuseChange(w, "topology-fixed", "The regions of a running Organization cannot be changed with its plan. Order the change without another choice of regions.")
		return
	}
	if !h.checkPlanStep(r.Context(), w, t, req, pkg) || !h.checkChange(r.Context(), w, t, req, pkg) {
		return
	}
	if t.OrderPending(t.OrderID) {
		// A launch put the purchase onto the record and the order is not in force
		// yet. Naming it here would let billing take the next one.
		refuseChange(w, "order-pending", "An earlier order of this Organization is paid and is still being applied. Nothing was charged now. Order again when it is done.")
		return
	}
	respond.OK(w, map[string]any{"status": "ok", "order_id": t.OrderID, "slug": t.Slug})
}

// topologyStandby is the one choice of regions that keeps a standby.
const topologyStandby = "active-hot-standby"

func refuseChange(w http.ResponseWriter, code, message string) {
	respond.JSON(w, http.StatusConflict, map[string]any{"error": code, "message": message})
}

// checkPlanStep lets an order through that takes a larger plan, or that keeps
// the plan (checkChange then asks that something else changes). Which plan is
// larger comes from the offer's shapes, never from a list of names here. It
// answers the request itself when the order is none of the two.
func (h *Handler) checkPlanStep(ctx context.Context, w http.ResponseWriter, t *store.Tenant, req orderCheckRequest, wanted *catalog.Package) bool {
	has := rowPlanSlug(t.PlanID, t.PackageSKU)
	if has == wanted.Slug() {
		return true
	}
	var present *catalog.Package
	if has != "" {
		var err error
		if present, err = h.Offer.PlanBySlug(ctx, has); err != nil {
			slog.Error("order check: read the present plan", "tenant_id", t.ID, "error", err)
			respond.Error(w, http.StatusBadGateway, "failed to look up plan")
			return false
		}
	}
	if present == nil {
		refuseChange(w, "plan-not-comparable", "The present plan of this Organization is not in the offer, so it cannot be changed here. Contact support; nothing was charged.")
		return false
	}
	if !largerPlan(present.Limits(), wanted.Limits()) {
		refuseChange(w, "plan-smaller", "This plan is not larger than the present one. Choose a larger plan; nothing was charged.")
		return false
	}
	return true
}

// largerPlan: no axis of b is below a's and one is above it. An axis that is
// not limited (0) is above every limit.
func largerPlan(a, b catalog.Limits) bool {
	above := false
	for _, axis := range [][2]int{{a.CpuMilli, b.CpuMilli}, {a.RamMB, b.RamMB}, {a.DiskGB, b.DiskGB}} {
		has, gets := axis[0], axis[1]
		switch {
		case has == gets:
		case gets == 0 || has != 0 && gets > has:
			above = true
		default:
			return false
		}
	}
	return above
}

// sameItems: both lists name the same things, in any order.
func sameItems(a, b []string) bool {
	in := func(list []string) func(string) bool {
		return func(s string) bool { return !slices.Contains(list, s) }
	}
	return !slices.ContainsFunc(a, in(b)) && !slices.ContainsFunc(b, in(a))
}

// checkChange checks what the order leaves on the Organization: each ordered
// application is in the catalog and can be installed, none that goes is needed
// by one that stays, together they fit the ordered plan, and an order for the
// present plan changes something else.
func (h *Handler) checkChange(ctx context.Context, w http.ResponseWriter, t *store.Tenant, req orderCheckRequest, pkg *catalog.Package) bool {
	known, err := h.listApps(ctx)
	if err != nil {
		slog.Error("order check: read catalog", "error", err)
		respond.Error(w, http.StatusBadGateway, "failed to look up apps")
		return false
	}
	for _, sent := range req.Apps {
		// "sandbox" is the withdrawn product an old cart may still hold.
		if sent != "sandbox" && !slices.ContainsFunc(known, func(a catalog.App) bool { return a.ID == sent || a.Slug == sent }) {
			refuseWish(w, "app-unknown", fmt.Sprintf("The app %q is not in the catalog.", sent))
			return false
		}
	}
	for _, sent := range req.Change.RemoveApps {
		if slices.Contains(req.Apps, sent) {
			refuseWish(w, "app-conflict", fmt.Sprintf("The order both keeps and removes the app %q.", sent))
			return false
		}
	}
	plan := planAppChange(t, req.Apps, req.Change.RemoveApps, known)
	switch {
	case len(plan.undeployable) > 0:
		refuseWish(w, "app-not-deployable", fmt.Sprintf("The app %q cannot be installed yet.", plan.undeployable[0]))
		return false
	case len(plan.leaving) > 0:
		refuseChange(w, "app-changing", fmt.Sprintf("The app %q is being removed. Order it again when it is gone.", plan.leaving[0]))
		return false
	case len(plan.needed) > 0:
		refuseWish(w, "app-needed", fmt.Sprintf("The app %q is needed by another app of the Organization.", plan.needed[0]))
		return false
	}
	if rowPlanSlug(t.PlanID, t.PackageSKU) == pkg.Slug() && len(plan.install)+len(plan.remove) == 0 &&
		sameItems(events.BSSAddonSKUs(t.AddOns), events.BSSAddonSKUs(req.Addons)) {
		refuseChange(w, "plan-same", "The Organization has this plan already. Choose a larger plan; nothing was charged.")
		return false
	}
	byID, _ := catalogIndex(known)
	if over, suggest := overCapacity(plan.result, nil, byID, pkg.Limits(), known); over {
		respond.JSON(w, http.StatusConflict, map[string]any{
			"error":              "plan capacity exceeded",
			"message":            "The apps of the Organization would not fit this plan. Remove an app or choose a larger plan.",
			"upgrade_suggestion": suggest,
		})
		return false
	}
	return true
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

// entries are the values of the record the change touches: those that go and
// those that come.
func (c appChange) entries() (going, coming []string) {
	for _, rm := range c.remove {
		going = append(going, rm.entry)
	}
	for _, in := range c.install {
		coming = append(coming, in.ids...)
	}
	return going, coming
}

// planAppChange computes the difference. Pure, so the check before the debit
// and the settlement use one rule. An app the catalog does not know and the
// withdrawn "sandbox" are left alone, and so is one that is being installed.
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
		if !there || t.AppStates[entry] == appStateUninstalling {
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
			if t.AppStates[entry] == appStateUninstalling {
				out.leaving = append(out.leaving, a.Slug)
			}
			continue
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
			if _, there := entries[dep.ID]; there {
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

var (
	// errHasLaterOrder: the record names this order or a later one.
	errHasLaterOrder = errors.New("the Organization has this order or a later one")
	// errAppsHandedOver: a request for one of the order's applications is being
	// handed over, so what becomes of it is not known yet.
	errAppsHandedOver = errors.New("an application of this order is just being changed")
	// errChangeNotThere: the order is not on the record; it has to be offered again.
	errChangeNotThere = errors.New("the Organization does not have the change yet")
	// errOrderOut: the order is with provisioning, or failed a moment ago.
	errOrderOut = errors.New("the change order is being applied")
	// errOtherOrder: one paid change after the other.
	errOtherOrder = errors.New("another paid order of the Organization is not in force yet")
	// errNoOrderTime: without its time nobody can say which order is the later one.
	errNoOrderTime = errors.New("the change order does not say when it was placed")
)

const (
	// orderOutcomeWait is when an order that provisioning says nothing about goes
	// out again. Provisioning itself tries for 6 hours and then says that it gave
	// up, so that after this time no answer is on its way.
	orderOutcomeWait = 7 * time.Hour
	// orderRetryAfter is the pause after a failure.
	orderRetryAfter = 15 * time.Minute

	orderWithoutOutcome = "provisioning did not say what became of the order"
)

// hasOrder: this order, or one that was placed later, is in force. An order on
// its way is not, also when a launch wrote its purchase onto the record.
func hasOrder(t *store.Tenant, c store.Commerce) bool {
	if t.OrderPending(c.OrderID) {
		return false
	}
	return t.OrderID == c.OrderID || t.OrderedAt != nil && !t.OrderedAt.Before(*c.OrderedAt)
}

// applyChangeOrder brings the settled change order to its Organization and
// returns the record after it: the order is in force (hasOrder), or on its way
// (store.PendingOrder). An error says that it did not go out. Billing keeps the
// order open until it is in force, and offers it again.
//
// The hand-over is at least once, and the record names the order LAST: first
// the record holds it as pending and marks the applications, then everything
// goes to provisioning, and when provisioning says that the Organization's file
// carries the order, the record takes the purchase (onOrderEnded). A process
// that ends in between leaves a pending order that did not go out, and the next
// offer does it all again. That is safe, since the event carries a whole
// purchase with its time and not a difference, and since an application whose
// request was lost goes back by itself (store.AppUndo). nil and no error: there
// is no record.
func (h *Handler) applyChangeOrder(ctx context.Context, id string, launch launchRequest) (*store.Tenant, error) {
	bought := launchCommerce(launch)
	if bought.OrderID == "" {
		return nil, errNotSettled
	}
	if bought.OrderedAt == nil {
		return nil, errNoOrderTime
	}
	t, err := h.organizations().GetTenant(ctx, id)
	if err != nil {
		return nil, fmt.Errorf("read the organization: %w", err)
	}
	if t != nil && t.Status == statusDeleted {
		return h.withdrawOfDeleted(ctx, id, bought.OrderID)
	}
	if t == nil || hasOrder(t, bought) {
		return t, nil
	}
	if t.Status == statusPendingPayment {
		return nil, errChangeNotThere // its first order is not settled; nothing runs that could change
	}
	var known []catalog.App
	if launch.Cart != nil && len(launch.Cart.Apps) > 0 || len(launch.Change.RemoveApps) > 0 {
		if known, err = h.listApps(ctx); err != nil {
			return nil, fmt.Errorf("read the catalog: %w", err)
		}
	}
	_, err = h.organizations().Change(ctx, id, h.changeByOrder(launch, bought, known))
	if err != nil && !errors.Is(err, errHasLaterOrder) && !errors.Is(err, errOrderOut) {
		return nil, err
	}
	// Whether the order went out is read, not assumed: a failed last write is
	// only logged by the store.
	t, err = h.organizations().GetTenant(ctx, id)
	switch {
	case err != nil:
		return nil, fmt.Errorf("read the organization again: %w", err)
	case t != nil && t.Status == statusDeleted:
		return h.withdrawOfDeleted(ctx, id, bought.OrderID)
	case t != nil && !hasOrder(t, bought) && !isOut(t, bought):
		return nil, errChangeNotThere
	}
	return t, nil
}

// withdrawOfDeleted takes the order off the record of a deleted Organization and
// returns that record. Billing pays the order back when it hears "deleted", and a
// sovereign-admin may set the Organization back: the order must not come into
// force then, nor hold the next one back. An error, also when it was set back
// meanwhile: nothing is said, and billing offers the order again.
func (h *Handler) withdrawOfDeleted(ctx context.Context, id, order string) (*store.Tenant, error) {
	return h.organizations().Change(ctx, id, store.Change{Edit: func(t *store.Tenant) error {
		if t.Status != statusDeleted {
			return errChangeNotThere
		}
		t.WithdrawOrder(order)
		return nil
	}})
}

// isOut: the order is pending and went to provisioning.
func isOut(t *store.Tenant, c store.Commerce) bool {
	return t.OrderPending(c.OrderID) && t.PendingOrder.SentAt != nil
}

// goesOut reports whether a pending order goes to provisioning now: it never
// did, its last failure is a while ago, or nobody said what became of it.
func goesOut(p *store.PendingOrder, now time.Time) bool {
	switch {
	case p == nil || p.SentAt == nil:
		return true
	case p.Ended:
		return now.Sub(*p.SentAt) >= orderRetryAfter
	}
	return now.Sub(*p.SentAt) >= orderOutcomeWait
}

// changeByOrder is the change a settled order makes on a running Organization.
// An order that went out before sends its purchase alone: its applications were
// asked for then, each has its own outcome, and a second removal could take one
// the customer installed again since.
func (h *Handler) changeByOrder(launch launchRequest, bought store.Commerce, known []catalog.App) store.Change {
	var (
		plan    appChange
		before  []string
		request int64
		ordered []string
		former  *store.PendingOrder
	)
	if launch.Cart != nil {
		ordered = launch.Cart.Apps
	}
	return store.Change{
		Edit: func(t *store.Tenant) error {
			if t.Status == statusDeleted {
				return errHasLaterOrder // nothing is applied any more; the caller reads the status
			}
			if hasOrder(t, bought) {
				return errHasLaterOrder
			}
			if slices.Contains(t.WithdrawnOrders, bought.OrderID) {
				return errOrderPaidBack
			}
			now := time.Now().UTC()
			former = t.PendingOrder
			if former != nil && !t.OrderPending(bought.OrderID) {
				return errOtherOrder
			}
			if !goesOut(former, now) {
				return errOrderOut
			}
			t.PendingOrder = &store.PendingOrder{OrderID: bought.OrderID, Bought: bought, AskedAt: now}
			if former != nil {
				t.PendingOrder.Failure, t.PendingOrder.Doubt = former.Failure, former.Doubt
				if former.SentAt == nil {
					t.PendingOrder.Doubt = &former.AskedAt
				}
			}
			if former != nil && former.SentAt != nil {
				t.PendingOrder.SentAt = &now
				if !former.Ended {
					t.PendingOrder.Failure = orderWithoutOutcome
				}
				plan, request = appChange{}, 0
				return nil
			}
			before = slices.Clone(t.Apps)
			plan = planAppChange(t, ordered, launch.Change.RemoveApps, known)
			going, coming := plan.entries()
			for _, app := range slices.Concat(going, coming) {
				if len(t.AppUndos[app]) > 0 {
					return errAppsHandedOver
				}
			}
			// One version of the record gives both the same number.
			request = t.BeginAppRequest(appStateUninstalling, going...)
			request = max(request, t.BeginAppRequest(appStateInstalling, coming...))
			return nil
		},
		Announce: func(ctx context.Context, out store.Events, written *store.Tenant) error {
			after := *written
			after.ApplyPurchase(bought)
			if left := slices.Concat(plan.undeployable, plan.leaving, plan.needed); len(left) > 0 {
				// The catalog or the applications changed since the check. The plan
				// the customer paid for is not held back by it.
				slog.Warn("part of an order's app changes does not apply any more",
					"tenant_id", written.ID, "order_id", bought.OrderID, "apps", left)
			}
			return announceChangeOrder(ctx, out, &after, *bought.OrderedAt, plan, before, request)
		},
		TakeBack: func(t *store.Tenant) {
			t.TakeBackAppRequest(request)
			// Part of it may have gone out all the same. A first try stays as one
			// that did not go out; a later one leaves what was known before it.
			if t.OrderPending(bought.OrderID) && former != nil && former.SentAt != nil {
				back := *former
				back.Doubt = &t.PendingOrder.AskedAt
				t.PendingOrder = &back
			}
		},
		// The outcome may have come before this: then the order is not pending any
		// more, or has ended.
		Taken: func(t *store.Tenant) {
			t.AppRequestTaken(request)
			if t.OrderPending(bought.OrderID) && t.PendingOrder.SentAt == nil {
				now := time.Now().UTC()
				t.PendingOrder.SentAt = &now
			}
		},
	}
}

// announceChangeOrder hands the order to provisioning: the whole purchase as it
// stands after it, from which the quota follows, then each application that
// goes and each that comes. The key of an application names the order and the
// number of this request: the same message twice is one change, and a request
// that is made again after a lost one is run again, so that its outcome
// carries the number the record waits for.
func announceChangeOrder(ctx context.Context, out store.Events, t *store.Tenant, at time.Time, plan appChange, apps []string, request int64) error {
	// Each caller names its event type in the call of NewEvent, where the check
	// of docs/contracts/C3-event-subjects.yaml reads it.
	send := func(evt *events.Event, err error) error {
		if err != nil {
			return fmt.Errorf("build an event of the change order: %w", err)
		}
		ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		if err := out.Publish(ctx, "org.tenant.events", evt); err != nil {
			return fmt.Errorf("publish %s: %w", evt.Type, err)
		}
		return nil
	}
	if err := send(events.NewEvent("tenant.order_applied", "tenant-service", t.ID, events.TenantOrderAppliedPayload{
		TenantCreatedPayload: purchasePayload(t), OrderedAt: at,
	})); err != nil {
		return err
	}
	dayTwo := func(what string, app *catalog.App, entry string) map[string]any {
		return map[string]any{
			"tenant_id": t.ID, "tenant_slug": t.Slug, "plan_id": t.PlanID,
			"app_slug": app.Slug, "app_id": entry, "app_request": request,
			"idempotency_key": fmt.Sprintf("%s:%s:%s:%d", t.OrderID, what, app.Slug, request),
			"apps":            slices.Clone(apps),
		}
	}
	for _, rm := range plan.remove {
		apps = slices.DeleteFunc(slices.Clone(apps), func(e string) bool { return e == rm.entry })
		if err := send(events.NewEvent("tenant.app_uninstall_requested", "tenant-service", t.ID, dayTwo("remove", rm.target, rm.entry))); err != nil {
			return err
		}
	}
	for _, in := range plan.install {
		for _, id := range in.ids {
			if !slices.Contains(apps, id) {
				apps = append(slices.Clone(apps), id)
			}
		}
		payload := dayTwo("install", in.target, in.target.ID)
		payload["deploy_ids"], payload["deploy_slugs"], payload["parent_domain"] = in.ids, in.slugs, t.ParentDomain
		if err := send(events.NewEvent("tenant.app_install_requested", "tenant-service", t.ID, payload)); err != nil {
			return err
		}
	}
	return nil
}

// launchChange answers billing's offer of a settled change order. order_id is
// the offered order once the Organization has it or a later one; billing closes
// the order on that and on nothing else. Until then `change` says that the order
// is on its way ("applying"), or that a try failed and why ("failed").
func (h *Handler) launchChange(w http.ResponseWriter, r *http.Request, id string, launch launchRequest) {
	t, err := h.applyChangeOrder(r.Context(), id, launch)
	if err != nil {
		slog.Error("internal launch: the change order is not applied, billing tries again",
			"tenant_id", id, "order_id", launch.OrderID, "error", err)
		respond.JSON(w, http.StatusServiceUnavailable, map[string]any{
			"error": "the change could not be applied, try again", "announced": false,
		})
		return
	}
	if t == nil {
		respond.Error(w, http.StatusNotFound, "tenant not found")
		return
	}
	answer := map[string]any{"id": id, "launched": false, "status": t.Status}
	switch {
	case t.Status == statusDeleted:
	case !t.OrderPending(launch.OrderID):
		answer["order_id"] = launch.OrderID
	case t.PendingOrder.Failure != "":
		answer["change"], answer["reason"] = "failed", t.PendingOrder.Failure
	default:
		answer["change"] = "applying"
	}
	slog.Info("internal launch: a change order was offered", "tenant_id", id,
		"order_id", launch.OrderID, "status", t.Status, "in_force", answer["order_id"] != nil)
	respond.JSON(w, http.StatusOK, answer)
}
