package handlers

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/openova-io/openova/core/services/provisioning/store"
	"github.com/openova-io/openova/core/services/shared/events"
	"github.com/openova-io/openova/core/services/shared/respond"
)

// Handler holds dependencies for provisioning HTTP handlers.
type Handler struct {
	Store *store.Store
	// Producer is the canonical event-bus surface. In production this
	// is an events.MultiPublisher wired to NATS only.
	Producer   events.BrokerPublisher
	CatalogURL string // internal URL to catalog service

	// SovereignFQDN names the Sovereign in the order block sent to
	// catalyst-api (organization_api.go).
	SovereignFQDN string

	// AppsParentDomain is the org-pool parent zone of an Organization whose
	// funnel pick is empty or not served: TENANT_PARENT_DOMAIN, resolved by
	// ResolveParentDomain (omani.homes when the variable is unset). The
	// tenant.created consumer stamps it on the Organization, so the per-Org
	// DNS-writer pool and the Applications' hosts name one zone (#4421).
	AppsParentDomain string

	// PoolDomains is the served org-pool TLD set (#4999) — env
	// TENANT_POOL_DOMAINS, the pool domains given to this Sovereign; empty serves
	// none but AppsParentDomain (SOV-330, see pool_domains.go). resolveOrgParentDomain honors a customer's
	// funnel pick only when it is in this set (else it falls back to
	// AppsParentDomain), so a 2nd Org can provision under a DIFFERENT served TLD.
	PoolDomains []string

	// OrganizationAPI creates the Organization of a `tenant.created` and adds
	// the Applications of a day-2 install through catalyst-api
	// (organization_api.go). nil: nothing is created and the event is sent
	// again.
	OrganizationAPI *OrganizationAPI

	// Jobs keeps the day-2 Jobs (jobs.go). nil: Store.
	Jobs jobStore

	// TenantURL is the tenant service, which says who may change an
	// Organization (caller.go). Empty: DefaultTenantURL.
	TenantURL string

	// day2Cancels tracks in-flight day-2 job wait contexts so tenant.deleted
	// can preempt them (issue #99). Zero value is ready to use.
	day2Cancels day2CancelRegistry
}

// ResolveParentDomain is the org-pool parent zone of a Sovereign: the
// supplied TENANT_PARENT_DOMAIN value, trimmed, when non-empty, else
// "omani.homes". main.go resolves it once for the Handler (#4421).
func ResolveParentDomain(parentDomain string) string {
	if pd := strings.TrimSpace(parentDomain); pd != "" {
		return pd
	}
	return "omani.homes"
}

// startRequest is the JSON body for manually starting a provision.
type startRequest struct {
	TenantID  string   `json:"tenant_id"`
	OrderID   string   `json:"order_id"`
	PlanID    string   `json:"plan_id"`
	Apps      []string `json:"apps"`
	Subdomain string   `json:"subdomain"`
}

// GetStatus returns the provision status by ID.
func (h *Handler) GetStatus(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	p, err := h.Store.GetProvision(r.Context(), id)
	if err != nil {
		respond.Error(w, http.StatusInternalServerError, "failed to get provision")
		return
	}
	if p == nil {
		respond.Error(w, http.StatusNotFound, "provision not found")
		return
	}
	respond.OK(w, p)
}

// GetByTenant returns the provision status for a given tenant.
func (h *Handler) GetByTenant(w http.ResponseWriter, r *http.Request) {
	tenantID := r.PathValue("tenantId")
	p, err := h.Store.GetProvisionByTenant(r.Context(), tenantID)
	if err != nil {
		respond.Error(w, http.StatusInternalServerError, "failed to get provision")
		return
	}
	if p == nil {
		respond.Error(w, http.StatusNotFound, "provision not found for tenant")
		return
	}
	respond.OK(w, p)
}

// Start manually triggers provisioning (admin endpoint).
func (h *Handler) Start(w http.ResponseWriter, r *http.Request) {
	var req startRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		respond.Error(w, http.StatusBadRequest, "invalid JSON body")
		return
	}

	if req.TenantID == "" || req.OrderID == "" || req.PlanID == "" {
		respond.Error(w, http.StatusBadRequest, "tenant_id, order_id, and plan_id are required")
		return
	}

	provision, err := h.startProvisioning(r.Context(), req.TenantID, req.OrderID, req.PlanID, req.Apps, req.Subdomain)
	if err != nil {
		respond.Error(w, http.StatusInternalServerError, "failed to start provisioning")
		return
	}

	respond.JSON(w, http.StatusCreated, provision)
}

// ApplyAppInstall is the HTTP equivalent of the tenant.app_install_requested
// event. The tenant service calls this directly after persisting tenant.Apps,
// with the signed-in User's bearer token. Only an owner or admin of the
// Organization changes it, and its slug is the tenant service's, never the
// body's (callerOrganization, caller.go). Returns 202 and runs the change in
// a goroutine on the same Job as the event (keyed by idempotency_key), so a
// change catalyst-api answers transiently stays open for the event's
// redelivery (runDay2Job).
func (h *Handler) ApplyAppInstall(w http.ResponseWriter, r *http.Request) {
	h.applyAppChange(w, r, h.runInstallJob)
}

// ApplyAppUninstall is the HTTP twin of ApplyAppInstall for uninstall.
func (h *Handler) ApplyAppUninstall(w http.ResponseWriter, r *http.Request) {
	h.applyAppChange(w, r, h.runUninstallJob)
}

func (h *Handler) applyAppChange(w http.ResponseWriter, r *http.Request, run func(context.Context, appChangeData) error) {
	var data appChangeData
	if err := json.NewDecoder(r.Body).Decode(&data); err != nil {
		respond.Error(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	slug, refusal := h.callerOrganization(r, data.TenantID, data.TenantSlug)
	if refusal != nil {
		respond.Error(w, refusal.status, refusal.msg)
		return
	}
	if strings.TrimSpace(data.IdempotencyKey) == "" {
		respond.Error(w, http.StatusBadRequest, "idempotency_key is required")
		return
	}
	data.TenantSlug = slug
	go func() {
		if err := run(context.Background(), data); err != nil {
			slog.Warn("day-2 change (http): left to the event's redelivery", "tenant", data.TenantSlug, "app", data.AppSlug, "error", err)
		}
	}()
	respond.JSON(w, http.StatusAccepted, map[string]string{"status": "accepted"})
}

// List returns all provisions with pagination (admin endpoint).
func (h *Handler) List(w http.ResponseWriter, r *http.Request) {
	offsetStr := r.URL.Query().Get("offset")
	limitStr := r.URL.Query().Get("limit")

	offset := 0
	limit := 50

	if offsetStr != "" {
		if v, err := strconv.Atoi(offsetStr); err == nil && v >= 0 {
			offset = v
		}
	}
	if limitStr != "" {
		if v, err := strconv.Atoi(limitStr); err == nil && v > 0 && v <= 100 {
			limit = v
		}
	}

	provisions, err := h.Store.ListProvisions(r.Context(), offset, limit)
	if err != nil {
		respond.Error(w, http.StatusInternalServerError, "failed to list provisions")
		return
	}
	respond.OK(w, provisions)
}

// --- catalog resolution helpers ---

// catalogAppResp mirrors the /catalog/apps response shape we care about.
// DependencyIDs is the resolved canonical-ID view of Dependencies that the
// catalog service computes once per request (see #89). Keying provisioning
// logic by ID lets us drop the slug↔ID translation maps that used to live
// here and in computePurgeRetention — the two services now agree on a single
// identifier kind.
type catalogAppResp struct {
	ID            string   `json:"id"`
	Slug          string   `json:"slug"`
	Name          string   `json:"name"`
	Dependencies  []string `json:"dependencies"`   // slugs (admin-friendly)
	DependencyIDs []string `json:"dependency_ids"` // canonical UUIDs — preferred
}

// fetchCatalogApps is the single place we call GET /catalog/apps. Every
// translation helper (name lookup, slug lookup, dependency walk) derives
// from the same response so we don't fan out N requests on a single event.
// Returns (nil, false) on any non-success so callers can fall back cleanly
// without duplicating the error-handling boilerplate.
func (h *Handler) fetchCatalogApps(ctx context.Context) ([]catalogAppResp, bool) {
	if h.CatalogURL == "" {
		return nil, false
	}
	reqCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, h.CatalogURL+"/catalog/apps", nil)
	if err != nil {
		return nil, false
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		io.Copy(io.Discard, resp.Body)
		return nil, false
	}
	var apps []catalogAppResp
	if err := json.NewDecoder(resp.Body).Decode(&apps); err != nil {
		return nil, false
	}
	return apps, true
}

// resolveAppNames fetches app names from the catalog service, keyed by ID.
func (h *Handler) resolveAppNames(ctx context.Context) map[string]string {
	apps, ok := h.fetchCatalogApps(ctx)
	if !ok {
		return nil
	}
	m := make(map[string]string, len(apps))
	for _, a := range apps {
		m[a.ID] = a.Name
	}
	return m
}

// resolveAppSlugs resolves app UUIDs to slugs via the catalog.
//
// # The pass-through is load-bearing, and so is telling you when it fired (#5910)
//
// Callers may legitimately pass values that are ALREADY slugs, so an id absent
// from the catalog map is returned unchanged rather than dropped. That is
// correct and must stay.
//
// What was wrong is that the pass-through made two very different situations
// byte-identical downstream:
//
//   - a real slug the catalog simply did not enumerate — fine; and
//   - an id that resolves to NOTHING anywhere — a purchase that is about to
//     evaporate.
//
// Because the returned slice is always len(appIDs), the CART COUNT survives
// either way. That is why UAT row 95 showed `Apps (1)` at checkout, the
// Organization reported state=done, and no Application ever existed: every
// count-based check along the path was satisfied.
//
// The unresolvable value then names no product that installs as an
// Application (applicationOfProduct), so nothing is installed for it.
//
// This does not change the resolution behaviour (dropping the app would trade a
// silent failure for a different silent failure, and guessing a slug would be
// worse). It makes the unresolvable case OBSERVABLE, which is the one thing
// nothing downstream can do — by the time the value leaves this function the
// evidence that it never resolved is gone. Same shape and same reasoning as
// resolvePlanSlug's "verify the Org is not being silently downgraded" warning
// a few lines below.
func (h *Handler) resolveAppSlugs(ctx context.Context, appIDs []string) []string {
	apps, ok := h.fetchCatalogApps(ctx)
	if !ok {
		// Wholesale pass-through. If any of these are UUIDs rather than slugs,
		// every one of them is about to render as an unappliable husk.
		unknown := make([]string, 0, len(appIDs))
		for _, id := range appIDs {
			if _, known := applicationOfProduct[id]; !known {
				unknown = append(unknown, id)
			}
		}
		if len(unknown) > 0 {
			slog.Error("resolveAppSlugs: catalog unreachable AND these ids name no product that installs "+
				"as an Application — nothing is installed for them (#5910, UAT row 95). "+
				"The cart count still matches, so nothing downstream will report this.",
				"unresolved", unknown, "total", len(appIDs))
		}
		return appIDs
	}
	idToSlug := make(map[string]string, len(apps))
	for _, a := range apps {
		idToSlug[a.ID] = a.Slug
	}
	slugs := make([]string, len(appIDs))
	unresolved := make([]string, 0)
	for i, id := range appIDs {
		if slug, ok := idToSlug[id]; ok {
			slugs[i] = slug
			continue
		}
		// Not a catalog id. Legitimate ONLY if it is already a known app slug.
		slugs[i] = id // fallback to ID — see the doc comment
		if _, known := applicationOfProduct[id]; !known {
			unresolved = append(unresolved, id)
		}
	}
	if len(unresolved) > 0 {
		slog.Error("resolveAppSlugs: id resolved to neither a catalog app NOR a product that installs "+
			"as an Application — nothing is installed for it (#5910, UAT row 95). Cart count is "+
			"unaffected, so no count-based check will catch this.",
			"unresolved", unresolved, "total", len(appIDs), "catalog_apps", len(apps))
	}
	return slugs
}

// resolveAppDependencies returns the catalog-defined dependency slugs for the
// given app slugs. These are installed alongside the user-selected apps
// (e.g. WordPress → mysql). The existing NeedsDB mechanism in gitops still
// handles DB creation; this surface is here so the UI can show what's being
// installed and future non-DB deps can use the same path.
//
// #89: uses the shared fetchCatalogApps helper instead of re-implementing
// the request + decode. Output keyed by slug because the caller
// (startProvisioning) names provisioning steps by slug.
func (h *Handler) resolveAppDependencies(ctx context.Context, appSlugs []string) map[string][]string {
	deps := make(map[string][]string, len(appSlugs))
	apps, ok := h.fetchCatalogApps(ctx)
	if !ok {
		return deps
	}
	bySlug := make(map[string][]string, len(apps))
	for _, a := range apps {
		bySlug[a.Slug] = a.Dependencies
	}
	for _, slug := range appSlugs {
		if d := bySlug[slug]; len(d) > 0 {
			deps[slug] = d
		}
	}
	return deps
}

// knownPlanSlugs is the canonical set of plan slugs the platform recognizes,
// matching the QoS switch in gitops (qosResources: flexi vs the rest). The
// plan no longer selects a boundary — every Organization on every plan is
// vCluster-backed (#4292) — so this set feeds ONLY QoS/quota resolution. It is
// the single source of truth for "is this string already a slug?" so
// resolvePlanSlug can short-circuit the catalog UUID lookup when the caller
// (the marketplace funnel) already posts the slug directly.
var knownPlanSlugs = map[string]struct{}{
	"s":     {},
	"m":     {},
	"l":     {},
	"xl":    {},
	"flexi": {},
	"free":  {},
}

// isKnownPlanSlug reports whether s is one of the canonical plan slugs
// (case-insensitive, whitespace-trimmed) and, if so, returns its normalized
// (lowercase) form.
func isKnownPlanSlug(s string) (string, bool) {
	norm := strings.ToLower(strings.TrimSpace(s))
	if norm == "" {
		return "", false
	}
	_, ok := knownPlanSlugs[norm]
	return norm, ok
}

// resolvePlanSlug resolves the caller's plan identifier to a canonical plan
// slug (s|m|l|xl|flexi). It accepts BOTH forms the two provisioning doors post:
//
//   - the marketplace FUNNEL door posts the plan SLUG directly ("m"/"l"/"xl"/…);
//     that value is returned as-is (normalized) without a catalog round-trip.
//   - the BSS door posts a plan UUID, which is looked up against /catalog/plans.
//
// Before #4473 this function treated EVERY input as a UUID, so a funnel-posted
// slug matched no catalog row and silently fell through to the "s" default —
// every funnel Org provisioned at the S boundary regardless of the chosen plan
// (Pillar-1 billing/provisioning correctness fault, verified live on prov
// 91dc05917e44d1c1: plan_id:"m" → Org CR spec.planSlug:"s"). The slug fast-path
// closes that gap; the UUID lookup is preserved for the BSS door.
//
// When the input is neither a known slug nor a resolvable UUID, the historical
// "s" default is returned — but now LOGGED, so a silent S-downgrade is never
// invisible again.
func (h *Handler) resolvePlanSlug(ctx context.Context, planID string) string {
	// Fast-path: the funnel posts the slug directly. No catalog round-trip,
	// no dependency on /catalog/plans being reachable at creation time.
	if slug, ok := isKnownPlanSlug(planID); ok {
		return slug
	}

	if h.CatalogURL == "" {
		slog.Warn("resolvePlanSlug: no catalog URL and plan_id is not a known slug — defaulting to 's' (verify the Org is not being silently downgraded)",
			"plan_id", planID)
		return "s" // default
	}
	reqCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, h.CatalogURL+"/catalog/plans", nil)
	if err != nil {
		slog.Warn("resolvePlanSlug: catalog request build failed — defaulting to 's'", "plan_id", planID, "err", err)
		return "s"
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		slog.Warn("resolvePlanSlug: catalog unreachable — defaulting to 's'", "plan_id", planID, "err", err)
		return "s"
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		io.Copy(io.Discard, resp.Body)
		slog.Warn("resolvePlanSlug: catalog returned non-200 — defaulting to 's'", "plan_id", planID, "status", resp.StatusCode)
		return "s"
	}
	var plans []struct {
		ID   string `json:"id"`
		Slug string `json:"slug"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&plans); err != nil {
		slog.Warn("resolvePlanSlug: catalog decode failed — defaulting to 's'", "plan_id", planID, "err", err)
		return "s"
	}
	for _, p := range plans {
		if p.ID == planID {
			return p.Slug
		}
	}
	slog.Warn("resolvePlanSlug: plan_id matched neither a known slug nor a catalog plan UUID — defaulting to 's' (an Org may be silently downgraded to the S boundary)",
		"plan_id", planID)
	return "s"
}

// resolveTenantPlanSlug is the #4293 MAJOR-3 fail-safe resolver for the DAY-2
// path. The bug it closes: resolvePlanSlug silently returns "s" on ANY transient
// catalog failure (3s timeout, non-200, decode error, plan-not-found). On a
// day-2 install/uninstall for a paid (M+) Org, if the catalog is briefly
// unreachable at that instant, the day-2 manifests would be re-generated
// against the S plan's QoS class (qosResources) — a silent resource downgrade
// of a paying customer. (When this resolver was written the guessed "s" also
// moved the Org's apps out of its vcluster; the plan no longer selects a
// boundary, #4292, but the QoS downgrade is reason enough.) A transient blip
// must NEVER silently downgrade a paid Org.
//
// Fix: read the AUTHORITATIVE persisted plan slug off the Organization CR
// (`spec.planSlug`), which the funnel resolved ONCE at creation
// (the tenant.created consumer) and which the EPIC designates the single
// truth-source for the resource cap + QoS class. The CR read has no
// dependency on the live catalog service, so it is immune to the transient. We
// only fall back to the live catalog (resolvePlanSlug) when the CR genuinely
// carries no planSlug (legacy tenants created before Workstream B, or a tenant
// with no Organization CR) — and even then we surface ok=false so the caller can
// fail-closed (retry) rather than commit an S-cap quota/QoS downgrade off a
// guess. (The plan never selects a boundary: every Organization is
// vCluster-backed, #4292.)
//
// Returns (slug, true) when the slug is authoritative (from the CR, or a
// confirmed live catalog hit); (slug, false) when it could only be guessed
// (catalog unreachable AND no CR planSlug) — the caller MUST treat false as
// retryable for the day-2 manifest re-generation, never as a confirmed S cap.
func (h *Handler) resolveTenantPlanSlug(ctx context.Context, tenantSlug, planID string) (string, bool) {
	// 1. Authoritative: the persisted Organization CR's spec.planSlug.
	if tenantSlug != "" {
		body, err := h.k8sGet("/apis/orgs.openova.io/v1/organizations/" + tenantSlug)
		if err == nil {
			var org struct {
				Spec struct {
					PlanSlug string `json:"planSlug"`
				} `json:"spec"`
			}
			if jerr := json.Unmarshal(body, &org); jerr == nil {
				if slug := strings.TrimSpace(org.Spec.PlanSlug); slug != "" {
					return slug, true
				}
			}
		}
		// A 404 (no Organization CR — legacy tenant-service flow) or any read
		// error falls through to the catalog lookup; it is not, by itself, a
		// reason to fail the day-2 change.
	}

	// 2. Fallback: live catalog. Distinguish a CONFIRMED hit from the
	// silent-"s" default so the caller can fail-closed on a transient. We
	// re-run the lookup but inspect whether the catalog was actually reachable
	// + the plan resolved, rather than trusting resolvePlanSlug's "s" sentinel.
	slug, reachable := h.lookupPlanSlug(ctx, planID)
	if reachable && slug == "" {
		return "s", true // the catalog holds no such plan: the historical default, authoritative
	}
	if reachable {
		return slug, true
	}
	// Catalog unreachable AND no CR planSlug: return the historical "s" default
	// but flag it non-authoritative so day-2 boundary decisions fail-closed.
	return "s", false
}

// lookupPlanSlug is the catalog HTTP plan-slug lookup that DISTINGUISHES a
// confirmed result from an unreachable-catalog transient. It returns
// (slug, reachable): reachable=true means the catalog answered (the plan
// resolved, or is genuinely absent → slug ""); reachable=false
// means the catalog could not be consulted (no URL / timeout / non-200 / decode
// error) so the "s" is a GUESS, not a confirmed downgrade. resolvePlanSlug keeps
// its original always-"s"-on-failure contract for the creation path (which is
// self-consistent because it resolves once); the day-2 path uses this richer
// signal via resolveTenantPlanSlug.
func (h *Handler) lookupPlanSlug(ctx context.Context, planID string) (slug string, reachable bool) {
	// #4473: the funnel posts the slug directly; a known slug is an
	// authoritative answer with no catalog dependency.
	if s, ok := isKnownPlanSlug(planID); ok {
		return s, true
	}
	if h.CatalogURL == "" {
		return "s", false
	}
	reqCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, h.CatalogURL+"/catalog/plans", nil)
	if err != nil {
		return "s", false
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "s", false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		io.Copy(io.Discard, resp.Body)
		return "s", false
	}
	var plans []struct {
		ID   string `json:"id"`
		Slug string `json:"slug"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&plans); err != nil {
		return "s", false
	}
	// Catalog answered. A matching plan is authoritative; a genuine miss is ""
	// with reachable=true: the catalog holds no such plan (CTL-205: the
	// tenant.created consumer sends it to catalyst-api as it is, which refuses it).
	for _, p := range plans {
		if p.ID == planID {
			return p.Slug, true
		}
	}
	return "", true
}

// appDisplayName returns a human-readable name for an app.
func appDisplayName(names map[string]string, id string) string {
	if names != nil {
		if n, ok := names[id]; ok {
			return n
		}
	}
	if len(id) > 8 {
		return fmt.Sprintf("app-%s", id[:8])
	}
	return id
}

// --- K8s API helpers for monitoring deployment status ---

// waitForDeployment polls the K8s API until the deployment has at least one
// ready replica or the timeout expires.
func (h *Handler) waitForDeployment(ctx context.Context, namespace, name string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		ready, err := h.checkDeploymentReady(namespace, name)
		if err == nil && ready {
			return nil
		}
		time.Sleep(10 * time.Second)
	}
	return fmt.Errorf("deployment %s/%s not ready after %s", namespace, name, timeout)
}

// waitForAnyPod waits until at least one pod is Running in the namespace.
func (h *Handler) waitForAnyPod(ctx context.Context, namespace string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		running, err := h.checkAnyPodRunning(namespace)
		if err == nil && running {
			return nil
		}
		time.Sleep(10 * time.Second)
	}
	return fmt.Errorf("no running pods in %s after %s", namespace, timeout)
}

// checkDeploymentReady uses the in-cluster K8s API to check deployment readiness.
func (h *Handler) checkDeploymentReady(namespace, name string) (bool, error) {
	body, err := h.k8sGet(fmt.Sprintf("/apis/apps/v1/namespaces/%s/deployments/%s", namespace, name))
	if err != nil {
		return false, err
	}
	var dep struct {
		Status struct {
			ReadyReplicas int `json:"readyReplicas"`
		} `json:"status"`
	}
	if err := json.Unmarshal(body, &dep); err != nil {
		return false, err
	}
	return dep.Status.ReadyReplicas > 0, nil
}

// checkAnyPodRunning checks if any pod in the namespace is Running.
func (h *Handler) checkAnyPodRunning(namespace string) (bool, error) {
	body, err := h.k8sGet(fmt.Sprintf("/api/v1/namespaces/%s/pods", namespace))
	if err != nil {
		return false, err
	}
	var podList struct {
		Items []struct {
			Status struct {
				Phase string `json:"phase"`
			} `json:"status"`
		} `json:"items"`
	}
	if err := json.Unmarshal(body, &podList); err != nil {
		return false, err
	}
	for _, pod := range podList.Items {
		if pod.Status.Phase == "Running" {
			return true, nil
		}
	}
	return false, nil
}

// waitForVclusterDNS waits for the synced kube-dns service that the
// vcluster's syncer creates (named kube-dns-x-kube-system-x-vcluster) in the
// host NS, for up to 150 seconds. Returns nil once it is there, an error when
// it is still missing. Issue #103.
//
// Why this matters: without kube-dns synced, pods inside the vcluster stay
// Pending with "waiting for DNS service IP" — every app install that follows
// times out at 10 min. CTL-205: this service writes no object of the cluster,
// so it no longer restarts vcluster-0 when the DNS is late; the vCluster is
// the organization-controller's.
func (h *Handler) waitForVclusterDNS(ctx context.Context, hostNS string) error {
	dnsSvc := "/api/v1/namespaces/" + hostNS + "/services/kube-dns-x-kube-system-x-vcluster"
	deadline := time.Now().Add(150 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := h.k8sGet(dnsSvc); err == nil {
			slog.Info("vcluster dns synced", "ns", hostNS)
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(5 * time.Second):
		}
	}
	return fmt.Errorf("kube-dns service still missing in %s after 150s", hostNS)
}

// waitForHelmRelease polls Flux's HelmRelease resource until its Ready condition
// is True or the timeout expires. Used to gate on vCluster being online.
func (h *Handler) waitForHelmRelease(ctx context.Context, namespace, name string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		body, err := h.k8sGet(fmt.Sprintf("/apis/helm.toolkit.fluxcd.io/v2/namespaces/%s/helmreleases/%s", namespace, name))
		if err == nil {
			var hr struct {
				Status struct {
					Conditions []struct {
						Type   string `json:"type"`
						Status string `json:"status"`
						Reason string `json:"reason"`
					} `json:"conditions"`
				} `json:"status"`
			}
			if jerr := json.Unmarshal(body, &hr); jerr == nil {
				for _, c := range hr.Status.Conditions {
					if c.Type == "Ready" && c.Status == "True" {
						slog.Info("helmrelease ready", "namespace", namespace, "name", name)
						return nil
					}
				}
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(10 * time.Second):
		}
	}
	return fmt.Errorf("helmrelease %s/%s not ready after %s", namespace, name, timeout)
}

// applicationOfProduct names the Application each catalogue product installs
// as: catalyst-api commits it (its chart is bp-<Application>) and Flux
// installs it as a HelmRelease on the Organization's host namespace. It is the
// table of catalyst-api's organization route (internal/orgintake,
// cartProducts). A product not in the table installs nothing.
var applicationOfProduct = map[string]string{
	"wordpress":     "wordpress-tenant",
	"stalwart-mail": "stalwart-tenant",
	"agenity":       "agenity",
}

// retiredProducts are the products whose Application is retiring (AIP-181:
// the model plane of the Sovereign replaces the per-Organization gateway and
// proxy shell). They stay KNOWN while an Organization still runs them: an
// uninstall is accepted and waits as before; an install, at sign-up or day 2,
// is refused with retiredSentence and nothing is written. It is the list of
// catalyst-api's intent.RetiringApplications.
var retiredProducts = map[string]string{
	"newapi":   "newapi",
	"openclaw": "openclaw",
}

// retiredSentence is the answer to an install of a retired product; the same
// sentence as catalyst-api's intent.RetiredSentence.
const retiredSentence = "this product is retired: the model plane of the Sovereign replaces it"

// applicationOf is the Application of a product that installs or is retiring.
func applicationOf(product string) (string, bool) {
	if app, ok := applicationOfProduct[product]; ok {
		return app, true
	}
	app, ok := retiredProducts[product]
	return app, ok
}

// orgAppPodMatches is the matcher the install and uninstall waits use for the
// pod of a product in the Organization's host namespace: a native pod (the
// vCluster syncer did not write it; the label decides, since the syncer cuts
// and hashes a name longer than 63 characters) that is the workload of the
// product's Application (applicationWorkloadPod). A product without an
// Application matches nothing.
func orgAppPodMatches(podName string, labels map[string]string, product string) bool {
	if labels[vclusterManagedByLabel] != "" {
		return false
	}
	if _, synced := vclusterInnerPodName(podName); synced {
		return false
	}
	return applicationWorkloadPod(labels, product)
}

// applicationWorkloadPod reports whether a pod is the workload of the
// product's Application: it carries the chart's selector labels,
// app.kubernetes.io/name bp-<Application> and app.kubernetes.io/instance the
// release, which the application controller names <Application>-<cluster
// token>, and it is none of the other pods the release puts in the namespace.
// The name label alone is not enough: the chart's own CNPG instance, a hook
// Job, a CronJob pod and Stalwart's webmail pod carry it too, and none of them
// is evidence that the product is Ready.
func applicationWorkloadPod(labels map[string]string, product string) bool {
	app, ok := applicationOf(product)
	if !ok {
		return false
	}
	if labels["app.kubernetes.io/name"] != "bp-"+app || !strings.HasPrefix(labels["app.kubernetes.io/instance"], app+"-") {
		return false
	}
	if labels["cnpg.io/cluster"] != "" || labels["job-name"] != "" || labels["batch.kubernetes.io/job-name"] != "" {
		return false
	}
	return labels["catalyst.openova.io/component"] != "webmail"
}

// vclusterManagedByLabel is the label the vCluster syncer stamps on every pod
// it writes into the host namespace (the label the Organization's
// platform-scope Policy and fence select on, core/controllers/organization/
// internal/gitops platform_scope.go and manifests.go).
const vclusterManagedByLabel = "vcluster.loft.sh/managed-by"

// waitForVclusterApp waits until the workload pod of the product's Application
// (orgAppPodMatches) is Running and Ready in the Organization's host
// namespace, or the timeout passes.
func (h *Handler) waitForVclusterApp(ctx context.Context, namespace, appSlug string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		body, err := h.k8sGet(fmt.Sprintf("/api/v1/namespaces/%s/pods", namespace))
		if err == nil {
			var podList struct {
				Items []struct {
					Metadata struct {
						Name   string            `json:"name"`
						Labels map[string]string `json:"labels"`
					} `json:"metadata"`
					Status struct {
						Phase      string `json:"phase"`
						Conditions []struct {
							Type   string `json:"type"`
							Status string `json:"status"`
						} `json:"conditions"`
					} `json:"status"`
				} `json:"items"`
			}
			if jerr := json.Unmarshal(body, &podList); jerr == nil {
				for _, pod := range podList.Items {
					name := pod.Metadata.Name
					if !orgAppPodMatches(name, pod.Metadata.Labels, appSlug) {
						continue
					}
					if pod.Status.Phase != "Running" {
						continue
					}
					for _, c := range pod.Status.Conditions {
						if c.Type == "Ready" && c.Status == "True" {
							slog.Info("vcluster app pod ready", "namespace", namespace, "pod", name)
							return nil
						}
					}
				}
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(10 * time.Second):
		}
	}
	return fmt.Errorf("app %s not ready in %s after %s", appSlug, namespace, timeout)
}

// k8sGet makes a GET request to the in-cluster Kubernetes API. It is the only
// request this service makes to that API: it reads and never writes (CTL-205).
// The Organization is created through catalyst-api (organization_api.go).
func (h *Handler) k8sGet(path string) ([]byte, error) {
	host := os.Getenv("KUBERNETES_SERVICE_HOST")
	port := os.Getenv("KUBERNETES_SERVICE_PORT")
	if host == "" || port == "" {
		return nil, fmt.Errorf("not running in cluster")
	}

	tokenBytes, err := os.ReadFile("/var/run/secrets/kubernetes.io/serviceaccount/token")
	if err != nil {
		return nil, fmt.Errorf("read SA token: %w", err)
	}

	url := fmt.Sprintf("https://%s:%s%s", host, port, path)
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+string(tokenBytes))

	client := &http.Client{
		Timeout: 30 * time.Second,
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{InsecureSkipVerify: true},
		},
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	respBody, _ := io.ReadAll(resp.Body)
	if resp.StatusCode >= 400 {
		return respBody, fmt.Errorf("k8s %s %s: status %d: %s", http.MethodGet, path, resp.StatusCode, string(respBody))
	}
	return respBody, nil
}

// vclusterKubeconfigWaitTimeout bounds the funnel's wait, after the vcluster
// HelmRelease is Ready, for the Organization's kubeconfig to be held in both
// Secrets its readers use. The vCluster writes the source when it starts and
// bp-reflector copies it into flux-system on the source's own watch event, so
// the expected wait is seconds; the bound only turns a broken producer into a
// failed step instead of a silent hang.
const (
	vclusterKubeconfigWaitTimeout = 5 * time.Minute
	vclusterKubeconfigPollEvery   = 5 * time.Second
)

// waitForVClusterKubeconfig waits until `tenant-<slug>-kubeconfig` holds the
// Organization's vCluster kubeconfig in `<slug>` (read by the per-Org
// application HelmReleases, whose kubeConfig.secretRef has no namespace) and
// in flux-system (read by the apps-sync Kustomization, issue #97).
//
// The funnel only READS the two Secrets. The Organization's boundary tree
// produces them in every region (core/controllers/organization/internal/
// gitops/region_local.go): the vCluster writes `<slug>/tenant-<slug>-kubeconfig`
// itself and bp-reflector auto-reflects it into flux-system. The funnel used
// to copy `vc-vcluster` into both names with a full-object PUT; that PUT would
// strip the source's reflection opt-in, after which the reflector deletes the
// flux-system copy. So the funnel writes neither, and each Secret has one
// writer.
func (h *Handler) waitForVClusterKubeconfig(ctx context.Context, tenantSlug string) error {
	return waitForKubeconfigHeld(ctx, h.k8sGet, tenantSlug, vclusterKubeconfigWaitTimeout, vclusterKubeconfigPollEvery)
}

// waitForKubeconfigHeld polls through get (GET only) until the kubeconfig
// Secret of slug holds a kubeconfig under the data key `config` (the key every
// reader names) in `<slug>` and in flux-system. A Secret that exists without
// that key is the boundary tree's metadata-only stub before the kubeconfig is
// written, and does not count.
func waitForKubeconfigHeld(ctx context.Context, get func(path string) ([]byte, error), slug string, timeout, every time.Duration) error {
	name := vclusterKubeconfigSecretName(slug)
	deadline := time.Now().Add(timeout)
	for {
		var missing []string
		for _, ns := range []string{slug, "flux-system"} {
			body, err := get(fmt.Sprintf("/api/v1/namespaces/%s/secrets/%s", ns, name))
			if err != nil || !secretHoldsKubeconfig(body) {
				missing = append(missing, ns)
			}
		}
		if len(missing) == 0 {
			slog.Info("vCluster kubeconfig present", "slug", slug, "secret", name)
			return nil
		}
		if !time.Now().Before(deadline) {
			return fmt.Errorf("secret %s holds no kubeconfig in namespace %s after %s",
				name, strings.Join(missing, ", "), timeout)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(every):
		}
	}
}

// secretHoldsKubeconfig reports whether a Secret's JSON carries a non-empty
// data key `config`.
func secretHoldsKubeconfig(body []byte) bool {
	var s struct {
		Data map[string]string `json:"data"`
	}
	return json.Unmarshal(body, &s) == nil && s.Data["config"] != ""
}
