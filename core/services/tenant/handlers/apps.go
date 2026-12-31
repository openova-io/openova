package handlers

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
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

	var body struct {
		Slug       string            `json:"slug"`
		DepChoices map[string]string `json:"dep_choices"`
	}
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

	// "Already installed" and the capacity of the plan are decided from the
	// record as it is read here, so no other change of it comes in between.
	org, ok := h.lockOrganization(w, r, tenantID)
	if !ok {
		return
	}
	defer org.Release()

	tenant, err := h.Store.GetTenant(r.Context(), tenantID)
	if err != nil && waitedInVain(r.Context(), err) {
		stillChanging(w, tenantID, err)
		return
	}
	if err != nil || tenant == nil {
		respond.Error(w, http.StatusNotFound, "organization not found")
		return
	}

	byID := make(map[string]*catalog.App, len(apps))
	bySlug := make(map[string]*catalog.App, len(apps))
	for i := range apps {
		byID[apps[i].ID] = &apps[i]
		bySlug[apps[i].Slug] = &apps[i]
	}

	target, ok := bySlug[body.Slug]
	if !ok {
		respond.Error(w, http.StatusNotFound, "app not found in catalog")
		return
	}

	// Refuse installs of catalog entries that don't have a real deployment
	// template yet — before issue #102 these silently provisioned an nginx
	// placeholder that the UI happily reported as "installed".
	if !target.Deployable {
		respond.Error(w, http.StatusBadRequest,
			"app '"+body.Slug+"' is listed in the catalog but not yet deployable — try again after the provisioning template ships")
		return
	}

	// Idempotency: if already installed, return OK without re-emitting.
	if contains(tenant.Apps, target.ID) {
		respond.OK(w, map[string]string{"status": "already_installed"})
		return
	}

	// Resolve which apps actually need to be deployed: the target plus any
	// dependencies the user did not choose to reuse. Already-installed deps
	// are skipped (they're shared by default when re-requested).
	toDeploy := []string{target.ID}
	for _, depSlug := range target.Dependencies {
		dep, ok := bySlug[depSlug]
		if !ok {
			continue
		}
		// Reuse an existing instance — do not re-deploy this dep.
		if choice, ok := body.DepChoices[depSlug]; ok && choice != "dedicated" && choice != "" {
			continue
		}
		// Dep already running? Default to reuse (safe for shareable; for
		// non-shareable we still skip because two copies in one namespace
		// would collide — this is the conservative path).
		if contains(tenant.Apps, dep.ID) {
			continue
		}
		toDeploy = append(toDeploy, dep.ID)
	}

	// Capacity check: sum existing footprint + new deployables vs the plan
	// package of the committed offer. It answers before the only write below,
	// so a refusal commits nothing.
	if !h.planAllows(r.Context(), w, tenant.PlanID, tenant.PackageSKU, tenant.Apps, toDeploy, byID, apps) {
		return
	}

	// Commit: append to tenant.Apps and mark each as installing so the
	// console UI can render a progress state until provisioning confirms
	// readiness (via provision.app_ready event).
	tenant, request, ok := markAppRequest(w, r, org, tenantID, "installing", toDeploy...)
	if !ok {
		return
	}

	// Hand the change to provisioning: the event carries it (queueDayTwo),
	// the HTTP call is the fast path.
	deploySlugs := make([]string, 0, len(toDeploy))
	for _, id := range toDeploy {
		if a, ok := byID[id]; ok {
			deploySlugs = append(deploySlugs, a.Slug)
		}
	}
	// One idempotency key per user click, shared between HTTP + event so the
	// provisioning service can dedup the two transports into a single run.
	// See issue #71.
	idempotencyKey := uuid.NewString()
	payload := map[string]any{
		"tenant_id":       tenantID,
		"tenant_slug":     tenant.Slug,
		"plan_id":         tenant.PlanID,
		"app_slug":        target.Slug,
		"app_id":          target.ID,
		"idempotency_key": idempotencyKey,
		"app_request":     request,
		"deploy_ids":      toDeploy,
		"deploy_slugs":    deploySlugs,
		"dep_choices":     body.DepChoices,
		"apps":            tenant.Apps,
		// #4999: the Org's chosen pool zone so day-2 app installs render under the
		// same TLD as the per-Org console (console==apps invariant).
		"parent_domain": tenant.ParentDomain,
	}
	installEvent := func() (*events.Event, error) {
		return events.NewEvent("tenant.app_install_requested", "tenant-service", tenantID, payload)
	}
	if err := h.carryAppRequest(r, org, tenantID, request, installEvent, "/provisioning/apps/install", payload); err != nil {
		slog.Error("install: the change is not queued", "error", err, "tenant_id", tenantID)
		notQueued(w)
		return
	}

	respond.OK(w, map[string]any{
		"status":     "queued",
		"apps":       tenant.Apps,
		"app_states": tenant.AppStates,
		"deployed":   toDeploy,
	})
}

// UninstallApp handles DELETE /tenant/orgs/{id}/apps/{slug} — removes an app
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
	// Read before the wait, so that a time used up by the wait is never told as
	// a catalog that does not answer.
	apps, err := h.Catalog.ListApps(r.Context())
	if err != nil {
		respond.Error(w, http.StatusBadGateway, "failed to reach catalog")
		return
	}

	org, ok := h.lockOrganization(w, r, tenantID)
	if !ok {
		return
	}
	defer org.Release()

	tenant, err := h.Store.GetTenant(r.Context(), tenantID)
	if err != nil && waitedInVain(r.Context(), err) {
		stillChanging(w, tenantID, err)
		return
	}
	if err != nil || tenant == nil {
		respond.Error(w, http.StatusNotFound, "organization not found")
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
	if !contains(tenant.Apps, target.ID) {
		respond.OK(w, map[string]string{"status": "not_installed"})
		return
	}

	// Dependency reverse-lookup: find installed apps that list this as a dep.
	force := r.URL.Query().Get("force") == "true"
	dependents := []string{}
	for _, installedID := range tenant.Apps {
		a, ok := byID[installedID]
		if !ok || a.ID == target.ID {
			continue
		}
		for _, d := range a.Dependencies {
			if d == target.Slug {
				dependents = append(dependents, a.Name)
				break
			}
		}
	}
	if len(dependents) > 0 && !force {
		respond.JSON(w, http.StatusConflict, map[string]any{
			"error":      "app has dependents",
			"message":    "Other apps rely on this one — remove them first or retry with ?force=true.",
			"dependents": dependents,
		})
		return
	}

	// Commit: keep the app in tenant.Apps for now but flag it as
	// "uninstalling". The tenant consumer removes it from Apps once
	// provisioning publishes provision.app_removed. Until then the console
	// renders a "Removing…" state instead of misleading the user into
	// thinking the workload is already gone.
	tenant, request, ok := markAppRequest(w, r, org, tenantID, "uninstalling", target.ID)
	if !ok {
		return
	}

	// Build the post-uninstall app list for provisioning (the target is
	// still in tenant.Apps because we track it as "uninstalling" until the
	// provision.app_removed event arrives).
	postApps := make([]string, 0, len(tenant.Apps))
	for _, id := range tenant.Apps {
		if id != target.ID {
			postApps = append(postApps, id)
		}
	}
	// Shared idempotency key between HTTP + event so provisioning dedups them.
	// See issue #71.
	idempotencyKey := uuid.NewString()
	payload := map[string]any{
		"tenant_id":       tenantID,
		"tenant_slug":     tenant.Slug,
		"plan_id":         tenant.PlanID,
		"app_slug":        target.Slug,
		"app_id":          target.ID,
		"idempotency_key": idempotencyKey,
		"app_request":     request,
		"apps":            postApps,
	}
	uninstallEvent := func() (*events.Event, error) {
		return events.NewEvent("tenant.app_uninstall_requested", "tenant-service", tenantID, payload)
	}
	if err := h.carryAppRequest(r, org, tenantID, request, uninstallEvent, "/provisioning/apps/uninstall", payload); err != nil {
		slog.Error("uninstall: the change is not queued", "error", err, "tenant_id", tenantID)
		notQueued(w)
		return
	}

	respond.OK(w, map[string]any{"status": "queued", "apps": tenant.Apps, "app_states": tenant.AppStates})
}

// afterTheWrite is the context of what has to follow a change that is written:
// a caller who hangs up does not end it, its own time limit does.
func afterTheWrite(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), store.HandOverLimit)
}

// markAppRequest writes the request of an install or uninstall on the record:
// the mark the console renders, and the number provisioning sends back with the
// outcome (store.BeginAppRequest). It returns the record as it is stored, and
// has answered the caller when ok is false.
func markAppRequest(w http.ResponseWriter, r *http.Request, org *store.LockedOrganization, tenantID, state string, ids ...string) (marked *store.Tenant, request int64, ok bool) {
	wait, endWait := personWait(r)
	defer endWait()
	marked, err := org.UpdateTenant(wait, tenantID, func(t *store.Tenant) error {
		request = t.BeginAppRequest(state, ids...)
		return nil
	})
	switch {
	case err == nil:
		return marked, request, true
	case waitedInVain(wait, err):
		stillChanging(w, tenantID, err)
	default:
		slog.Error("day-2: mark the request on the record", "tenant_id", tenantID, "state", state, "error", err)
		respond.Error(w, http.StatusInternalServerError, "failed to update organization")
	}
	return nil, 0, false
}

// carryAppRequest hands a marked request to provisioning and writes what became
// of the hand-over. Unless the bus took the event, nothing carries the request:
// it is taken back, also when the hand-over breaks off in the middle (a panic
// runs the deferred write), so the retry is not answered "already_installed".
// When this process ends in between, the request ends by itself.
func (h *Handler) carryAppRequest(r *http.Request, org *store.LockedOrganization, tenantID string, request int64, newEvent func() (*events.Event, error), path string, payload map[string]any) error {
	became := (*store.Tenant).TakeBackAppRequest
	defer func() {
		ctx, cancel := afterTheWrite(r.Context())
		defer cancel()
		if _, err := org.UpdateTenant(ctx, tenantID, func(t *store.Tenant) error {
			became(t, request)
			return nil
		}); err != nil {
			slog.Error("day-2: write what became of the hand-over", "error", err, "tenant_id", tenantID, "app_request", request)
		}
	}()
	ctx, cancel := afterTheWrite(r.Context())
	defer cancel()
	if err := h.queueDayTwo(ctx, newEvent, path, r.Header.Get("Authorization"), tenantID, payload); err != nil {
		return err
	}
	became = (*store.Tenant).AppRequestTaken
	return nil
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
	if err := h.callProvisioning(ctx, path, authorization, payload); err != nil {
		slog.Error("day-2: the provisioning HTTP fast path failed; the event carries the change", "error", err, "tenant_id", tenantID, "event", evt.Type)
	}
	return nil
}

// notQueued answers a day-2 change that queueDayTwo could not queue.
func notQueued(w http.ResponseWriter) {
	w.Header().Set("Retry-After", "5")
	respond.Error(w, http.StatusServiceUnavailable, "the change is not queued: the event bus did not take it; nothing changed, try again")
}

// UninstallPreview handles GET /tenant/orgs/{id}/apps/{slug}/uninstall-preview.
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
	tenant, err := h.Store.GetTenant(r.Context(), tenantID)
	if err != nil || tenant == nil {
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
const planUnknownMessage = "The plan of this organization is not a plan of the offer; an owner or admin of the organization sets a plan of the offer with PUT /api/organizations/{id}."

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
