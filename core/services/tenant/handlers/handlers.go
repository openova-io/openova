package handlers

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/openova-io/openova/core/services/shared/events"
	"github.com/openova-io/openova/core/services/shared/middleware"
	"github.com/openova-io/openova/core/services/shared/respond"
	"github.com/openova-io/openova/core/services/tenant/catalog"
	"github.com/openova-io/openova/core/services/tenant/store"
)

// tenantSlugRE mirrors the guard in services/provisioning/handlers/consumer.go
// so bad slugs are rejected at the tenant-service input boundary (CreateOrg)
// rather than only downstream in provisioning. Security-critical: the slug
// becomes a filesystem path component in clusters/.../tenants/<slug>/ so
// anything but [a-z0-9-] opens a path-traversal vector. Issue #105 (extended).
var tenantSlugRE = regexp.MustCompile(`^[a-z][a-z0-9-]{2,30}$`)

// reservedSlugs are the slugs no Organization may take: platform names,
// provider codes, retired zone codes, environment types, and every namespace
// of the bootstrap kit, and the groups and roles of the Sovereign's realm (the
// slug also names the Organization's group there). An Organization's slug names its namespace on the
// host cluster, so a slug equal to a platform namespace would take that
// namespace over. The words are those of the not.enum list of spec.slug in
// products/catalyst/chart/crds/organization.yaml without the words that name
// a cloud provider: the Organization kind refuses those on its own, and
// shared code names no provider. scripts/check-reserved-slugs.py keeps both
// lists in step with clusters/_template/bootstrap-kit/placement.yaml.
var reservedSlugs = func() map[string]bool {
	m := map[string]bool{}
	for _, s := range strings.Fields(`
		system flux crossplane catalyst gitea
		oci aws gcp azure contabo
		rtz dmz mgt mgmt prod stg uat dev poc
		monitoring ingress default edge platform org-services
		alloy ate-system axon catalyst-infra catalyst-system cert-manager chargeback cluster-autoscaler
		cnpg cnpg-system coraza crossplane-system dragonfly external-dns
		external-secrets-system falco flux-system grafana guacamole harbor
		keycloak kube-system kyverno loki machine-ops mimir model-gateway model-serving nats-system newapi notification
		oidc-gate openbao opentelemetry ops-records powerdns powerdns-admin reflector
		reloader seaweedfs shared-data sigstore-system sso-bridge
		tempo trivy-system valkey velero vllm vpa
		admin catalyst-admin catalyst-developer catalyst-operator catalyst-owner catalyst-viewer
		developer openova-users operator org-admin owner sovereign-admin sovereign-admins sovereign-ops
		sovereign-viewers viewer
	`) {
		m[s] = true
	}
	return m
}()

// planSlug is the form an Organization's plan field is stored in: the slug
// of a plan package of the committed offer, trimmed and lower-cased. A
// caller that sends the package sku ("plan.m") is stored as its slug ("m").
// The install's capacity check refuses a stored value that is not the slug
// of a plan of the offer (409 plan-unknown).
func planSlug(planID string) string {
	return strings.TrimPrefix(strings.ToLower(strings.TrimSpace(planID)), catalog.PlanPrefix)
}

// validTenantSlug returns true iff s is a safe tenant slug that is not
// reserved.
func validTenantSlug(s string) bool {
	return tenantSlugRE.MatchString(s) && !reservedSlugs[s]
}

// Handler holds dependencies for tenant HTTP handlers.
type Handler struct {
	Store *store.Store
	// Producer is the broker publisher used to emit tenant lifecycle
	// events (tenant.created, tenant.deleted, tenant.app_install_requested,
	// tenant.app_uninstall_requested). Type is the BrokerPublisher
	// interface so main.go can wire a MultiPublisher (NATS + Redpanda)
	// per ADR-0001 §6 — see core/services/shared/events/bridge.go for
	// why the legacy Redpanda-only Producer was insufficient on
	// Sovereigns (no Redpanda exists there).
	Producer events.BrokerPublisher
	// Catalog is optional; when unset the day-2 app install/uninstall
	// endpoints return 501. Provisioning-time creation does not need it
	// because the marketplace already validated capacity at checkout.
	Catalog *catalog.Client
	// Offer reads the committed commerce offer from billing: the plan
	// packages whose shape caps a day-2 install. An Organization's plan
	// field holds the slug of one of them (the sku without "plan.").
	Offer *catalog.Offer
	// ProvisioningURL is the internal base URL for provisioning-service
	// (e.g. http://provisioning.org-services.svc.cluster.local:8084). Tenant calls
	// it directly for day-2 install/uninstall so the pipeline works even
	// when the event bus is unavailable.
	ProvisioningURL string

	// AppsParentDomain is the Sovereign's EFFECTIVE org-pool apps zone
	// (env TENANT_PARENT_DOMAIN, e.g. "omani.homes") — the SAME value the
	// provisioning service + org-controller key off. #4821 Finding-2: when
	// non-empty it WINS over the funnel-selected `parent_domain`, so the
	// server-authoritative `console_host` this service returns (and the
	// `parent_domain` it persists + emits on `tenant.created`) matches the pool
	// the org-controller actually provisions the per-Org DNS / TLS / HTTPRoute
	// under. See resolveOrgParentDomain below + the identical #4421 apps-pool-wins
	// invariant on the provisioning door (core/services/provisioning/handlers/
	// organization_create.go::resolveOrgParentDomain, which the org-controller CR
	// then honours). Empty preserves the legacy behaviour: honour the funnel pick
	// verbatim (single-domain / degenerate Sovereigns with no apps pool wired).
	AppsParentDomain string

	// PoolDomains is the served org-pool TLD set (#4999) — env
	// TENANT_POOL_DOMAINS, the pool domains given to this Sovereign; empty serves
	// none but AppsParentDomain (SOV-330, see pool_domains.go). resolveOrgParentDomain honors a funnel pick
	// only when it is in this set, so a customer can provision a 2nd Org on a
	// DIFFERENT served TLD instead of being collapsed onto AppsParentDomain.
	PoolDomains []string

	// DayTwoLocks serializes day-2 install/uninstall on a given tenant so
	// concurrent callers see consistent tenant.Apps reads. Issue #110.
	// Callers MUST pre-populate via NewTenantLocks(); nil is not safe.
	DayTwoLocks *tenantLocks
}

// NewTenantLocks returns a fresh tenantLocks for Handler.DayTwoLocks.
// Exposed so main.go can wire it at construction.
func NewTenantLocks() *tenantLocks { return newTenantLocks() }

// requireMembership checks that the calling user is a member of the tenant
// and returns the role. Returns empty string and writes an error response if
// the user is not a member.
func (h *Handler) requireMembership(w http.ResponseWriter, r *http.Request, tenantID string) (string, bool) {
	userID := middleware.UserIDFromContext(r.Context())
	if userID == "" {
		respond.Error(w, http.StatusUnauthorized, "missing user identity")
		return "", false
	}
	role, err := h.Store.GetMemberRole(r.Context(), tenantID, userID)
	if err != nil {
		respond.Error(w, http.StatusInternalServerError, "failed to check membership")
		return "", false
	}
	if role == "" {
		respond.Error(w, http.StatusForbidden, "not a member of this organization")
		return "", false
	}
	return role, true
}

// requireOwnerOrAdmin checks that the calling user has owner or admin role in the tenant.
func (h *Handler) requireOwnerOrAdmin(w http.ResponseWriter, r *http.Request, tenantID string) (string, bool) {
	role, ok := h.requireMembership(w, r, tenantID)
	if !ok {
		return "", false
	}
	if role != "owner" && role != "admin" {
		respond.Error(w, http.StatusForbidden, "owner or admin role required")
		return "", false
	}
	return role, true
}

// requireOwner checks that the calling user has the owner role in the tenant.
func (h *Handler) requireOwner(w http.ResponseWriter, r *http.Request, tenantID string) bool {
	role, ok := h.requireMembership(w, r, tenantID)
	if !ok {
		return false
	}
	if role != "owner" {
		respond.Error(w, http.StatusForbidden, "owner role required")
		return false
	}
	return true
}

// requireSuperadmin checks that the request was made by a superadmin.
func requireSuperadmin(r *http.Request) bool {
	return middleware.RoleFromContext(r.Context()) == "superadmin"
}

// callProvisioning POSTs a JSON payload to the provisioning service with the
// caller's own Authorization: provisioning takes the Organization of a day-2
// change from that verified identity, never from the payload (its caller.go).
// Used by day-2 app install/uninstall next to the tenant.app_*_requested event.
// Returns nil on any 2xx; logs and returns an error otherwise. A 5s timeout
// keeps the tenant API responsive if provisioning is slow.
func (h *Handler) callProvisioning(ctx context.Context, path, authorization string, payload any) error {
	if h.ProvisioningURL == "" {
		return fmt.Errorf("provisioning URL not configured")
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("marshal payload: %w", err)
	}
	reqCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, h.ProvisioningURL+path, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("build request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	if authorization != "" {
		req.Header.Set("Authorization", authorization)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return fmt.Errorf("POST %s: %w", path, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		respBody, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("provisioning %s returned %d: %s", path, resp.StatusCode, string(respBody))
	}
	return nil
}

// ---------------------------------------------------------------------------
// Tenant CRUD
// ---------------------------------------------------------------------------

// statusPendingPayment is the state a DEFERRED-launch funnel Org sits in
// between CreateOrg (shell persisted) and billing settlement (which calls the
// internal launch endpoint). No provisioning triggers fire while a tenant is in
// this state, so a checkout that 400s / is abandoned never leaves a provisioned
// Org behind (#4956). The launch endpoint transitions it to "provisioning".
const statusPendingPayment = "pending_payment"

// createOrgRequest is the POST /tenant/orgs body. Named (rather than an
// anonymous struct inside CreateOrg) so the decode contract — in particular
// the #6971 commerce fields being optional — is unit-testable without a
// store. Decoded with encoding/json defaults (no DisallowUnknownFields), so
// a newer storefront talking to an older server is ignored, never 400'd.
type createOrgRequest struct {
	Slug     string `json:"slug"`
	Name     string `json:"name"`
	OrgType  string `json:"org_type"`
	Industry string `json:"industry"`
	// PlanID is the slug of the chosen plan package of the committed offer
	// (the package sku without "plan.", e.g. "m"). It is stored trimmed and
	// lower-cased; empty means no plan (no cap).
	PlanID string   `json:"plan_id"`
	Apps   []string `json:"apps"`
	// AddOns is the cart's ONE add-on list: BSS add-on SKUs
	// ("addon.backup") when the Add-ons step offered the package's optional
	// features (#6971). Kept verbatim on the store.Tenant record.
	AddOns []string `json:"addons"`
	// PackageSKU — #6971 item 8. The BSS package sku ("plan.m") the
	// storefront sends beside `plan_id` (the same plan's slug). Persisted
	// so the Organization CR minted on launch
	// carries spec.commerce.packageSKU. Tolerated empty (legacy deck, older
	// clients) — then no commerce block is minted.
	PackageSKU string `json:"package_sku"`
	// PriceSource + OrderID — order provenance. Normally EMPTY on this
	// request (the storefront creates the Org shell BEFORE checkout) and
	// supplied by billing's settlement launch body, which wins; accepted
	// here so a caller that already holds an order (a replay, a BSS-side
	// create) can stamp them at create time. Tolerated empty.
	PriceSource string `json:"price_source"`
	OrderID     string `json:"order_id"`
	// Overage (founder model 2026-10-10) — the mode the customer chose
	// ("capped" | "grow"), the grow ceiling and the monthly spend limit, like
	// package_sku: kept on the record, and replaced by the settled order's
	// values at launch. Billing validates them; tolerated empty.
	OverageMode     string              `json:"overage_mode"`
	GrowCeiling     *events.GrowCeiling `json:"grow_ceiling"`
	SpendLimitMonth string              `json:"spend_limit_month"`
	// PrepaidAmount — what the checkout collected for the package and its
	// BSS add-ons ("5.990"); like overage_mode, replaced by the settled
	// order's value at launch. Tolerated empty.
	PrepaidAmount string `json:"prepaid_amount"`
	// ParentDomain — the org-pool parent apex the customer chose at
	// the /addons step (e.g. "omani.works"). #4176/#4179: the per-Org
	// console lives at `console.<slug>.<parent_domain>`. On a Sovereign
	// whose marketplace runs on the Sovereign domain (omantel.biz) while
	// Orgs provision on a SEPARATE pool domain (omani.works), this is the
	// ONLY signal that carries the chosen pool apex — without it the
	// console_host is mis-derived to console.<slug>.omantel.biz, an
	// unreachable host that breaks EVERY org-create redirect. Tolerated
	// empty (legacy / single-domain Sovereigns fall back to the
	// Sovereign FQDN in deriveConsoleHost).
	ParentDomain string `json:"parent_domain"`
	// TBD-V18-D follow-up to PR #2038 — per-app configSchema
	// values, keyed by app SLUG. Each inner map is `ConfigField.Key`
	// → field-typed primitive (int / string / bool). Persisted on
	// `store.Tenant.AppConfigs`; round-trips on the `tenant.created`
	// event payload via the *store.Tenant embed (no separate
	// wrapper field needed). The downstream HelmRelease-values
	// binding is gated on TBD-V26 (#2040) Path A/B; this field
	// threads the SHAPE end-to-end so flipping the binding switch
	// works without a second upstream change. Tolerated empty.
	AppConfigs map[string]map[string]any `json:"app_configs"`
	// DeferLaunch (#4956) — when true, CreateOrg persists the Org shell
	// but does NOT fire the provisioning triggers (tenant.created →
	// Organization CR, funnel cart-install). The Org
	// stays `pending_payment` until billing settlement calls the internal
	// launch endpoint. The marketplace funnel sets this so a checkout that
	// 400s (bad/unseeded voucher, payment declined) can NEVER leave a
	// provisioned Org behind — the integrity gap from a live walk. All
	// other callers (BSS door, direct API) omit it and keep launching
	// immediately, so this change is inert for every non-funnel path.
	DeferLaunch bool `json:"defer_launch"`
}

// CreateOrg creates a new organization for the authenticated user.
func (h *Handler) CreateOrg(w http.ResponseWriter, r *http.Request) {
	userID := middleware.UserIDFromContext(r.Context())
	if userID == "" {
		respond.Error(w, http.StatusUnauthorized, "missing user identity")
		return
	}

	var body createOrgRequest
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		respond.Error(w, http.StatusBadRequest, "invalid JSON body")
		return
	}

	if body.Slug == "" || body.Name == "" {
		respond.Error(w, http.StatusBadRequest, "slug and name are required")
		return
	}
	// A reserved slug names a platform namespace (reservedSlugs).
	if reservedSlugs[body.Slug] {
		respond.Error(w, http.StatusUnprocessableEntity, "slug is reserved")
		return
	}
	// Slug becomes a DNS subdomain AND a filesystem path component in
	// clusters/.../tenants/<slug>/ — it MUST match a tight regex or we
	// open a path-traversal vector (slug="../etc/passwd" would have the
	// provisioning consumer write outside the tenants directory). Same
	// regex the provisioning-side guard in #105 enforces. Security fix
	// caught by dod-chaos scenario1_apiBoundaries test 1b.
	if !validTenantSlug(body.Slug) {
		respond.Error(w, http.StatusBadRequest,
			"slug must be 3-31 chars, lowercase alphanumeric with hyphens, starting with a letter (e.g. 'acme-co')")
		return
	}

	// Check slug uniqueness. The lock spans the check and the write, so of two
	// creations at once the second one sees the first one's Organization.
	release := h.DayTwoLocks.acquire("slug:" + body.Slug)
	defer release()
	unpaid, err := h.Store.GetTenantBySlug(r.Context(), body.Slug)
	if err != nil {
		respond.Error(w, http.StatusInternalServerError, "failed to check slug availability")
		return
	}
	if unpaid != nil && !freeForItsOwner(unpaid, userID, body.DeferLaunch) {
		respond.Error(w, http.StatusConflict, "slug is already taken")
		return
	}

	// #4176/#4179: normalize the chosen org-pool parent apex. Strip any
	// leading dot the marketplace TLD <select> may carry (".omani.works")
	// and lowercase so deriveConsoleHost composes a clean RFC-1123 host.
	funnelParentDomain := strings.ToLower(strings.TrimSpace(strings.TrimPrefix(body.ParentDomain, ".")))

	// #4999: HONOR the customer's funnel pick when the Sovereign serves that pool
	// zone; else fall back to the apps pool. resolveOrgParentDomain keeps the
	// returned/persisted/emitted console_host in lockstep with the zone the
	// org-controller provisions the per-Org DNS / TLS / HTTPRoute under AND the
	// zone the apps generator renders app hosts under (both now follow the pick),
	// so a 2nd Org on `omani.rest` gets console.<slug>.omani.rest — not the
	// dropped-to-primary omani.homes of the pre-#4999 #4421 band-aid.
	parentDomain := resolveOrgParentDomain(h.AppsParentDomain, h.PoolDomains, funnelParentDomain)
	if funnelParentDomain != "" && parentDomain != funnelParentDomain {
		// The pick was NOT served — we fell back to the apps pool. Log loud so an
		// operator notices the funnel is offering a pool the Sovereign doesn't
		// serve (fix the offer or add the zone to TENANT_POOL_DOMAINS).
		slog.Warn("CreateOrg: funnel-selected parent_domain is not a served pool zone — fell back to the Sovereign apps pool (#4999); offer must match TENANT_POOL_DOMAINS",
			"slug", body.Slug,
			"funnel_parent_domain", funnelParentDomain,
			"resolved_parent_domain", parentDomain)
	}

	// Owner email is derived from the caller's JWT claim and persisted on the
	// tenant so the DEFERRED-launch path (#4956) can emit tenant.created with a
	// non-empty owner_email once billing settles — the launch is triggered
	// server-to-server by billing, long after these request claims are gone.
	claims, _ := middleware.ClaimsFromContext(r.Context())
	ownerEmail, _ := claims["email"].(string)

	// #4956 — a deferred (funnel) Org is parked at `pending_payment`; the
	// provisioning triggers only fire once billing settlement calls the internal
	// launch endpoint. Every non-funnel caller keeps the immediate
	// "provisioning" status + inline launch below.
	initialStatus := "provisioning"
	if body.DeferLaunch {
		initialStatus = statusPendingPayment
	}

	tenant := &store.Tenant{
		Slug:         body.Slug,
		Name:         body.Name,
		OrgType:      body.OrgType,
		Industry:     body.Industry,
		OwnerID:      userID,
		OwnerEmail:   ownerEmail,
		PlanID:       planSlug(body.PlanID),
		Apps:         body.Apps,
		AddOns:       body.AddOns,
		AppConfigs:   body.AppConfigs,
		Subdomain:    body.Slug,
		ParentDomain: parentDomain,
		Status:       initialStatus,
		// #6971 item 8 — persisted now so the launch (inline, or deferred to
		// billing settlement) emits them on tenant.created and the Organization
		// CR carries spec.commerce. Empty on legacy callers → no block minted.
		PackageSKU:  strings.ToLower(strings.TrimSpace(body.PackageSKU)),
		PriceSource: strings.TrimSpace(body.PriceSource),
		OrderID:     strings.TrimSpace(body.OrderID),
		// Overage — normalised the same way the order's values are at launch.
		OverageMode:     events.NormaliseOverageMode(body.OverageMode),
		GrowCeiling:     nonZeroCeiling(body.GrowCeiling),
		SpendLimitMonth: strings.TrimSpace(body.SpendLimitMonth),
		PrepaidAmount:   strings.TrimSpace(body.PrepaidAmount),
	}

	if unpaid != nil {
		// The same Organization with what the customer asks for now. Its id stays:
		// a checkout that already names it still pays for it, and the launch then
		// takes the cart from the paid order.
		tenant.ID, tenant.CreatedAt = unpaid.ID, unpaid.CreatedAt
		tenant.AppConfigs = mergeAppConfigs(unpaid.AppConfigs, tenant.AppConfigs)
		replaced, err := h.Store.ReplaceUnpaidTenant(r.Context(), tenant)
		if err != nil {
			respond.Error(w, http.StatusInternalServerError, "failed to create organization")
			return
		}
		if !replaced {
			// Paid in the meantime: it is launched and its name is taken.
			respond.Error(w, http.StatusConflict, "slug is already taken")
			return
		}
	} else if err := h.Store.CreateTenant(r.Context(), tenant); err != nil {
		respond.Error(w, http.StatusInternalServerError, "failed to create organization")
		return
	}

	// Add the creator as owner member, once.
	role := ""
	if unpaid != nil {
		if role, err = h.Store.GetMemberRole(r.Context(), tenant.ID, userID); err != nil {
			respond.Error(w, http.StatusInternalServerError, "failed to check membership")
			return
		}
	}
	if role == "" {
		member := &store.Member{
			TenantID: tenant.ID,
			UserID:   userID,
			Role:     "owner",
			JoinedAt: time.Now().UTC(),
		}
		if err := h.Store.AddMember(r.Context(), member); err != nil {
			slog.Error("failed to add owner as member", "tenant_id", tenant.ID, "error", err)
			// Tenant was created; don't fail the response, but log the error.
		}
	}

	// #4956 — fire the provisioning triggers (tenant.created → Organization CR,
	// funnel cart-install) INLINE only when the caller did NOT
	// request a deferred launch. The marketplace funnel sets defer_launch=true
	// so nothing provisions until billing settlement calls the internal launch
	// endpoint; every non-funnel caller (BSS door, direct API) leaves it false
	// and launches immediately, exactly as before.
	if !body.DeferLaunch {
		h.launchTenant(r.Context(), tenant)
	} else {
		slog.Info("CreateOrg: deferred launch — Org parked at pending_payment until billing settles (#4956)",
			"tenant_id", tenant.ID, "slug", tenant.Slug, "apps", tenant.Apps)
	}

	// #4176/#4179: return the server-authoritative customer console host so
	// the marketplace redirects to `console.<slug>.<parent_domain>` (the
	// chosen pool apex) instead of re-deriving it from the marketplace host
	// (which on marketplace.omantel.biz yields the unreachable
	// console.<slug>.omantel.biz). We embed the full Tenant so every existing
	// client field is unchanged and add `console_host` as a sibling. When the
	// caller omitted parent_domain (single-domain Sovereign back-compat),
	// console_host is empty and the client keeps its host-splice fallback.
	respond.JSON(w, http.StatusCreated, tenantWithConsoleHost{
		Tenant:      tenant,
		ConsoleHost: deriveTenantConsoleHost(tenant),
	})
}

// freeForItsOwner reports whether the name of an existing Organization is free
// for this request: the same customer asks for it again at the storefront, and
// nobody has paid for the first one. That is the repeat after an answer that was
// lost, a second tab or a second device; each of them gets the one Organization.
// For everybody else, and once it is paid, the name is taken.
func freeForItsOwner(t *store.Tenant, userID string, deferLaunch bool) bool {
	return deferLaunch && t.OwnerID == userID && t.Status == statusPendingPayment
}

// mergeAppConfigs lays the settings of this request over the earlier ones. The
// earlier ones stay, because the cart that is paid may be the earlier one.
func mergeAppConfigs(was, now map[string]map[string]any) map[string]map[string]any {
	if len(was) == 0 {
		return now
	}
	merged := make(map[string]map[string]any, len(was)+len(now))
	for app, config := range was {
		merged[app] = config
	}
	for app, config := range now {
		merged[app] = config
	}
	return merged
}

// dispatchFunnelCartInstall renders the customer's selected cart apps into the
// per-Org gitops tree at signup time (#4360, Refs #4272 #4307 #4322 #4179).
//
// The marketplace funnel (CreateOrg) persists the chosen `Apps` on the Tenant
// and emits `tenant.created`, which mints ONLY the Organization CR — the
// org-controller then renders the boundary namespace + vCluster + network
// policies, but NOT the cart Applications. This helper closes that gap by
// dispatching the SAME day-2 install path InstallApp uses for each deployable
// cart app, so the provisioning service commits the Applications into the
// per-Org `vcluster/apps/` tree (the applyTenantChange → GenerateAllWithPassword
// path Flux reconciles into the Org boundary once it is up). It is the funnel
// analogue of the BSS door's Step-6 cart placement.
//
// Best-effort + non-fatal: a catalog miss, a non-deployable slug, or a publish
// failure is logged loud but never fails Org creation (the shell is already
// minted; the day-2 page can re-install). `sandbox`, the withdrawn product,
// is excluded (no Application template). When the Catalog client is unwired
// (capacity was validated at checkout, the consumer resolves slugs itself) the
// helper still dispatches the raw cart slugs so provisioning can render them.
func (h *Handler) dispatchFunnelCartInstall(ctx context.Context, t *store.Tenant) {
	if t == nil || len(t.Apps) == 0 {
		return
	}

	// Resolve the catalog so we can (a) filter to deployable apps and (b) map
	// slug↔ID. When the Catalog is unwired we cannot filter, so we fall back to
	// dispatching the raw cart entries (minus sandbox) and let the provisioning
	// consumer resolve + skip non-deployable slugs.
	var bySlug map[string]*catalog.App
	var byID map[string]*catalog.App
	if h.Catalog != nil {
		if apps, err := h.Catalog.ListApps(ctx); err == nil {
			bySlug = make(map[string]*catalog.App, len(apps))
			byID = make(map[string]*catalog.App, len(apps))
			for i := range apps {
				bySlug[apps[i].Slug] = &apps[i]
				byID[apps[i].ID] = &apps[i]
			}
		} else {
			slog.Warn("funnel cart-install: catalog list failed — dispatching raw cart slugs",
				"tenant_id", t.ID, "slug", t.Subdomain, "error", err)
		}
	}

	for _, entry := range t.Apps {
		// Cart entries may be catalog IDs or slugs depending on the marketplace
		// build. Normalize to (slug, id) via whichever index hits.
		slug, id := entry, ""
		if byID != nil {
			if a, ok := byID[entry]; ok {
				slug, id = a.Slug, a.ID
			} else if a, ok := bySlug[entry]; ok {
				slug, id = a.Slug, a.ID
			}
		}
		// The withdrawn Sandbox product (decision record 0023) has no provisioning
		// Deployment template — never push it through the app-install path.
		if slug == "sandbox" {
			continue
		}
		// Filter to deployable apps when the catalog is available. A catalog entry
		// that is listed-but-not-deployable (e.g. openclaw/stalwart-mail, which
		// need HelmRelease overlays the one-Deployment generator can't emit) is
		// skipped with a loud log rather than dispatched to fail downstream.
		if bySlug != nil {
			a, ok := bySlug[slug]
			if !ok {
				slog.Warn("funnel cart-install: cart app not in catalog — skipping",
					"tenant_id", t.ID, "slug", t.Subdomain, "app", slug)
				continue
			}
			if !a.Deployable {
				slog.Warn("funnel cart-install: cart app not deployable yet — skipping (day-2 page can retry once the template ships)",
					"tenant_id", t.ID, "slug", t.Subdomain, "app", slug)
				continue
			}
		}

		// Mirror InstallApp's dispatch shape exactly so the provisioning service
		// dedups + renders identically across the funnel and day-2 doors.
		idempotencyKey := t.ID + ":cart:" + slug
		payload := map[string]any{
			"tenant_id":       t.ID,
			"tenant_slug":     t.Subdomain,
			"plan_id":         t.PlanID,
			"app_slug":        slug,
			"app_id":          id,
			"idempotency_key": idempotencyKey,
			"deploy_ids":      []string{},
			"deploy_slugs":    []string{slug},
			"apps":            t.Apps,
			// #4999: carry the Org's chosen (already-resolved) pool zone so the
			// provisioning apps generator renders app hosts under the SAME zone as
			// the per-Org console (console==apps invariant under the honored TLD).
			"parent_domain": t.ParentDomain,
		}
		// The cart install has no signed-in caller to forward, so it travels by
		// the tenant.app_install_requested event alone (provisioning's HTTP
		// change routes take the Organization from the caller's identity).
		if evt, err := events.NewEvent("tenant.app_install_requested", "tenant-service", t.ID, payload); err == nil {
			pubCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			if pubErr := h.Producer.Publish(pubCtx, "org.tenant.events", evt); pubErr != nil {
				slog.Error("funnel cart-install: event publish failed",
					"tenant_id", t.ID, "app", slug, "error", pubErr)
			}
			cancel()
		}
		slog.Info("funnel cart-install: dispatched cart app",
			"tenant_id", t.ID, "slug", t.Subdomain, "app", slug)
	}
}

// launchTenant fires the provisioning triggers for a tenant: the
// `tenant.created` event (→ provisioning mints the Organization CR → the
// org-controller renders the boundary ns + vCluster + network policies) and the
// funnel cart-install (→ the customer's purchased Applications land in the
// per-Org gitops tree).
//
// #4956 — this is the SINGLE place the funnel Org is provisioned. On the
// immediate path (defer_launch=false) CreateOrg calls it inline; on the
// deferred path it is called by InternalLaunchTenant ONLY after billing
// settlement, so a checkout that 400s / is abandoned can never leave a
// provisioned Org behind. owner_email is read off the persisted tenant (not
// the request), so the deferred call — which runs server-to-server with no
// user context — still emits a complete tenant.created. Best-effort +
// non-blocking: broker outages log loud but never fail
// the caller (the Org shell already exists; the day-2 page / redelivery
// recover).
func (h *Handler) launchTenant(ctx context.Context, t *store.Tenant) {
	if t == nil {
		return
	}
	// #3687 (fold #3690/#3673): emit the ONE canonical
	// events.TenantCreatedPayload — the same struct the provisioning consumer
	// decodes into and the bootstrap-API funnel maps onto. Tier / BillingMode
	// stay empty here (the Organization-pool wizard default); the consumer
	// applies the canonical defaults (tier→"org", billing→"real").
	//
	// #4176/#4179: ParentDomain is carried through so the provisioning consumer
	// can create the per-Org `console.<slug>.<parent_domain>` record + HTTPRoute.
	//
	// #6971 item 8: the purchase rides along — package sku, the BSS add-on
	// SKUs (events.BSSAddonSKUs filters the catalog ids out of the cart's one
	// list), price provenance and the order id — so the provisioning consumer
	// stamps spec.commerce on the Organization CR. All read off the PERSISTED
	// store.Tenant record: on the deferred path billing's settlement body landed them via
	// SetCommerce before this runs. Legacy records carry none → `omitempty`
	// keeps the wire bytes identical to before.
	tenantCreatedPayload := events.NewTenantCreatedPayload(
		t.ID, t.Slug, t.Name, t.OwnerID, t.OwnerEmail,
		t.PlanID, "", "", t.ParentDomain).
		WithCommerce(events.TenantCommerce{
			PackageSKU:  t.PackageSKU,
			Addons:      t.AddOns,
			PriceSource: t.PriceSource,
			OrderID:     t.OrderID,
			// Overage (founder model 2026-10-10) — same rule: legacy records
			// carry none, so the wire bytes stay as before.
			OverageMode:     t.OverageMode,
			GrowCeiling:     t.GrowCeiling,
			SpendLimitMonth: t.SpendLimitMonth,
			PrepaidAmount:   t.PrepaidAmount,
		})
	if evt, err := events.NewEvent("tenant.created", "tenant-service", t.ID, tenantCreatedPayload); err == nil {
		pubCtx, pubCancel := context.WithTimeout(context.Background(), 3*time.Second)
		if pubErr := h.Producer.Publish(pubCtx, "org.tenant.events", evt); pubErr != nil {
			slog.Error("failed to publish tenant.created event", "tenant_id", t.ID, "error", pubErr)
		}
		pubCancel()
	}

	// Funnel cart-placement (#4360): render each deployable cart app into the
	// per-Org gitops tree. Absent here, the customer's purchased apps never land
	// (the vcluster/apps tree carried only networkpolicy.yaml).
	h.dispatchFunnelCartInstall(ctx, t)
}

// InternalLaunchTenant transitions a DEFERRED (pending_payment) Org to
// provisioning and fires its launch — the settlement gate for #4956. It is
// called SERVER-TO-SERVER by the billing service from dispatchOrderPlaced once a
// checkout settles (credit-only OR Stripe webhook), so an Org launches iff its
// order was actually placed.
//
// Security: this lives under `/tenant/internal/*`, which both edge gateways 401
// externally (see main.go's JWT-bypass note) — it is reachable only by
// in-cluster callers, never the browser. So the customer CANNOT self-launch to
// skip payment; only billing (post-settlement) can.
//
// Idempotent + race-safe: the pending_payment→provisioning transition is a
// conditional atomic store update, so repeated settlement dispatches (credit +
// Stripe retry) launch exactly once. A tenant already past pending_payment
// (immediate-launch caller, or a second settlement) is a benign 200 no-op. The
// downstream tenant.created (409 AlreadyExists) + cart-install (idempotency-key)
// dedups are the defence-in-depth backstop.
//
// #6971 item 8 — the body is OPTIONAL and carries the settled order's
// purchase (launchRequest). Billing is the only caller and the order is the
// source, so when present these WIN over whatever POST /tenant/orgs stamped
// at create time; they are persisted (SetCommerce) BEFORE launchTenant runs
// so the tenant.created payload — and the Organization CR minted from it —
// carry spec.commerce. An absent or empty body is the pre-#6971 call and
// launches exactly as before. A malformed body is logged and IGNORED, never
// 400'd: the launch is the money-critical action, and refusing it would park
// a PAID Org at pending_payment for the reconciler to retry against the same
// malformed body forever.
func (h *Handler) InternalLaunchTenant(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if id == "" {
		respond.Error(w, http.StatusBadRequest, "tenant id is required")
		return
	}
	launch := decodeLaunchRequest(r.Body, id)

	t, err := h.Store.GetTenant(r.Context(), id)
	if err != nil {
		respond.Error(w, http.StatusInternalServerError, "failed to fetch tenant")
		return
	}
	if t == nil {
		respond.Error(w, http.StatusNotFound, "tenant not found")
		return
	}

	// Only a pending_payment Org is launchable here. Win the atomic transition
	// before firing the triggers so a concurrent settlement dispatch can't
	// double-launch.
	won, err := h.Store.TryTransitionTenantStatus(r.Context(), id, statusPendingPayment, "provisioning")
	if err != nil {
		respond.Error(w, http.StatusInternalServerError, "failed to transition tenant status")
		return
	}
	if !won {
		// Already launched (immediate caller or a prior settlement) — benign.
		slog.Info("internal launch: tenant not in pending_payment — no-op",
			"tenant_id", id, "status", t.Status)
		respond.JSON(w, http.StatusOK, map[string]any{
			"id": id, "launched": false, "status": t.Status,
		})
		return
	}
	// Until the transition a repeated creation may have replaced the unpaid
	// record (CreateOrg); after it nothing does. Launch what stands now.
	if now, err := h.Store.GetTenant(r.Context(), id); err != nil || now == nil {
		slog.Error("internal launch: reading the Organization again failed, launching it as first read",
			"tenant_id", id, "error", err)
	} else {
		t = now
	}

	// Stamp the order's purchase onto the record first, so the launch below
	// emits it. A persist failure is logged loud and does NOT stop the launch —
	// the in-memory store.Tenant already carries the fields, so the CR still gets
	// them; only the Mongo record lags, and the next settlement redelivery
	// re-offers the same idempotent write.
	if delta := applyLaunchCommerce(t, launch); !delta.IsZero() {
		if err := h.Store.SetCommerce(r.Context(), id, delta); err != nil {
			slog.Error("internal launch: persisting the order's purchase failed — launching anyway, record lags the CR (#6971)",
				"tenant_id", id, "order_id", launch.OrderID, "error", err)
		}
	}

	t.Status = "provisioning"
	slog.Info("internal launch: billing settlement — launching deferred Org (#4956)",
		"tenant_id", id, "slug", t.Slug, "apps", t.Apps,
		"order_id", t.OrderID, "package_sku", t.PackageSKU)
	h.launchTenant(r.Context(), t)
	respond.JSON(w, http.StatusOK, map[string]any{
		"id": id, "launched": true, "status": "provisioning",
	})
}

// launchRequest is the optional POST /tenant/internal/tenants/{id}/launch
// body billing sends at settlement (#6971 item 8): the settled order's
// purchase. Wire names match the order.placed event and the tenant.created
// payload so the same four fields read the same everywhere.
type launchRequest struct {
	OrderID     string   `json:"order_id"`
	PackageSKU  string   `json:"package_sku"`
	PriceSource string   `json:"price_source"`
	Addons      []string `json:"addons"`
	// Overage — billing sends overage_mode on every package order ("capped"
	// explicit), and grow_ceiling / spend_limit_month in grow mode.
	OverageMode     string              `json:"overage_mode"`
	GrowCeiling     *events.GrowCeiling `json:"grow_ceiling"`
	SpendLimitMonth string              `json:"spend_limit_month"`
	// PrepaidAmount — what the checkout collected for the package and its
	// BSS add-on lines ("5.990"), on a package order; BSS credits it on the
	// Organization's first statement.
	PrepaidAmount string `json:"prepaid_amount"`
	// Cart is what the order was paid for. The record may hold another cart: the
	// customer sent the unpaid Organization again with other content.
	Cart *launchCart `json:"cart"`
}

// launchCart is the paid order's plan and lists. A list that is null is not said
// by the order; an empty one says none.
type launchCart struct {
	PlanID string   `json:"plan_id"`
	Apps   []string `json:"apps"`
	AddOns []string `json:"addons"`
}

// nonZeroCeiling copies a ceiling that sets at least one dimension; nil else.
func nonZeroCeiling(c *events.GrowCeiling) *events.GrowCeiling {
	if c.IsZero() {
		return nil
	}
	out := *c
	return &out
}

// decodeLaunchRequest reads the optional launch body. Empty body → zero
// value (the pre-#6971 call). Malformed → zero value + a loud log; see
// InternalLaunchTenant for why that is never a 400.
func decodeLaunchRequest(body io.Reader, tenantID string) launchRequest {
	var req launchRequest
	if body == nil {
		return req
	}
	raw, err := io.ReadAll(io.LimitReader(body, 64<<10))
	if err != nil || len(bytes.TrimSpace(raw)) == 0 {
		return launchRequest{}
	}
	if err := json.Unmarshal(raw, &req); err != nil {
		slog.Warn("internal launch: malformed settlement body — launching without the order's purchase (#6971)",
			"tenant_id", tenantID, "error", err)
		return launchRequest{}
	}
	return req
}

// applyLaunchCommerce stamps the settled order's purchase onto the in-memory
// store.Tenant and returns the delta SetCommerce must persist. The order is the
// source, so a non-empty body value REPLACES the create-time value, the cart's
// plan and lists included; an empty body value leaves the record's value alone
// (a legacy call changes nothing). Add-on SKUs are normalised through events.BSSAddonSKUs and MERGED
// into the cart list — the storefront's catalog ids stay, the priced
// `addon.*` SKUs are added once. Pure: no I/O, so the decode→apply contract
// is unit-tested without a store.
func applyLaunchCommerce(t *store.Tenant, req launchRequest) store.Commerce {
	var delta store.Commerce
	if t == nil {
		return delta
	}
	if c := req.Cart; c != nil {
		if plan := planSlug(c.PlanID); plan != "" {
			t.PlanID, delta.PlanID = plan, plan
		}
		if c.Apps != nil {
			t.Apps, delta.Apps = c.Apps, c.Apps
		}
		if c.AddOns != nil {
			t.AddOns, delta.CartAddOns = c.AddOns, c.AddOns
		}
	}
	if sku := strings.ToLower(strings.TrimSpace(req.PackageSKU)); sku != "" {
		t.PackageSKU, delta.PackageSKU = sku, sku
	}
	if src := strings.TrimSpace(req.PriceSource); src != "" {
		t.PriceSource, delta.PriceSource = src, src
	}
	if oid := strings.TrimSpace(req.OrderID); oid != "" {
		t.OrderID, delta.OrderID = oid, oid
	}
	// Overage: the order's mode wins. Grow carries its ceiling and spend
	// limit; capped clears any create-time ones, so the record never says
	// capped beside a grow ceiling.
	switch events.NormaliseOverageMode(req.OverageMode) {
	case events.OverageModeGrow:
		t.OverageMode, delta.OverageMode = events.OverageModeGrow, events.OverageModeGrow
		if c := nonZeroCeiling(req.GrowCeiling); c != nil {
			t.GrowCeiling, delta.GrowCeiling = c, c
		}
		if lim := strings.TrimSpace(req.SpendLimitMonth); lim != "" {
			t.SpendLimitMonth, delta.SpendLimitMonth = lim, lim
		}
	case events.OverageModeCapped:
		t.OverageMode, delta.OverageMode = events.OverageModeCapped, events.OverageModeCapped
		if t.GrowCeiling != nil || t.SpendLimitMonth != "" {
			t.GrowCeiling, t.SpendLimitMonth = nil, ""
			delta.ClearGrow = true
		}
	}
	// The prepaid amount the order collected wins over a create-time value.
	if amt := strings.TrimSpace(req.PrepaidAmount); amt != "" {
		t.PrepaidAmount, delta.PrepaidAmount = amt, amt
	}
	for _, sku := range events.BSSAddonSKUs(req.Addons) {
		if containsSlug(t.AddOns, sku) {
			continue
		}
		t.AddOns = append(t.AddOns, sku)
		delta.Addons = append(delta.Addons, sku)
	}
	return delta
}

// resolveOrgParentDomain picks the org-pool parent zone the Tenant's
// ParentDomain (→ console_host + tenant.created payload) is stamped with.
// It MIRRORS the provisioning door's resolver of the same name
// (core/services/provisioning/handlers/organization_create.go) so BOTH doors —
// and the org-controller CR they mint — agree on the pool.
//
// #4999 (Refs #3376): HONOR the customer's funnel-selected pool TLD when the
// Sovereign actually SERVES it (poolDomains, the pool domains given to this
// Sovereign; SOV-330). The per-Org console DNS/TLS/route AND the apps generator both
// render under THAT zone, so "two Orgs on two different TLDs" (Pillar-1) holds
// without re-breaking the #4421 invariant (console-pool == apps-pool) — both
// simply move together to the chosen zone instead of being collapsed onto the
// single apps pool. This SUPERSEDES the #4821 Finding-2 / #4421 "apps-pool-wins"
// band-aid that silently dropped every non-primary pick.
//
// THE INVARIANT (#4421) still holds: we NEVER return a zone the Sovereign does
// not serve. A pick outside poolDomains (or empty) falls back to appsParentDomain
// (the Sovereign's EFFECTIVE apps pool, env TENANT_PARENT_DOMAIN — non-empty on
// any real Sovereign), and only a degenerate Sovereign with no apps pool wired
// falls through to the raw pick (matching the org-controller's empty-appsPool
// fallback). Returns lowercased/trimmed.
func resolveOrgParentDomain(appsParentDomain string, poolDomains []string, funnelParentDomain string) string {
	pick := normalizePoolZone(funnelParentDomain)
	if pick != "" && isServedPoolDomain(pick, poolDomains) {
		return pick
	}
	if primary := normalizePoolZone(appsParentDomain); primary != "" {
		return primary
	}
	return pick
}

// deriveTenantConsoleHost composes the per-Org customer console host:
//
//	console.<subdomain>.<parent_domain>   (org-pool Sovereign — the funnel)
//
// Returns "" when the parent apex is unknown (legacy / single-domain
// Sovereigns), in which case the marketplace client falls back to splicing
// the slug onto the marketplace host. Mirrors the bootstrap-API
// organization_provisioning.go::deriveConsoleHost contract so both org-create
// doors emit the identical host. #4176/#4179.
func deriveTenantConsoleHost(t *store.Tenant) string {
	if t == nil {
		return ""
	}
	sub := strings.ToLower(strings.TrimSpace(t.Subdomain))
	parent := strings.ToLower(strings.TrimSpace(t.ParentDomain))
	if sub == "" || parent == "" {
		return ""
	}
	return "console." + sub + "." + parent
}

// containsSlug returns true iff slug appears in slugs.
func containsSlug(slugs []string, slug string) bool {
	for _, s := range slugs {
		if s == slug {
			return true
		}
	}
	return false
}

// ListOrgs returns all organizations where the authenticated user is a member.
func (h *Handler) ListOrgs(w http.ResponseWriter, r *http.Request) {
	userID := middleware.UserIDFromContext(r.Context())
	if userID == "" {
		respond.Error(w, http.StatusUnauthorized, "missing user identity")
		return
	}

	tenants, err := h.Store.ListTenantsByOwner(r.Context(), userID)
	if err != nil {
		respond.Error(w, http.StatusInternalServerError, "failed to list organizations")
		return
	}
	// #4176/#4179: enrich each Org with its server-derived console_host so
	// the marketplace "returning visitor / cache" redirect path (CheckoutStep
	// matches an existing Org from getMyOrgs) lands on the same correct
	// `console.<slug>.<parent_domain>` host as a fresh create.
	respond.OK(w, withConsoleHost(tenants))
}

// tenantWithConsoleHost embeds a Tenant and adds the server-authoritative
// `console_host` sibling field (empty for legacy / single-domain Orgs).
// #4176/#4179.
type tenantWithConsoleHost struct {
	*store.Tenant
	ConsoleHost string `json:"console_host,omitempty"`
}

// withConsoleHost wraps a slice of Tenants, attaching each Org's derived
// console host. Used by ListOrgs so the response shape matches CreateOrg.
func withConsoleHost(tenants []store.Tenant) []tenantWithConsoleHost {
	out := make([]tenantWithConsoleHost, 0, len(tenants))
	for i := range tenants {
		t := tenants[i]
		out = append(out, tenantWithConsoleHost{Tenant: &t, ConsoleHost: deriveTenantConsoleHost(&t)})
	}
	return out
}

// GetOrg returns a single organization by ID (membership required).
func (h *Handler) GetOrg(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if _, ok := h.requireMembership(w, r, id); !ok {
		return
	}

	tenant, err := h.Store.GetTenant(r.Context(), id)
	if err != nil {
		respond.Error(w, http.StatusInternalServerError, "failed to get organization")
		return
	}
	if tenant == nil {
		respond.Error(w, http.StatusNotFound, "organization not found")
		return
	}
	// #4176/#4179: same console_host enrichment as ListOrgs/CreateOrg.
	respond.OK(w, tenantWithConsoleHost{Tenant: tenant, ConsoleHost: deriveTenantConsoleHost(tenant)})
}

// UpdateOrg updates an organization (owner/admin only).
func (h *Handler) UpdateOrg(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if _, ok := h.requireOwnerOrAdmin(w, r, id); !ok {
		return
	}

	existing, err := h.Store.GetTenant(r.Context(), id)
	if err != nil {
		respond.Error(w, http.StatusInternalServerError, "failed to get organization")
		return
	}
	if existing == nil {
		respond.Error(w, http.StatusNotFound, "organization not found")
		return
	}

	var body orgUpdate
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		respond.Error(w, http.StatusBadRequest, "invalid JSON body")
		return
	}

	// A refused update answers here and the store is never written.
	if !h.applyOrgUpdate(r.Context(), w, existing, body) {
		return
	}
	if err := h.Store.UpdateTenant(r.Context(), id, existing); err != nil {
		respond.Error(w, http.StatusInternalServerError, "failed to update organization")
		return
	}
	respond.OK(w, existing)
}

// orgUpdate is the partial body of PUT /organizations/{id}: a nil or absent
// field is left as stored.
type orgUpdate struct {
	Name          *string  `json:"name"`
	OrgType       *string  `json:"org_type"`
	Industry      *string  `json:"industry"`
	PlanID        *string  `json:"plan_id"`
	Apps          []string `json:"apps"`
	AddOns        []string `json:"addons"`
	Subdomain     *string  `json:"subdomain"`
	CustomDomains []string `json:"custom_domains"`
}

// applyOrgUpdate applies body to t, the record UpdateOrg writes, and returns
// false, having answered the request, when the update must not be written.
// A non-empty plan_id is checked against the committed offer BEFORE any field
// is applied, so a refusal leaves t as stored:
//
//   - a value that is not a plan of the offer answers 422 plan-unknown;
//   - an offer that cannot be read answers 502;
//   - a plan of the offer is stored as its slug ("plan.m" and "m" store "m").
//
// This is the way to give a plan to a row that holds an old catalog id and no
// package_sku (the 409 plan-unknown of an install names it).
func (h *Handler) applyOrgUpdate(ctx context.Context, w http.ResponseWriter, t *store.Tenant, body orgUpdate) bool {
	planID := t.PlanID
	if body.PlanID != nil {
		planID = planSlug(*body.PlanID)
		if planID != "" {
			if h.Offer == nil {
				slog.Error("update organization: no offer reader configured", "plan_id", *body.PlanID)
				respond.Error(w, http.StatusBadGateway, "failed to look up plan")
				return false
			}
			pkg, err := h.Offer.PlanBySlug(ctx, planID)
			if err != nil {
				slog.Error("update organization: read offer", "error", err, "plan_id", *body.PlanID)
				respond.Error(w, http.StatusBadGateway, "failed to look up plan")
				return false
			}
			if pkg == nil {
				respond.JSON(w, http.StatusUnprocessableEntity, map[string]any{
					"error":   "plan-unknown",
					"message": fmt.Sprintf("The plan %q is not a plan of the offer.", *body.PlanID),
				})
				return false
			}
		}
	}

	if body.Name != nil {
		t.Name = *body.Name
	}
	if body.OrgType != nil {
		t.OrgType = *body.OrgType
	}
	if body.Industry != nil {
		t.Industry = *body.Industry
	}
	t.PlanID = planID
	if body.Apps != nil {
		t.Apps = body.Apps
	}
	if body.AddOns != nil {
		t.AddOns = body.AddOns
	}
	if body.Subdomain != nil {
		t.Subdomain = *body.Subdomain
	}
	if body.CustomDomains != nil {
		t.CustomDomains = body.CustomDomains
	}
	return true
}

// DeleteOrg soft-deletes an organization (owner only).
func (h *Handler) DeleteOrg(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !h.requireOwner(w, r, id) {
		return
	}

	existing, err := h.Store.GetTenant(r.Context(), id)
	if err != nil {
		respond.Error(w, http.StatusInternalServerError, "failed to get organization")
		return
	}
	if existing == nil {
		respond.Error(w, http.StatusNotFound, "organization not found")
		return
	}

	// Soft delete: set status to "deleted".
	existing.Status = "deleted"
	if err := h.Store.UpdateTenant(r.Context(), id, existing); err != nil {
		respond.Error(w, http.StatusInternalServerError, "failed to delete organization")
		return
	}

	// Publish tenant.deleted event (non-blocking). Slug is required by the
	// provisioning consumer so it can locate the tenant's GitOps directory.
	evt, err := events.NewEvent("tenant.deleted", "tenant-service", id, map[string]string{
		"id":   id,
		"slug": existing.Subdomain,
	})
	if err == nil {
		pubCtx, pubCancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer pubCancel()
		if pubErr := h.Producer.Publish(pubCtx, "org.tenant.events", evt); pubErr != nil {
			slog.Error("failed to publish tenant.deleted event", "tenant_id", id, "error", pubErr)
		}
	}

	respond.JSON(w, http.StatusOK, map[string]string{"status": "deleted"})
}

// ---------------------------------------------------------------------------
// Members
// ---------------------------------------------------------------------------

// ListMembers returns all members of an organization (membership required).
func (h *Handler) ListMembers(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if _, ok := h.requireMembership(w, r, id); !ok {
		return
	}

	members, err := h.Store.ListMembers(r.Context(), id)
	if err != nil {
		respond.Error(w, http.StatusInternalServerError, "failed to list members")
		return
	}
	respond.OK(w, members)
}

// InviteMember adds a new member to an organization (owner/admin only).
func (h *Handler) InviteMember(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if _, ok := h.requireOwnerOrAdmin(w, r, id); !ok {
		return
	}

	var body struct {
		Email  string `json:"email"`
		Role   string `json:"role"`
		UserID string `json:"user_id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		respond.Error(w, http.StatusBadRequest, "invalid JSON body")
		return
	}

	if body.Email == "" {
		respond.Error(w, http.StatusBadRequest, "email is required")
		return
	}
	if body.Role == "" {
		body.Role = "member"
	}
	// Prevent adding a second owner.
	if body.Role == "owner" {
		respond.Error(w, http.StatusBadRequest, "cannot assign owner role via invitation")
		return
	}
	if body.Role != "admin" && body.Role != "member" && body.Role != "viewer" {
		respond.Error(w, http.StatusBadRequest, "role must be admin, member, or viewer")
		return
	}

	member := &store.Member{
		TenantID: id,
		UserID:   body.UserID,
		Email:    body.Email,
		Role:     body.Role,
		JoinedAt: time.Now().UTC(),
	}
	if err := h.Store.AddMember(r.Context(), member); err != nil {
		respond.Error(w, http.StatusInternalServerError, "failed to add member")
		return
	}
	respond.JSON(w, http.StatusCreated, member)
}

// RemoveMember removes a member from an organization (owner/admin only, can't remove owner).
func (h *Handler) RemoveMember(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	targetUserID := r.PathValue("userId")

	if _, ok := h.requireOwnerOrAdmin(w, r, id); !ok {
		return
	}

	// Check the target's role — cannot remove the owner.
	targetRole, err := h.Store.GetMemberRole(r.Context(), id, targetUserID)
	if err != nil {
		respond.Error(w, http.StatusInternalServerError, "failed to check member role")
		return
	}
	if targetRole == "" {
		respond.Error(w, http.StatusNotFound, "member not found")
		return
	}
	if targetRole == "owner" {
		respond.Error(w, http.StatusForbidden, "cannot remove the owner")
		return
	}

	if err := h.Store.RemoveMember(r.Context(), id, targetUserID); err != nil {
		respond.Error(w, http.StatusInternalServerError, "failed to remove member")
		return
	}
	respond.JSON(w, http.StatusOK, map[string]string{"status": "removed"})
}

// ---------------------------------------------------------------------------
// Slug check (public)
// ---------------------------------------------------------------------------

// CheckSlug returns whether a slug is available.
func (h *Handler) CheckSlug(w http.ResponseWriter, r *http.Request) {
	slug := r.PathValue("slug")
	if slug == "" {
		respond.Error(w, http.StatusBadRequest, "slug is required")
		return
	}
	available, err := h.Store.CheckSlugAvailable(r.Context(), slug)
	if err != nil {
		respond.Error(w, http.StatusInternalServerError, "failed to check slug")
		return
	}
	respond.OK(w, map[string]bool{"available": available})
}

// ---------------------------------------------------------------------------
// Admin endpoints
// ---------------------------------------------------------------------------

// AdminListTenants returns a paginated list of all tenants (superadmin only).
func (h *Handler) AdminListTenants(w http.ResponseWriter, r *http.Request) {
	if !requireSuperadmin(r) {
		respond.Error(w, http.StatusForbidden, "superadmin role required")
		return
	}

	offset, _ := strconv.Atoi(r.URL.Query().Get("offset"))
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	if limit <= 0 {
		limit = 20
	}
	if offset < 0 {
		offset = 0
	}

	q := r.URL.Query().Get("q")
	if q != "" {
		tenants, err := h.Store.SearchTenants(r.Context(), q)
		if err != nil {
			respond.Error(w, http.StatusInternalServerError, "failed to search tenants")
			return
		}
		respond.OK(w, map[string]any{"tenants": tenants, "total": len(tenants)})
		return
	}

	tenants, total, err := h.Store.ListAllTenants(r.Context(), offset, limit)
	if err != nil {
		respond.Error(w, http.StatusInternalServerError, "failed to list tenants")
		return
	}
	respond.OK(w, map[string]any{"tenants": tenants, "total": total, "offset": offset, "limit": limit})
}

// AdminGetTenant returns any tenant by ID (superadmin only).
func (h *Handler) AdminGetTenant(w http.ResponseWriter, r *http.Request) {
	if !requireSuperadmin(r) {
		respond.Error(w, http.StatusForbidden, "superadmin role required")
		return
	}

	id := r.PathValue("id")
	tenant, err := h.Store.GetTenant(r.Context(), id)
	if err != nil {
		respond.Error(w, http.StatusInternalServerError, "failed to get tenant")
		return
	}
	if tenant == nil {
		respond.Error(w, http.StatusNotFound, "tenant not found")
		return
	}
	respond.OK(w, tenant)
}

// AdminUpdateStatus changes a tenant's status (superadmin only). Any status but
// deleted restores a deleted Organization, and its owner gets it back.
func (h *Handler) AdminUpdateStatus(w http.ResponseWriter, r *http.Request) {
	if !requireSuperadmin(r) {
		respond.Error(w, http.StatusForbidden, "superadmin role required")
		return
	}

	id := r.PathValue("id")
	var body struct {
		Status string `json:"status"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		respond.Error(w, http.StatusBadRequest, "invalid JSON body")
		return
	}

	validStatuses := map[string]bool{"active": true, "suspended": true, "provisioning": true, "deleted": true}
	if !validStatuses[body.Status] {
		respond.Error(w, http.StatusBadRequest, "status must be active, suspended, provisioning, or deleted")
		return
	}

	tenant, err := h.Store.GetTenant(r.Context(), id)
	if err != nil {
		respond.Error(w, http.StatusInternalServerError, "failed to get tenant")
		return
	}
	if tenant == nil {
		respond.Error(w, http.StatusNotFound, "tenant not found")
		return
	}

	tenant.Status = body.Status
	if err := h.Store.UpdateTenant(r.Context(), id, tenant); err != nil {
		respond.Error(w, http.StatusInternalServerError, "failed to update tenant status")
		return
	}
	if body.Status != "deleted" {
		if err := h.restoreOwner(r.Context(), tenant); err != nil {
			slog.Error("failed to restore the owner as member", "tenant_id", id, "error", err)
			respond.Error(w, http.StatusInternalServerError, "the status is set, but the owner has no access yet; send the request again")
			return
		}
	}
	respond.OK(w, tenant)
}

// restoreOwner makes the owner a member again when no member is left. Only the
// deletion empties the list (members_consumer.go), and without a membership the
// restored Organization is missing from its owner's list. The other members are
// gone with the purge; the owner invites them again.
func (h *Handler) restoreOwner(ctx context.Context, tenant *store.Tenant) error {
	if tenant.OwnerID == "" {
		return nil
	}
	members, err := h.Store.ListMembers(ctx, tenant.ID)
	if err != nil || len(members) > 0 {
		return err
	}
	return h.Store.AddMember(ctx, &store.Member{
		TenantID: tenant.ID, UserID: tenant.OwnerID, Email: tenant.OwnerEmail, Role: "owner",
	})
}

// AdminDeleteTenant soft-deletes any tenant and publishes tenant.deleted
// (superadmin only, no membership check).
func (h *Handler) AdminDeleteTenant(w http.ResponseWriter, r *http.Request) {
	if !requireSuperadmin(r) {
		respond.Error(w, http.StatusForbidden, "superadmin role required")
		return
	}

	id := r.PathValue("id")
	tenant, err := h.Store.GetTenant(r.Context(), id)
	if err != nil {
		respond.Error(w, http.StatusInternalServerError, "failed to get tenant")
		return
	}
	if tenant == nil {
		respond.Error(w, http.StatusNotFound, "tenant not found")
		return
	}
	// Already soft-deleted — a subsequent DELETE request should 404, not
	// return 'deleted' status again. Caught by dod-chaos scenario8_negativeOps
	// on 2026-04-20: a second admin delete was quietly returning 200 which
	// would cause duplicate tenant.deleted events to fire and confuse audit
	// trails.
	if tenant.Status == "deleted" {
		respond.Error(w, http.StatusNotFound, "tenant already deleted")
		return
	}

	tenant.Status = "deleted"
	if err := h.Store.UpdateTenant(r.Context(), id, tenant); err != nil {
		respond.Error(w, http.StatusInternalServerError, "failed to delete tenant")
		return
	}

	evt, err := events.NewEvent("tenant.deleted", "tenant-service", id, map[string]string{
		"id":   id,
		"slug": tenant.Subdomain,
	})
	if err == nil {
		pubCtx, pubCancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer pubCancel()
		if pubErr := h.Producer.Publish(pubCtx, "org.tenant.events", evt); pubErr != nil {
			slog.Error("failed to publish tenant.deleted event", "tenant_id", id, "error", pubErr)
		}
	}

	respond.JSON(w, http.StatusOK, map[string]string{"status": "deleted"})
}

// InternalGetSubdomain returns the tenant's subdomain and status by ID; billing
// also asks it whether an Organization it heard was deleted still is, before a
// customer pays the same purchase again. No auth — this
// route is only registered at the cluster-internal service IP and is used
// by billing to enrich order.placed events with the subdomain that
// store.Order doesn't carry. Returning just id+subdomain+status (no other
// sensitive fields) keeps the blast radius small even if the path were
// ever exposed at a gateway by accident. Issue #105.
func (h *Handler) InternalGetSubdomain(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if id == "" {
		respond.Error(w, http.StatusBadRequest, "tenant id is required")
		return
	}
	t, err := h.Store.GetTenant(r.Context(), id)
	if err != nil {
		respond.Error(w, http.StatusInternalServerError, "failed to fetch tenant")
		return
	}
	if t == nil {
		respond.Error(w, http.StatusNotFound, "tenant not found")
		return
	}
	respond.JSON(w, http.StatusOK, map[string]string{
		"id":        t.ID,
		"subdomain": t.Subdomain,
		"status":    t.Status,
	})
}

// InternalGetAppConfigs returns the tenant's per-app configSchema values
// (Tenant.AppConfigs) keyed by app slug. No auth — same security model as
// InternalGetSubdomain: cluster-internal only. Billing calls this when
// dispatching order.placed so the provisioning consumer can thread the
// customer-chosen values (replicas, disk_gb, backups_enabled) into the
// rendered manifests for postgres/mysql/redis backing services.
//
// TBD-V27 (#2042) — closes the 10-step deterministic walk step that was
// dropping customer-picked configSchema values between the Tenant store
// (PR #2043 persisted them) and the materialised app manifest.
//
// Response shape: {"id": "<tid>", "app_configs": {"<slug>": {<key>: <val>}}}.
// Empty map (not null) when the tenant has no AppConfigs — keeps the
// caller's null-vs-{} branch simple.
func (h *Handler) InternalGetAppConfigs(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if id == "" {
		respond.Error(w, http.StatusBadRequest, "tenant id is required")
		return
	}
	t, err := h.Store.GetTenant(r.Context(), id)
	if err != nil {
		respond.Error(w, http.StatusInternalServerError, "failed to fetch tenant")
		return
	}
	if t == nil {
		respond.Error(w, http.StatusNotFound, "tenant not found")
		return
	}
	cfg := t.AppConfigs
	if cfg == nil {
		cfg = map[string]map[string]any{}
	}
	respond.JSON(w, http.StatusOK, map[string]any{
		"id":          t.ID,
		"app_configs": cfg,
	})
}
