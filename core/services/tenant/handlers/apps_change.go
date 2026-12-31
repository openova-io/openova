package handlers

import (
	"context"
	"errors"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"time"

	"github.com/google/uuid"

	"github.com/openova-io/openova/core/services/shared/events"
	"github.com/openova-io/openova/core/services/shared/respond"
	"github.com/openova-io/openova/core/services/tenant/catalog"
	"github.com/openova-io/openova/core/services/tenant/store"
)

var errDecideAgain = errors.New("the Organization changed since the decision")

// appsChange is a decided change of an Organization's apps.
type appsChange struct {
	state string   // the mark the console renders until the outcome
	ids   []string // the apps
	// announce hands the change over, with the number of its request.
	announce func(ctx context.Context, out store.Events, written *store.Tenant, request int64) error
}

// on is the change as a request of its own (store.BeginAppRequest), written only
// while still allows it. Provisioning sends its number back with the outcome.
// Unless the bus took the events, nothing carries the request and it is taken
// back: the retry the 503 asks for is not answered "already_installed".
func (c *appsChange) on(still func(*store.Tenant) error) store.Change {
	var request int64
	return store.Change{
		Edit: func(t *store.Tenant) error {
			if err := still(t); err != nil {
				return err
			}
			request = t.BeginAppRequest(c.state, c.ids...)
			return nil
		},
		Announce: func(ctx context.Context, out store.Events, written *store.Tenant) error {
			return c.announce(ctx, out, written, request)
		},
		TakeBack: func(t *store.Tenant) { t.TakeBackAppRequest(request) },
		Taken:    func(t *store.Tenant) { t.AppRequestTaken(request) },
	}
}

// changeApps lets decide look at the record and writes its change only while
// the record is still the one it decided on; otherwise it decides again. So the
// catalog and the offer are asked while nobody waits for this change. A caller
// who is overtaken again and again is told so after userWait. nil: the answer is
// written. A deleted Organization gets no order any more.
func (h *Handler) changeApps(w http.ResponseWriter, r *http.Request, id, what string,
	decide func(*store.Tenant) *appsChange) (read, written *store.Tenant) {
	for began := time.Now(); ; {
		t, err := h.organizations().GetTenant(r.Context(), id)
		if err != nil {
			slog.Error("application change: read the record", "tenant_id", id, "error", err)
			storeFailed(w, err, "failed to load organization")
			return nil, nil
		}
		if t == nil || t.Status == statusDeleted {
			respond.Error(w, http.StatusNotFound, "organization not found")
			return nil, nil
		}
		c := decide(t)
		if c == nil {
			return nil, nil
		}
		wait, cancel := personWait(r)
		written, err := h.organizations().Change(wait, id, c.on(func(now *store.Tenant) error {
			if !sameApps(t, now) {
				return errDecideAgain
			}
			return nil
		}))
		inVain := waitedInVain(wait, err) // asked before cancel ends the wait itself
		cancel()
		again := errors.Is(err, errDecideAgain)
		switch {
		case err == nil:
			return t, written
		case again && r.Context().Err() == nil && time.Since(began) < userWait:
			continue
		case errors.Is(err, store.ErrNotAnnounced):
			slog.Error(what+": the change is not queued", "error", err, "tenant_id", id)
			notQueued(w)
		case again || inVain:
			stillChanging(w, id, err)
		case errors.Is(err, store.ErrTenantNotFound):
			respond.Error(w, http.StatusNotFound, "organization not found")
		default:
			slog.Error(what+": the change failed", "error", err, "tenant_id", id)
			storeFailed(w, err, "failed to update organization")
		}
		return nil, nil
	}
}

// sameApps: an install and an uninstall are decided from these fields.
func sameApps(a, b *store.Tenant) bool {
	return a.Status == b.Status && slices.Equal(a.Apps, b.Apps) && maps.Equal(a.AppStates, b.AppStates) &&
		a.PlanID == b.PlanID && a.PackageSKU == b.PackageSKU
}

// catalogIndex finds the apps of the catalog by id and by slug.
func catalogIndex(apps []catalog.App) (byID, bySlug map[string]*catalog.App) {
	byID = make(map[string]*catalog.App, len(apps))
	bySlug = make(map[string]*catalog.App, len(apps))
	for i := range apps {
		byID[apps[i].ID] = &apps[i]
		bySlug[apps[i].Slug] = &apps[i]
	}
	return byID, bySlug
}

// installRequest is the body of InstallApp.
type installRequest struct {
	Slug       string            `json:"slug"`
	DepChoices map[string]string `json:"dep_choices"`
}

// decideInstall says what has to be deployed on t. nil: the answer is written.
func (h *Handler) decideInstall(w http.ResponseWriter, r *http.Request, t *store.Tenant, body installRequest) (*appsChange, []string) {
	apps, err := h.Catalog.ListApps(r.Context())
	if err != nil {
		slog.Error("install: list catalog", "error", err)
		respond.Error(w, http.StatusBadGateway, "failed to reach catalog")
		return nil, nil
	}
	byID, bySlug := catalogIndex(apps)
	target, ok := bySlug[body.Slug]
	if !ok {
		respond.Error(w, http.StatusNotFound, "app not found in catalog")
		return nil, nil
	}
	// Refuse installs of catalog entries that don't have a real deployment
	// template yet — before issue #102 these silently provisioned an nginx
	// placeholder that the UI happily reported as "installed".
	if !target.Deployable {
		respond.Error(w, http.StatusBadRequest,
			"app '"+body.Slug+"' is listed in the catalog but not yet deployable — try again after the provisioning template ships")
		return nil, nil
	}
	// Idempotency: if already installed, return OK without re-emitting.
	if contains(t.Apps, target.ID) {
		respond.OK(w, map[string]string{"status": "already_installed"})
		return nil, nil
	}
	toDeploy := appsToDeploy(t, target, bySlug, body.DepChoices)
	// Capacity check: sum existing footprint + new deployables vs the plan
	// package of the committed offer. It answers before the only write, so a
	// refusal commits nothing.
	if !h.planAllows(r.Context(), w, t.PlanID, t.PackageSKU, t.Apps, toDeploy, byID, apps) {
		return nil, nil
	}
	deploySlugs := make([]string, 0, len(toDeploy))
	for _, id := range toDeploy {
		if a, ok := byID[id]; ok {
			deploySlugs = append(deploySlugs, a.Slug)
		}
	}
	return &appsChange{
		// The console renders a progress state until provisioning confirms
		// readiness (the event provision.app_ready).
		state:    "installing",
		ids:      toDeploy,
		announce: h.announceInstall(r, target, toDeploy, deploySlugs, body.DepChoices),
	}, toDeploy
}

// appsToDeploy is the target and those of its dependencies that neither run
// already nor are to be reused.
func appsToDeploy(t *store.Tenant, target *catalog.App, bySlug map[string]*catalog.App, choices map[string]string) []string {
	toDeploy := []string{target.ID}
	for _, depSlug := range target.Dependencies {
		dep, ok := bySlug[depSlug]
		if !ok {
			continue
		}
		// Reuse an existing instance — do not re-deploy this dep.
		if choice, ok := choices[depSlug]; ok && choice != "dedicated" && choice != "" {
			continue
		}
		// Dep already running? Default to reuse (safe for shareable; for
		// non-shareable we still skip because two copies in one namespace
		// would collide — this is the conservative path).
		if contains(t.Apps, dep.ID) {
			continue
		}
		toDeploy = append(toDeploy, dep.ID)
	}
	return toDeploy
}

// announceInstall hands an install to provisioning: the event carries it
// (queueDayTwo), the HTTP call is the fast path. One idempotency key per click,
// shared by both, lets provisioning run it once. See issue #71.
func (h *Handler) announceInstall(r *http.Request, target *catalog.App, toDeploy, deploySlugs []string, choices map[string]string) func(context.Context, store.Events, *store.Tenant, int64) error {
	return func(ctx context.Context, out store.Events, written *store.Tenant, request int64) error {
		payload := map[string]any{
			"tenant_id":       written.ID,
			"tenant_slug":     written.Slug,
			"plan_id":         written.PlanID,
			"app_slug":        target.Slug,
			"app_id":          target.ID,
			"idempotency_key": uuid.NewString(),
			"app_request":     request,
			"deploy_ids":      toDeploy,
			"deploy_slugs":    deploySlugs,
			"dep_choices":     choices,
			"apps":            written.Apps,
			// #4999: the Org's chosen pool zone so day-2 app installs render under the
			// same TLD as the per-Org console (console==apps invariant).
			"parent_domain": written.ParentDomain,
		}
		return h.over(out).queueDayTwo(ctx, func() (*events.Event, error) {
			return events.NewEvent("tenant.app_install_requested", "tenant-service", written.ID, payload)
		}, "/provisioning/apps/install", r.Header.Get("Authorization"), written.ID, payload)
	}
}

// decideUninstall says how the app goes from t. nil: the answer is written.
func (h *Handler) decideUninstall(w http.ResponseWriter, r *http.Request, t *store.Tenant, slug string) *appsChange {
	apps, err := h.Catalog.ListApps(r.Context())
	if err != nil {
		respond.Error(w, http.StatusBadGateway, "failed to reach catalog")
		return nil
	}
	byID, bySlug := catalogIndex(apps)
	target, ok := bySlug[slug]
	if !ok {
		respond.Error(w, http.StatusNotFound, "app not found in catalog")
		return nil
	}
	if !contains(t.Apps, target.ID) {
		respond.OK(w, map[string]string{"status": "not_installed"})
		return nil
	}
	if dependents := installedDependents(t, target, byID); len(dependents) > 0 && r.URL.Query().Get("force") != "true" {
		respond.JSON(w, http.StatusConflict, map[string]any{
			"error":      "app has dependents",
			"message":    "Other apps rely on this one — remove them first or retry with ?force=true.",
			"dependents": dependents,
		})
		return nil
	}
	return &appsChange{
		// The app stays in Apps as "uninstalling", which the console shows as
		// "Removing…", until provisioning says it is gone (provision.app_removed).
		state:    "uninstalling",
		ids:      []string{target.ID},
		announce: h.announceUninstall(r, target),
	}
}

// installedDependents names the installed apps that rely on the target.
func installedDependents(t *store.Tenant, target *catalog.App, byID map[string]*catalog.App) []string {
	dependents := []string{}
	for _, id := range t.Apps {
		if a, ok := byID[id]; ok && a.ID != target.ID && contains(a.Dependencies, target.Slug) {
			dependents = append(dependents, a.Name)
		}
	}
	return dependents
}

// announceUninstall hands an uninstall to provisioning, with the apps that
// stay. The idempotency key: see announceInstall.
func (h *Handler) announceUninstall(r *http.Request, target *catalog.App) func(context.Context, store.Events, *store.Tenant, int64) error {
	return func(ctx context.Context, out store.Events, written *store.Tenant, request int64) error {
		stay := make([]string, 0, len(written.Apps))
		for _, id := range written.Apps {
			if id != target.ID {
				stay = append(stay, id)
			}
		}
		payload := map[string]any{
			"tenant_id":       written.ID,
			"tenant_slug":     written.Slug,
			"plan_id":         written.PlanID,
			"app_slug":        target.Slug,
			"app_id":          target.ID,
			"idempotency_key": uuid.NewString(),
			"app_request":     request,
			"apps":            stay,
		}
		return h.over(out).queueDayTwo(ctx, func() (*events.Event, error) {
			return events.NewEvent("tenant.app_uninstall_requested", "tenant-service", written.ID, payload)
		}, "/provisioning/apps/uninstall", r.Header.Get("Authorization"), written.ID, payload)
	}
}
