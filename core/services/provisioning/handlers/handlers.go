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

	"github.com/openova-io/openova/core/services/provisioning/gitguard"
	ghclient "github.com/openova-io/openova/core/services/provisioning/github"
	"github.com/openova-io/openova/core/services/provisioning/gitops"
	"github.com/openova-io/openova/core/services/provisioning/store"
	"github.com/openova-io/openova/core/services/shared/events"
	"github.com/openova-io/openova/core/services/shared/respond"
)

// Handler holds dependencies for provisioning HTTP handlers.
type Handler struct {
	Store *store.Store
	// Producer is the canonical event-bus surface. In production this
	// is an events.MultiPublisher wired to NATS only.
	Producer     events.BrokerPublisher
	Generator    *gitops.ManifestGenerator
	GitHubClient *ghclient.Client
	CatalogURL   string // internal URL to catalog service

	// GitBasePath + SovereignFQDN are read at startup from env and used
	// to re-validate every commit before it lands (issue #944 cross-
	// cluster pollution guard, defence in depth on top of the startup
	// validation in main.go). Empty SovereignFQDN means Catalyst-Zero
	// (contabo) — see ValidateGitBasePath in main.go.
	GitBasePath   string
	SovereignFQDN string

	// GitBranch is the branch name commits target. Defaults to "main"
	// (matching both upstream github.com defaults and bp-gitea's seeded
	// repo on Sovereigns). Operator-overridable via GITHUB_BRANCH env.
	GitBranch string

	// TenantParentDomain is the org-pool parent zone the provisioning
	// service stamps onto Organization.spec.tenantPublic when a tenant's
	// product becomes Ready. Sourced from TENANT_PARENT_DOMAIN env on
	// the Sovereign's provisioning Deployment (e.g. "omani.homes"). Empty
	// disables the patch entirely — legacy tenants without an Organization
	// CR keep working through the Sovereign-wide tenant-wildcard route.
	// See handlers/tenant_public_patch.go for the patch path. Per
	// docs/INVIOLABLE-PRINCIPLES.md #4 this knob flows through env, never
	// hardcoded — every Sovereign picks its own pool zone.
	TenantParentDomain string

	// AppsParentDomain is the EFFECTIVE org-pool parent zone the per-Org
	// apps-HTTPRoute generator renders product hosts under (e.g.
	// openclaw.<slug>.<this>). Unlike TenantParentDomain (empty = "feature
	// disabled" for the day-2 patch), this is the RESOLVED value the apps
	// generator actually uses — gitops.ResolveParentDomain(TENANT_PARENT_DOMAIN),
	// which falls back to omani.homes when the env is unset. main.go resolves
	// it ONCE and hands the SAME value to both the generator and this Handler,
	// so the per-Org DNS-writer pool (Org.spec.tenantPublic.parentDomain) the
	// createOrganizationCR handler stamps can never diverge from the pool the
	// apps render under — the #4421 fix. Without it, a Sovereign with no
	// TENANT_PARENT_DOMAIN minted apps on the omani.homes default but wrote the
	// per-Org A-record under the customer's funnel pick (or none), so the app
	// host fell through to a stale apex `*.omani.homes` wildcard → dead IP.
	AppsParentDomain string

	// PoolDomains is the served org-pool TLD set (#4999) — env
	// TENANT_POOL_DOMAINS, the pool domains given to this Sovereign; empty serves
	// none but AppsParentDomain (SOV-330, see pool_domains.go). resolveOrgParentDomain honors a customer's
	// funnel pick only when it is in this set (else it falls back to
	// AppsParentDomain), so a 2nd Org can provision under a DIFFERENT served TLD.
	// The apps generator follows the SAME resolved zone (applyTenantChangePerOrg
	// scoped clone), keeping console==apps under the honored TLD.
	PoolDomains []string

	// PerOrgGitops enables the Sovereign per-Org commit target (#4384). When
	// true, the day-2 cart install commits the customer's purchased
	// Applications into the per-Org `<slug>/catalyst-tenant` repo's
	// `vcluster/apps/` tree (the one the org-controller bootstrapped + wired a
	// Flux Kustomization for) instead of the globally-configured catalog repo
	// (GITHUB_OWNER/GITHUB_REPO = openova/openova on a Sovereign). The global
	// repo is the WRONG target for per-Org apps on a Sovereign and 404'd on the
	// empty-SHA tree path. Sourced from TENANT_GITOPS_PER_ORG env; defaults ON
	// when SOVEREIGN_FQDN is set (the same signal that flips the chart's git
	// coordinates to the local Gitea). Off (legacy contabo per-tenant overlay
	// path) when empty.
	PerOrgGitops bool

	// PerOrgRepoName is the per-Org Gitea repo the org-controller bootstraps
	// and the funnel cart install targets when PerOrgGitops is true. Matches
	// the org-controller's `catalyst-tenant` constant (organization_controller.go).
	// Operator-overridable via TENANT_GITOPS_REPO env; defaults "catalyst-tenant".
	PerOrgRepoName string

	// PerOrgBranch is the branch the per-Org `<slug>/catalyst-tenant` repo
	// commits land on. CRITICAL: this is NOT the global GitBranch — on a
	// Sovereign GitBranch is `org-tenants` (the cutover-mirror-protected branch
	// of the global openova/openova catalog repo), but the per-Org repo the
	// org-controller bootstrapped tracks branch `main` (per_org_flux.go's
	// GitRepository ref.branch + the org-controller's own PutFile branch). A
	// commit to the wrong branch would land on a ref no Flux GitRepository
	// watches. Operator-overridable via TENANT_GITOPS_BRANCH env; defaults "main".
	PerOrgBranch string

	// day2Cancels tracks in-flight day-2 job wait contexts so tenant.deleted
	// can preempt them (issue #99). Zero value is ready to use.
	day2Cancels day2CancelRegistry

	// pendingInstalls holds day-2 cart installs whose step-0 commit could not
	// land yet because the per-Org Gitea org/repo did not exist after the
	// in-line retry budget (#4404). StartPendingInstallReconciler drains them
	// once the org-controller finishes creating the repo, so a slow per-Org
	// create never drops the purchased app. Zero value is ready to use.
	pendingInstalls pendingInstallRegistry

	// perOrgCommits serialises this process's commits to a single per-Org
	// gitops branch so the funnel's own N concurrent cart-app installs cannot
	// contend for one branch head (#5387). Zero value is ready to use.
	perOrgCommits perOrgCommitGate

	// k8sDo, when set, answers every in-cluster API request in place of the
	// apiserver. Tests only: nil in production, where k8sRequest dials the
	// apiserver with the Pod's service-account token.
	k8sDo func(method, path string, body []byte) ([]byte, error)
}

// VerifyCommitTargetSafe re-runs the issue #944 cross-cluster pollution
// guard before every git commit. Callers MUST invoke it as the first
// statement of any code path that reaches GitHubClient.CommitFiles* —
// even though startup already validated, a runtime mutation (env-var
// flip via kubectl exec, ConfigMap update without Pod restart, or a
// mis-resolved manifest path computed from rec.OTECHFQDN that doesn't
// share the prefix) could still slip a foreign-cluster path past the
// startup check.
//
// The function is intentionally a thin wrapper around the package-level
// validator (sub-package gitguard) so the policy lives in exactly one
// place.
func (h *Handler) VerifyCommitTargetSafe(targetPath string) error {
	if err := gitguard.ValidateBasePath(h.GitBasePath, h.SovereignFQDN); err != nil {
		return fmt.Errorf("base path: %w", err)
	}
	if targetPath == "" {
		return nil
	}
	clean := strings.TrimSuffix(targetPath, "/")
	if strings.HasPrefix(clean, "/") || strings.Contains(clean, "..") {
		return fmt.Errorf("commit target path must be repo-relative without traversal, got %q", targetPath)
	}
	base := strings.TrimSuffix(h.GitBasePath, "/")
	if base != "" && !strings.HasPrefix(clean, base+"/") && clean != base {
		return fmt.Errorf("commit target path %q escapes configured GIT_BASE_PATH %q (issue #944 cross-cluster pollution guard)", targetPath, h.GitBasePath)
	}
	return nil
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

	// HTTP /provisioning/start (admin manual trigger) doesn't carry
	// app_configs — the customer-chosen configSchema values lookup is
	// scoped to the marketplace order.placed path only. Passing nil
	// here keeps generator defaults; if an admin wants to override they
	// can extend startRequest to carry the map.
	provision, err := h.startProvisioning(r.Context(), req.TenantID, req.OrderID, req.PlanID, req.Apps, req.Subdomain, nil)
	if err != nil {
		respond.Error(w, http.StatusInternalServerError, "failed to start provisioning")
		return
	}

	respond.JSON(w, http.StatusCreated, provision)
}

// ApplyAppInstall is the HTTP equivalent of the tenant.app_install_requested
// event. The tenant service calls this directly after persisting tenant.Apps,
// which keeps day-2 working when RedPanda is offline. Returns 202 and runs
// the apply/wait flow in a goroutine so the tenant service isn't blocked.
// The async worker drives the shared Job lifecycle so the Jobs page renders
// the same shape regardless of which transport (HTTP / event-bus) was used.
func (h *Handler) ApplyAppInstall(w http.ResponseWriter, r *http.Request) {
	var data appChangeData
	if err := json.NewDecoder(r.Body).Decode(&data); err != nil {
		respond.Error(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	if data.TenantID == "" || data.TenantSlug == "" {
		respond.Error(w, http.StatusBadRequest, "tenant_id and tenant_slug are required")
		return
	}
	// #4404 — runInstallJob now retries the step-0 commit while the per-Org
	// Gitea repo is still being created (the funnel cart races the
	// organization-controller), so a transient race no longer drops the
	// purchased app. A logged error here is therefore a genuine, exhausted
	// failure, not the race. context.Background() (no deadline) lets the
	// retry loop run to completion in the detached goroutine.
	go func() {
		if err := h.runInstallJob(context.Background(), data); err != nil {
			slog.Error("day-2 install (http)", "tenant", data.TenantSlug, "error", err)
		}
	}()
	respond.JSON(w, http.StatusAccepted, map[string]string{"status": "accepted"})
}

// ApplyAppUninstall is the HTTP twin of ApplyAppInstall for uninstall.
func (h *Handler) ApplyAppUninstall(w http.ResponseWriter, r *http.Request) {
	var data appChangeData
	if err := json.NewDecoder(r.Body).Decode(&data); err != nil {
		respond.Error(w, http.StatusBadRequest, "invalid JSON body")
		return
	}
	if data.TenantID == "" || data.TenantSlug == "" {
		respond.Error(w, http.StatusBadRequest, "tenant_id and tenant_slug are required")
		return
	}
	go func() {
		if err := h.runUninstallJob(context.Background(), data); err != nil {
			slog.Error("day-2 uninstall (http)", "tenant", data.TenantSlug, "error", err)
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
// The unresolvable value is then handed to GeneratePerOrgAppsTree as a slug,
// GetAppSpec returns a bare AppSpec{}, and the generator emits a Deployment
// with a null `image` and `containerPort: 0`. That manifest is INVALID to the
// apiserver, and per the #4389 note in gitops/helmrelease_apps.go a rejected
// manifest fails the whole `vcluster/apps` Kustomization — so the blast radius
// is not one app, it is that app plus every co-installed app in the same apply.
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
			if _, known := gitops.LookupAppSpec(id); !known {
				unknown = append(unknown, id)
			}
		}
		if len(unknown) > 0 {
			slog.Error("resolveAppSlugs: catalog unreachable AND these ids match no known app spec — "+
				"they will render as Deployments with a null image and containerPort 0, which the "+
				"apiserver rejects and which fails the WHOLE per-Org apply (#5910, UAT row 95). "+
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
		if _, known := gitops.LookupAppSpec(id); !known {
			unresolved = append(unresolved, id)
		}
	}
	if len(unresolved) > 0 {
		slog.Error("resolveAppSlugs: id resolved to neither a catalog app NOR a known app spec — "+
			"the purchase will render as an unappliable husk (null image, containerPort 0) and take "+
			"the rest of the per-Org apply down with it (#5910, UAT row 95). Cart count is unaffected, "+
			"so no count-based check will catch this.",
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
// (organization_create.go) and which the EPIC designates the single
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
// resolved, or is genuinely absent → "s" is then a real answer); reachable=false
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
	// Catalog answered. A matching plan is authoritative; a genuine miss
	// (unknown/empty planID) is a real "s" answer (reachable=true).
	for _, p := range plans {
		if p.ID == planID {
			return p.Slug, true
		}
	}
	return "s", true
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

// waitForVclusterDNSOrKick polls the host NS for the synced kube-dns service
// that vcluster's syncer creates (named kube-dns-x-kube-system-x-vcluster).
// If it doesn't appear within 60s, delete vcluster-0 to force the syncer to
// re-initialize, then poll for another 60s. Returns nil on success, error if
// DNS is still missing after the kick. Issue #103.
//
// Why this matters: without kube-dns synced, pods inside the vcluster stay
// Pending with "waiting for DNS service IP" — every app install that follows
// times out at 10 min. In today's harness run tenant e2e90689b hit this on
// provisioning and only recovered when an operator manually restarted
// vcluster-0. Folding that workaround into the provisioning flow removes the
// operator-in-the-loop requirement.
func (h *Handler) waitForVclusterDNSOrKick(ctx context.Context, hostNS string) error {
	dnsSvc := "/api/v1/namespaces/" + hostNS + "/services/kube-dns-x-kube-system-x-vcluster"
	poll := func(timeout time.Duration) bool {
		deadline := time.Now().Add(timeout)
		for time.Now().Before(deadline) {
			if _, err := h.k8sGet(dnsSvc); err == nil {
				return true
			}
			select {
			case <-ctx.Done():
				return false
			case <-time.After(5 * time.Second):
			}
		}
		return false
	}

	if poll(60 * time.Second) {
		slog.Info("vcluster dns synced", "ns", hostNS)
		return nil
	}

	slog.Warn("vcluster dns not synced after 60s — kicking vcluster-0", "ns", hostNS)
	// Delete vcluster-0 via the DELETE pod endpoint; the StatefulSet will
	// recreate it and the fresh syncer usually publishes kube-dns within ~12s.
	if err := h.k8sDelete("/api/v1/namespaces/" + hostNS + "/pods/vcluster-0"); err != nil {
		slog.Warn("vcluster dns kick: delete vcluster-0 failed — may still recover",
			"ns", hostNS, "error", err)
	}

	if poll(90 * time.Second) {
		slog.Info("vcluster dns synced after kick", "ns", hostNS)
		return nil
	}
	return fmt.Errorf("kube-dns service still missing in %s after vcluster-0 restart", hostNS)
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

// waitForVclusterApp waits until an app pod for the given app slug is
// Running+Ready in the host namespace.
//
// Every Organization's apps run inside its vCluster (#4292), and the vCluster
// syncer surfaces each pod on the host ns as
// `<pod>-x-<inner-ns>-x-<vcluster-name>` — inner ns is the Org slug (#4290),
// vcluster release is "vcluster". That synced shape is the shape of every
// Organization app pod on the host except the per-Organization platform
// stack, which installs on the host (orgAppPodMatches, below, takes both).
//
// appPodNameMatches is that matcher: it accepts a pod only when it IS a
// synced pod AND the INNER name (the name the pod has inside the vcluster)
// carries the app slug. A native, un-synced pod is never an Organization app
// pod — it can only be host-side infra (coredns, the vcluster control plane)
// or a stray — so it never satisfies a wait. Extracted as a pure function so
// the shape rule is unit-testable without a live kube-API.
//
// UAT row 86: this used to hardcode the inner namespace as `apps`
// (`-x-apps-x-vcluster`). Since #4290 the inner namespace is the ORG SLUG, so
// the literal matched nothing on any real cluster — measured on hw292-a, zero
// pods cluster-wide carried it while `mysql-...-x-uatco-x-vcluster` was 1/1
// Running. Every dependency and app wait therefore ran its full 10-minute
// budget and failed the provision for an Org that was already healthy.
//
// Delegating to vclusterInnerPodName (backing_services.go) is the point: that
// helper already handles an arbitrary inner namespace and was written when
// #5451 caught this exact defect in the sibling code path. There must be one
// definition of "is this a synced pod", not two.
func appPodNameMatches(podName, appSlug string) bool {
	inner, synced := vclusterInnerPodName(podName)
	return synced && strings.HasPrefix(inner, appSlug+"-")
}

// vclusterManagedByLabel is the label the vCluster syncer stamps on every pod
// it writes into the host namespace (the label the Organization's
// platform-scope Policy and fence select on, core/controllers/organization/
// internal/gitops platform_scope.go and manifests.go).
const vclusterManagedByLabel = "vcluster.loft.sh/managed-by"

// orgAppPodMatches is the matcher the install wait uses for an Organization
// app pod in the host namespace (the uninstall wait uses orgAppPodPresent,
// which takes every pod this one takes).
//
// An app of the per-Organization platform stack and the mail server (gitops.
// HelmReleaseAppInstallsOnHost: newapi, openclaw, agenity, stalwart-mail)
// installs on the host `<slug>` ns, so its pods are native. Such a pod matches when the
// syncer did not write it and it is the app's own workload
// (hostAppWorkloadPod). The label decides "not synced", not the name:
// a synced pod whose name is longer than 63 characters is cut and hashed by
// the syncer (`openclaw-bp-openclaw-controller-6cb87f5f8c-r577l-x-g-dbc85157d1`,
// hw307 2026-11-22) and so carries no `-x-vcluster` tail, but it still
// carries the label. Before this, the wait for openclaw matched only the
// synced shape: it could match neither the cut synced name nor a host pod,
// and so ran its full 10 minutes whatever the pod did.
//
// Every other app runs inside the vCluster and matches appPodNameMatches.
func orgAppPodMatches(podName string, labels map[string]string, appSlug string) bool {
	if !gitops.HelmReleaseAppInstallsOnHost(appSlug) {
		return appPodNameMatches(podName, appSlug)
	}
	if labels[vclusterManagedByLabel] != "" {
		return false
	}
	if _, synced := vclusterInnerPodName(podName); synced {
		return false
	}
	return hostAppWorkloadPod(labels, appSlug)
}

// hostAppWorkloadPod reports whether a native host pod is the platform-stack
// app's own workload: it carries the chart's selector labels
// (app.kubernetes.io/name bp-<slug>, app.kubernetes.io/instance <slug>, the
// release name generateNewAPIHR / generateOpenClawHR / the agenity HR set),
// and it is none of the other pods the same release puts in the namespace.
// A name prefix is not enough: `newapi-bp-newapi-newapi-pg-1` (the chart's
// own CNPG instance, cnpg-cluster.yaml), `newapi-eswebhook-gate-*` (a
// pre-install hook Job) and the admin-promote CronJob pods all start with
// `newapi-`, and a Ready Postgres pod is no evidence that NewAPI is Ready.
// openclaw's per-user workspace pods (`openclaw-user-<uuid>`, component
// per-user-pod) and agenity's oidc-gate (name bp-oidc-gate) are excluded the
// same way.
func hostAppWorkloadPod(labels map[string]string, appSlug string) bool {
	release := appSlug
	if r, ok := hostAppRelease[appSlug]; ok {
		release = r
	}
	if labels["app.kubernetes.io/name"] != "bp-"+release || labels["app.kubernetes.io/instance"] != release {
		return false
	}
	if labels["cnpg.io/cluster"] != "" || labels["job-name"] != "" || labels["batch.kubernetes.io/job-name"] != "" {
		return false
	}
	return labels["app.kubernetes.io/component"] != "per-user-pod" && labels["catalyst.openova.io/component"] != "webmail"
}

// hostAppRelease is the release of a host-placed app whose HelmRelease does
// not name it after the slug: generateStalwartHR installs bp-stalwart-tenant
// as release stalwart-tenant (SEC-242 moved it to the host), so the
// StatefulSet pod carries name bp-stalwart-tenant and instance
// stalwart-tenant. Its webmail pod carries the same two labels and is not the
// mail server.
var hostAppRelease = map[string]string{"stalwart-mail": "stalwart-tenant"}

// podTruthCounts reports whether a pod podOwnerSlug gave to slug may count as
// that app being Ready in the pod-truth reconciler. A native host pod of the
// platform stack counts only when it is the app's own workload, so a Ready
// CNPG, hook or CronJob pod cannot re-green a failed "Deploying NewAPI" step.
// Every other pod is left to podOwnerSlug as before.
func podTruthCounts(podName string, labels map[string]string, slug string) bool {
	if !gitops.HelmReleaseAppInstallsOnHost(slug) || labels[vclusterManagedByLabel] != "" {
		return true
	}
	if _, synced := vclusterInnerPodName(podName); synced {
		return true
	}
	return hostAppWorkloadPod(labels, slug)
}

// orgAppPodPresent is the uninstall wait's matcher: the pod is still the app
// in EITHER placement. The install wait (orgAppPodMatches) must not take a
// synced platform-stack pod as evidence that the host install is Ready, but
// "gone" must not be reported while one is still there: an Organization
// created before the platform stack moved to the host keeps its synced
// openclaw / newapi / agenity pods until its HelmRelease is uninstalled, and
// rejecting them would report "gone" on the first poll (#4293 MINOR-4). On
// the host it takes only the app's own workload, so the CNPG pod that
// resource-policy keep leaves behind and openclaw's per-user pods do not hold
// the wait to its bound.
func orgAppPodPresent(podName string, labels map[string]string, appSlug string) bool {
	if !gitops.HelmReleaseAppInstallsOnHost(appSlug) {
		return appPodNameMatches(podName, appSlug)
	}
	if inner, synced := vclusterInnerPodName(podName); synced {
		return strings.HasPrefix(inner, appSlug+"-")
	}
	if labels[vclusterManagedByLabel] != "" {
		return strings.HasPrefix(podName, appSlug+"-")
	}
	return hostAppWorkloadPod(labels, appSlug)
}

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

// waitForCertificate polls cert-manager's Certificate resource until its Ready
// condition is True. Returns nil on ready, error on timeout — callers can
// decide whether a still-issuing cert is fatal.
func (h *Handler) waitForCertificate(ctx context.Context, namespace, name string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		body, err := h.k8sGet(fmt.Sprintf("/apis/cert-manager.io/v1/namespaces/%s/certificates/%s", namespace, name))
		if err == nil {
			var cert struct {
				Status struct {
					Conditions []struct {
						Type   string `json:"type"`
						Status string `json:"status"`
					} `json:"conditions"`
				} `json:"status"`
			}
			if jerr := json.Unmarshal(body, &cert); jerr == nil {
				for _, c := range cert.Status.Conditions {
					if c.Type == "Ready" && c.Status == "True" {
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
	return fmt.Errorf("certificate %s/%s not ready after %s", namespace, name, timeout)
}

// k8sGet makes a GET request to the in-cluster Kubernetes API.
func (h *Handler) k8sGet(path string) ([]byte, error) {
	return h.k8sRequest(http.MethodGet, path, nil)
}

// k8sDelete issues a DELETE against the in-cluster API. Used for tenant
// teardown to explicitly drop Flux Kustomization / HelmRelease CRs so their
// finalizers don't strand the namespace.
func (h *Handler) k8sDelete(path string) error {
	body, err := h.k8sRequest(http.MethodDelete, path, nil)
	if err != nil {
		// 404 on a delete is success (already gone).
		if strings.Contains(err.Error(), "status 404") {
			return nil
		}
		return err
	}
	_ = body
	return nil
}

// k8sPatchRemoveFinalizers strips all .metadata.finalizers from a CR so
// Kubernetes can garbage-collect it. Used as last-resort when a finalizer
// is blocking namespace deletion for longer than the timeout.
func (h *Handler) k8sPatchRemoveFinalizers(path string) error {
	patch := []byte(`{"metadata":{"finalizers":null}}`)
	_, err := h.k8sRequest(http.MethodPatch, path, patch)
	if err != nil && strings.Contains(err.Error(), "status 404") {
		return nil
	}
	return err
}

func (h *Handler) k8sRequest(method, path string, body []byte) ([]byte, error) {
	if h.k8sDo != nil {
		return h.k8sDo(method, path, body)
	}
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
	var bodyReader io.Reader
	if body != nil {
		bodyReader = strings.NewReader(string(body))
	}
	req, err := http.NewRequest(method, url, bodyReader)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+string(tokenBytes))
	if method == http.MethodPatch {
		req.Header.Set("Content-Type", "application/merge-patch+json")
	} else if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}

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
		return respBody, fmt.Errorf("k8s %s %s: status %d: %s", method, path, resp.StatusCode, string(respBody))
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
