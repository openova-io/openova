package handlers

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/openova-io/openova/core/services/shared/events"
	"github.com/openova-io/openova/core/services/shared/respond"
	"github.com/openova-io/openova/core/services/tenant/catalog"
	"github.com/openova-io/openova/core/services/tenant/store"
)

// InstallApp handles POST /tenant/orgs/{id}/apps — adds an app to an existing
// workspace. Membership is required. Dependencies are resolved from the
// catalog. Shareable deps may be marked "dedicated" (new instance) or given
// an existing instance slug to reuse via the optional dep_choices map.
//
// Responses:
//   - 200 queued    — event published, provisioning will pick it up
//   - 400 bad input — missing/invalid slug
//   - 404           — app not in catalog
//   - 409 capacity  — install would exceed plan limits; body includes
//     upgrade_suggestion with the next tier's slug
//   - 501           — catalog client unavailable at startup
//   - 503 not queued — the event bus did not take the change; nothing
//     changed, Retry-After asks the caller to try again
func (h *Handler) InstallApp(w http.ResponseWriter, r *http.Request) {
	tenantID := r.PathValue("id")
	if _, ok := h.requireOwnerOrAdmin(w, r, tenantID); !ok {
		return
	}
	if h.Catalog == nil {
		respond.Error(w, http.StatusNotImplemented, "catalog client not configured — day-2 installs unavailable")
		return
	}

	var body installRequest
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		respond.Error(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	if body.Slug == "" {
		respond.Error(w, http.StatusBadRequest, "slug is required")
		return
	}

	r, done := oneWait(r)
	defer done()
	// Read before the wait, so that a time used up by the wait is never told as
	// a catalog that does not answer.
	apps, err := h.Catalog.ListApps(r.Context())
	if err != nil {
		slog.Error("install: list catalog", "error", err)
		respond.Error(w, http.StatusBadGateway, "failed to reach catalog")
		return
	}

	var toDeploy []string
	_, written := h.changeApps(w, r, tenantID, "install", func(t *store.Tenant) *appsChange {
		c, ids := h.decideInstall(w, r, t, body, apps)
		toDeploy = ids
		return c
	})
	if written == nil {
		return
	}
	respond.OK(w, map[string]any{
		"status":     "queued",
		"apps":       written.Apps,
		"app_states": written.AppStates,
		"deployed":   toDeploy,
	})
}

// UninstallApp handles DELETE /organizations/{id}/apps/{slug} — removes an app
// from an existing workspace. If other installed apps depend on this one and
// the caller hasn't set ?force=true, responds 409 listing the dependents. A
// change the event bus does not take answers 503 and leaves the state as read.
func (h *Handler) UninstallApp(w http.ResponseWriter, r *http.Request) {
	tenantID := r.PathValue("id")
	slug := r.PathValue("slug")
	if _, ok := h.requireOwnerOrAdmin(w, r, tenantID); !ok {
		return
	}
	if h.Catalog == nil {
		respond.Error(w, http.StatusNotImplemented, "catalog client not configured — day-2 removals unavailable")
		return
	}

	r, done := oneWait(r)
	defer done()
	// Read before the wait, see InstallApp.
	apps, err := h.Catalog.ListApps(r.Context())
	if err != nil {
		respond.Error(w, http.StatusBadGateway, "failed to reach catalog")
		return
	}

	read, _ := h.changeApps(w, r, tenantID, "uninstall", func(t *store.Tenant) *appsChange {
		return h.decideUninstall(w, r, t, slug, apps)
	})
	if read == nil {
		return
	}
	respond.OK(w, map[string]any{"status": "queued", "apps": read.Apps, "app_states": read.AppStates})
}

// queueDayTwo hands a day-2 change to provisioning. The event is the change's
// durable carrier: provisioning's subscriber retries it while catalyst-api is
// unavailable (its rule for a transient failure), so a failure to publish it
// is an error returned to the caller, and the HTTP fast path is not taken —
// nothing is queued. Then the HTTP call, which provisioning dedups with the
// event by idempotency_key; its failure leaves the event to carry the change.
// newEvent builds the event: each caller's closure names the event type as a
// literal at its NewEvent call, where the service-model guard reads it.
func (h *Handler) queueDayTwo(ctx context.Context, newEvent func() (*events.Event, error), path, authorization, tenantID string, payload map[string]any) error {
	evt, err := newEvent()
	if err != nil {
		return fmt.Errorf("build the day-2 event: %w", err)
	}
	pubCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := h.Producer.Publish(pubCtx, "org.tenant.events", evt); err != nil {
		return fmt.Errorf("publish %s: %w", evt.Type, err)
	}
	store.AfterWrite(ctx, h.Producer, func(ctx context.Context) {
		if err := h.callProvisioning(ctx, path, authorization, payload); err != nil {
			slog.Error("day-2: the provisioning HTTP fast path failed; the event carries the change", "error", err, "tenant_id", tenantID, "event", evt.Type)
		}
	})
	return nil
}

// notQueued answers a day-2 change that queueDayTwo could not queue.
func notQueued(w http.ResponseWriter) {
	w.Header().Set("Retry-After", "5")
	respond.Error(w, http.StatusServiceUnavailable, "the change is not queued: the event bus did not take it; nothing changed, try again")
}

// UninstallPreview handles GET /organizations/{id}/apps/{slug}/uninstall-preview.
// It returns the classification the console's confirm modal renders: which
// backing services (databases, caches) would be purged versus retained
// because other installed apps still depend on them.
//
// Contract:
//
//	{
//	  "app_slug": "ghost",
//	  "app_name": "Ghost",
//	  "purged_services":   [{ "slug": "mysql", "name": "MySQL" }],
//	  "retained_services": [{ "slug": "redis", "name": "Redis" }],
//	  "dependents": []                // installed apps blocking uninstall
//	}
func (h *Handler) UninstallPreview(w http.ResponseWriter, r *http.Request) {
	tenantID := r.PathValue("id")
	slug := r.PathValue("slug")
	if _, ok := h.requireMembership(w, r, tenantID); !ok {
		return
	}
	if h.Catalog == nil {
		respond.Error(w, http.StatusNotImplemented, "catalog client not configured")
		return
	}
	tenant, err := h.organizations().GetTenant(r.Context(), tenantID)
	if err != nil {
		slog.Error("application change: read the record", "tenant_id", tenantID, "error", err)
		storeFailed(w, err, "failed to load organization")
		return
	}
	if tenant == nil {
		respond.Error(w, http.StatusNotFound, "organization not found")
		return
	}
	apps, err := h.Catalog.ListApps(r.Context())
	if err != nil {
		respond.Error(w, http.StatusBadGateway, "failed to reach catalog")
		return
	}
	bySlug := make(map[string]*catalog.App, len(apps))
	byID := make(map[string]*catalog.App, len(apps))
	for i := range apps {
		bySlug[apps[i].Slug] = &apps[i]
		byID[apps[i].ID] = &apps[i]
	}

	target, ok := bySlug[slug]
	if !ok {
		respond.Error(w, http.StatusNotFound, "app not found in catalog")
		return
	}

	type servicePreview struct {
		Slug string `json:"slug"`
		Name string `json:"name"`
	}
	preview := struct {
		AppSlug          string           `json:"app_slug"`
		AppName          string           `json:"app_name"`
		Installed        bool             `json:"installed"`
		PurgedServices   []servicePreview `json:"purged_services"`
		RetainedServices []servicePreview `json:"retained_services"`
		Dependents       []string         `json:"dependents"`
	}{
		AppSlug:          target.Slug,
		AppName:          target.Name,
		Installed:        contains(tenant.Apps, target.ID),
		PurgedServices:   []servicePreview{},
		RetainedServices: []servicePreview{},
		Dependents:       []string{},
	}

	// Dependents blocking the uninstall.
	for _, installedID := range tenant.Apps {
		a, ok := byID[installedID]
		if !ok || a.ID == target.ID {
			continue
		}
		for _, d := range a.Dependencies {
			if d == target.Slug {
				preview.Dependents = append(preview.Dependents, a.Name)
				break
			}
		}
	}

	// A dep is retained if any OTHER installed app depends on it.
	depCount := map[string]int{}
	for _, installedID := range tenant.Apps {
		if installedID == target.ID {
			continue
		}
		a, ok := byID[installedID]
		if !ok {
			continue
		}
		for _, d := range a.Dependencies {
			depCount[d]++
		}
	}
	for _, dep := range target.Dependencies {
		row := servicePreview{Slug: dep, Name: dep}
		if da, ok := bySlug[dep]; ok && da.Name != "" {
			row.Name = da.Name
		}
		if depCount[dep] > 0 {
			preview.RetainedServices = append(preview.RetainedServices, row)
		} else {
			preview.PurgedServices = append(preview.PurgedServices, row)
		}
	}

	respond.OK(w, preview)
}

// planUnknownMessage is the one sentence of a 409 plan-unknown: it names the
// way out for an Organization whose stored plan is not a plan of the offer.
const planUnknownMessage = "The plan of this organization is not a plan of the offer; an order or a sovereign-admin sets a plan of the offer."

// rowPlanSlug is the plan of an Organization's row. The row's package_sku is
// the authority, as billing treats it: a package_sku "plan.<slug>" gives the
// slug. Otherwise plan_id gives it through planSlug, so a stored "m" and a
// stored "plan.m" resolve alike. An empty result for a row that is not empty
// is a plan the offer cannot have.
func rowPlanSlug(planID, packageSKU string) string {
	if sku := strings.ToLower(strings.TrimSpace(packageSKU)); strings.HasPrefix(sku, catalog.PlanPrefix) {
		return strings.TrimPrefix(sku, catalog.PlanPrefix)
	}
	return planSlug(planID)
}

// planAllows is the plan capacity decision of an install, taken before any
// write. It answers the request itself and returns false when the install
// must not go on:
//
//   - a row whose plan_id AND package_sku are both EMPTY is the internal
//     Organization: no cap, and the offer is not read;
//   - otherwise the plan is rowPlanSlug: the package_sku "plan.<slug>" when
//     the row has one, else the slug of plan_id;
//   - an offer that cannot be read answers 502, never "no limit"; when the
//     time of the request is over it answers like every wait (stillChanging);
//   - a plan that is not a plan package of the offer answers 409 with the
//     reason plan-unknown and the way out (planUnknownMessage), never
//     "no limit";
//   - an install over the package's capacity answers 409 with the upgrade
//     suggestion.
func (h *Handler) planAllows(
	ctx context.Context,
	w http.ResponseWriter,
	planID string,
	packageSKU string,
	existing []string,
	toDeploy []string,
	byID map[string]*catalog.App,
	apps []catalog.App,
) bool {
	if strings.TrimSpace(planID) == "" && strings.TrimSpace(packageSKU) == "" {
		return true
	}
	slug := rowPlanSlug(planID, packageSKU)
	var pkg *catalog.Package
	if slug != "" {
		if h.Offer == nil {
			slog.Error("install: no offer reader configured", "plan_id", planID, "package_sku", packageSKU)
			respond.Error(w, http.StatusBadGateway, "failed to look up plan")
			return false
		}
		var err error
		pkg, err = h.Offer.PlanBySlug(ctx, slug)
		if err != nil && ctx.Err() != nil {
			stillChanging(w, "", fmt.Errorf("read the offer for plan %q: %w", slug, err))
			return false
		}
		if err != nil {
			slog.Error("install: read offer", "error", err, "plan_id", planID, "package_sku", packageSKU)
			respond.Error(w, http.StatusBadGateway, "failed to look up plan")
			return false
		}
	}
	if pkg == nil {
		slog.Warn("install: the plan of the organization is not a plan of the offer", "plan_id", planID, "package_sku", packageSKU)
		respond.JSON(w, http.StatusConflict, map[string]any{
			"error":   "plan-unknown",
			"message": planUnknownMessage,
		})
		return false
	}
	if over, suggest := overCapacity(existing, toDeploy, byID, pkg.Limits(), apps); over {
		respond.JSON(w, http.StatusConflict, map[string]any{
			"error":              "plan capacity exceeded",
			"message":            "Installing this app and its dependencies would exceed your plan's resources.",
			"upgrade_suggestion": suggest,
		})
		return false
	}
	return true
}

// overCapacity returns (true, suggestedNextPlan) when the union of
// existingAppIDs and newDeployIDs exceeds the plan limits on any axis.
// suggestedNextPlan is filled in with a naive "next tier" heuristic (nil if
// no larger plan is known).
func overCapacity(
	existing []string,
	toDeploy []string,
	byID map[string]*catalog.App,
	limits catalog.Limits,
	_ []catalog.App,
) (bool, string) {
	var cpu, ram, disk int
	for _, id := range existing {
		if a, ok := byID[id]; ok {
			cpu += a.CpuMilli
			ram += a.RamMB
			disk += a.DiskGB
		}
	}
	for _, id := range toDeploy {
		if contains(existing, id) {
			continue
		}
		if a, ok := byID[id]; ok {
			cpu += a.CpuMilli
			ram += a.RamMB
			disk += a.DiskGB
		}
	}
	if (limits.CpuMilli > 0 && cpu > limits.CpuMilli) ||
		(limits.RamMB > 0 && ram > limits.RamMB) ||
		(limits.DiskGB > 0 && disk > limits.DiskGB) {
		return true, suggestNextPlan(limits)
	}
	return false, ""
}

// suggestNextPlan maps the current plan's size class to the next one up. The
// tenant service doesn't introspect the full plan list here to avoid another
// catalog round-trip; the marketplace uses the same S→M→L→XL sizing so this
// lookup stays truthful.
func suggestNextPlan(cur catalog.Limits) string {
	switch {
	case cur.CpuMilli <= 2000:
		return "m"
	case cur.CpuMilli <= 4000:
		return "l"
	case cur.CpuMilli <= 8000:
		return "xl"
	default:
		return ""
	}
}

func contains(haystack []string, needle string) bool {
	for _, s := range haystack {
		if s == needle {
			return true
		}
	}
	return false
}
