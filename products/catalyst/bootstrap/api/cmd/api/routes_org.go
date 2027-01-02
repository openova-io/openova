package main

import (
	"errors"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/agentproject"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/appmanage"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/auth"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/envgate"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/handler"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/handler/sovvars"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/orgaccess"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/orgerasure"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/orgpayback"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/orgsettings"
)

// ownOrgApplication resolves the caller's own Organization namespace (the
// tenant registry plus the #4110 own-Organization binding; a forged sibling
// host is 403 org-scope-mismatch) and the local Sovereign deployment id.
func ownOrgApplication(h *handler.Handler) appmanage.OwnOrg {
	return func(w http.ResponseWriter, r *http.Request) (string, string, bool) {
		tenant, ok := h.ResolveOrganization(w, r)
		if !ok {
			return "", "", false
		}
		return tenant.OrganizationNamespace, h.SelfDeploymentID(r), true
	}
}

// agentProjectGate keeps the changes of an agent that is limited to a project
// inside that project (package agentproject). It reads the same Application
// files as the change proposals, and the versions of a Blueprint from the
// catalog that the install and the update read, as the caller.
func agentProjectGate(d routeDeps) *agentproject.Gate {
	catalog := func(r *http.Request, blueprint, version string) (map[string]any, error) {
		client := d.h.CatalogClient()
		if client == nil {
			return nil, errors.New("no catalog is configured")
		}
		bp, err := client.GetVersion(r.Context(), blueprint, version, (&auth.Config{}).ReadSessionToken(r))
		if err != nil {
			return nil, err
		}
		return bp.Raw, nil
	}
	return agentproject.New(orgIntakeApps.deps, ownOrgApplication(d.h), catalog, ownRegistry, d.h.AuditBus(), d.h.SelfDeploymentID, d.log)
}

// ownRegistry is the host of the Sovereign's own registry as the variables
// document of its cluster names it: "" when there is none, or when it is the
// parent's, whose paths are not those of the Organizations here.
func ownRegistry() (string, error) { return ownRegistryOf(sovvars.Value) }

func ownRegistryOf(value func(string) (string, bool, error)) (string, error) {
	own, _, err := value("LOCAL_REGISTRY_HOST")
	if err != nil {
		return "", err
	}
	parent, _, err := value("ORIGIN_REGISTRY_HOST")
	if err != nil || strings.EqualFold(own, parent) {
		return "", err
	}
	return strings.ToLower(own), nil
}

// environmentGate keeps the changes of a developer inside the Environments that
// the Organization's record gives the person.
func environmentGate(d routeDeps) *envgate.Gate {
	return envgate.New(orgIntakeApps.deps, ownOrgApplication(d.h), d.log)
}

// orgApplicationRoutes are the Sovereign Application handlers the
// Organization routes run; the update and the removal run behind the gate of a
// developer's Environments and then behind the project gate of an agent. A
// request meets one of the two at most: the guard sets a developer's limit for
// a person, never for an agent token.
func orgApplicationRoutes(h *handler.Handler, projects *agentproject.Gate, environments *envgate.Gate) appmanage.Routes {
	return appmanage.Routes{
		Get:             h.HandleApplicationGet,
		Status:          h.HandleApplicationStatus,
		Update:          environments.Change(projects.Update(h.HandleApplicationUpdate)),
		Delete:          environments.Change(projects.Remove(h.HandleApplicationDelete)),
		UpgradePreview:  h.HandleApplicationUpgradePreview,
		TopologyPreview: h.HandleApplicationTopologyPreview,
	}
}

func registerSessionOrg(rg chi.Router, d routeDeps) {
	h := d.h
	// Organization-tier user CRUD + role mapping (issue #802, ADR-0003).
	// Owned by the unified-rbac slice of catalyst-api. Tenant
	// scoping is by X-Tenant-Host header (sent by the SPA from
	// window.location.host); the tenant must be registered with
	// tenant_kind=org. Each create fires the user-create hook
	// (Keycloak user, then the created event) per ADR-0003 §3.
	// State is persisted in a flat-file user_provision_state
	// store; on partial failure the response carries the partial
	// state and the steps[] field so the SPA can render progress.
	// #3383: canonical `/api/v1/org/users`; legacy `/api/v1/org/users`
	// kept as one-release deprecation aliases (same handlers).
	rg.Post("/api/v1/org/users", h.HandleCreateOrgUser)
	rg.Get("/api/v1/org/users", h.HandleListOrgUsers)
	rg.Delete("/api/v1/org/users/{uuid}", h.HandleDeleteOrgUser)

	// ACC-623: the Organization's own settings, confined like its users. Its
	// people read them; its owners change them, as a commit to its file.
	settings := &orgsettings.Route{Log: d.log, Organization: h.ResolveOrganization, Intent: orgIntakeIntent.deps,
		Records: func() orgaccess.Records { return handler.OrgAccess(h) }}
	rg.Get("/api/v1/org/settings", settings.Get)
	rg.Put("/api/v1/org/settings", settings.Put)

	// #4116 — Org-scoped Application install. An Org-scoped customer
	// session (tier=org-admin) cannot reach the Sovereign-admin seam
	// `POST /api/v1/sovereigns/{id}/applications` (OrgScopeGuard 403s it,
	// the #4110/#4112 fix). This own-org route resolves the caller's own
	// namespace from the request host via the tenant registry and reuses
	// the shared install core, so the bp-agenity solo agent's openova-mcp
	// create_application tool can install Applications in the User's own
	// Org. `/api/v1/org/applications` is already on the OrgScopeGuard
	// allowlist (internal/orgaccess orgSafePathPrefixes) — no surface widening.
	// An agent limited to a project installs into that project only, and a
	// developer into the Environments the record gives the person.
	projects, environments := agentProjectGate(d), environmentGate(d)
	rg.Post("/api/v1/org/applications", environments.Create(projects.Create(h.HandleOrgApplicationInstall)))

	// #4113 — the TRUE per-Org Apps projection. GET companion to the
	// install POST above. An Org-scoped customer session on its own
	// console used to render the SOVEREIGN-WIDE catalog grid (the only
	// allowlisted Apps feed was /api/v1/sovereign/apps, which lists every
	// HelmRelease + Application CR cluster-wide). This route lists ONLY the
	// Application CRs + HelmReleases in the caller's OWN org-<uuid>
	// namespace (resolved server-side via the tenant registry with the
	// #4110 own-org binding) and projects each as a card with its open URL
	// derived from the Org namespace's HTTPRoute set — so agenity surfaces
	// with a working Open link. Already on the OrgScopeGuard allowlist
	// (internal/orgaccess orgSafePathPrefixes) — no surface widening.
	rg.Get("/api/v1/org/applications", h.HandleOrgApplications)

	// A customer reads, upgrades and uninstalls their OWN Application. The
	// Sovereign routes /api/v1/sovereigns/{id}/applications/{name}[/status]
	// are refused by OrgScopeGuard for an Organization session, so before
	// these a customer could install but never upgrade, remove or read the
	// status of what they installed. appmanage.Confine resolves the own
	// Organization (the #4110 binding) and forces its namespace, then runs
	// the same Sovereign handler. Under the allowlisted
	// /api/v1/org/applications prefix — no surface widening.
	appmanage.RegisterOrgRoutes(rg, ownOrgApplication(h), orgApplicationRoutes(h, projects, environments))

	// BSS landing KPI rollup (Refs #1949, TBD-A58). Read-only feed
	// for the /console/bss landing surface (BssLandingPage.tsx →
	// getBssOverview() in ui/src/lib/bss.api.ts). Pre-fix the path
	// returned 404 and the FE flipped `pendingApi=true`, so every
	// tile rendered the "API pending" pill instead of real zeros.
	// Today the handler returns a zero-filled payload — the FE
	// renders the full target-state surface (0 revenue / 0
	// customers — truthful on a fresh Sovereign) from first paint
	// (INVIOLABLE-PRINCIPLES.md #1). The non-zero projection lands
	// with the marketplace/billing wire (siblings:
	// /api/v1/org/billing/revenue, /api/v1/org/orders,
	// /api/v1/org/billing/vouchers/list, /api/v1/org/tenants).
	// #3383: canonical `/api/v1/org/*`; legacy `/api/v1/org/*` aliased.
	rg.Get("/api/v1/org/bss/overview", h.HandleGetOrgBssOverview)
	// naming-guard: alias — legacy Organization path, one-release deprecation.

	// BSS Orders rollup (Wave 6 PR 3). Read-only feed for the
	// /console/bss/orders native React table. Today the handler
	// returns an empty list — the FE renders its full empty-state
	// chrome so the operator sees the target-state surface from
	// first paint (INVIOLABLE-PRINCIPLES.md #1). The non-empty
	// projection lands with the marketplace/billing wire.
	rg.Get("/api/v1/org/orders", h.HandleListOrgOrders)
	// A paid order that cannot be launched is paid back (BSS-629).
	payBack := &orgpayback.Routes{Forward: h.ProxyOrgBilling}
	rg.Get("/api/v1/org/orders/{id}/pay-back", payBack.Look)
	rg.Post("/api/v1/org/orders/{id}/pay-back", payBack.PayBack)
	// naming-guard: alias — legacy Organization path, one-release deprecation.

	// BSS Revenue rollup (Wave 6 PR 4). Read-only feed for the
	// /console/bss/revenue native React surface (KPI strip + line
	// chart + per-plan breakdown table). Today the handler returns
	// a zero-filled payload — the FE renders its full target-state
	// chrome so the operator sees the surface from first paint
	// (INVIOLABLE-PRINCIPLES.md #1). The non-zero projection lands
	// with the marketplace/billing wire.
	rg.Get("/api/v1/org/billing/revenue", h.HandleGetOrgBillingRevenue)
	// naming-guard: alias — legacy Organization path, one-release deprecation.

	// BSS Vouchers proxy (Wave 6 PR 5 — follow-up to FE PR #1609).
	// Forwards to the Organization gateway (gateway.org-services.svc.cluster.local:8080)
	// which proxies to the billing service's
	// `/billing/vouchers/{list,issue,revoke}` handlers
	// (core/services/billing/handlers/vouchers.go, gated by
	// requireVoucherIssuer — superadmin OR sovereign-admin per
	// docs/FRANCHISE-MODEL.md §3). The FE bss.api.ts
	// listVouchers/issueVoucher/revokeVoucher all hit these paths.
	// Revoke is registered for BOTH POST (task spec) and DELETE (FE
	// wire) — the handler always forwards to the billing
	// service's POST /billing/vouchers/revoke, with the code in the body.
	// #3383: canonical `/api/v1/org/billing/vouchers/*`; legacy aliased.
	rg.Get("/api/v1/org/billing/vouchers/list", h.HandleListOrgBillingVouchers)
	rg.Post("/api/v1/org/billing/vouchers/issue", h.HandleIssueOrgBillingVoucher)
	rg.Post("/api/v1/org/billing/vouchers/revoke/{code}", h.HandleRevokeOrgBillingVoucher)
	rg.Delete("/api/v1/org/billing/vouchers/revoke/{code}", h.HandleRevokeOrgBillingVoucher)
	// The erasure of a customer, its report and the keeping time (BSS-623).
	erasures := &orgerasure.Routes{Forward: h.ProxyOrgBilling}
	rg.Get("/api/v1/org/billing/erasure-settings", erasures.GetSettings)
	rg.Put("/api/v1/org/billing/erasure-settings", erasures.PutSettings)
	rg.Post("/api/v1/org/billing/erasures", erasures.Request)
	rg.Get("/api/v1/org/billing/erasures/{id}", erasures.Report)
	rg.Post("/api/v1/org/billing/purchase", h.HandleOrgBillingPurchase)
	// naming-guard: alias — legacy Organization path, one-release deprecation.

	// Organizations commerce editors (issue #3378 DoD 7/8) — the
	// console's plans/addons/bundles/industries/apps editors proxy
	// CRUD onto the EXISTING superadmin-JWT /catalog/admin/* endpoints
	// on the in-cluster Organization commerce catalog. NOT new business
	// endpoints (§6) — the same mintOrgBridgeToken → orgCatalog proxy
	// hop HandleSovereignAppPublish uses, generalized to full CRUD so
	// console.<sovereign>/api/* can reach the admin paths. Reads proxy
	// the EXISTING public /catalog/{kind} list endpoints through
	// catalyst-api too (HandleOrgCommerceList) — on the console host
	// /api/catalog/* doesn't route to the catalog service the way the
	// Organization gateway does, so a bare GET /api/catalog/bundles 404'd even
	// though the bundle existed (issue #3378). Plans and add-ons are packages
	// of the committed commerce offer, not catalog kinds (BSS-108).
	// #3383: canonical `/api/v1/org/commerce/*`; legacy aliased.
	rg.Get("/api/v1/org/commerce/{kind}", h.HandleOrgCommerceList)
	rg.Post("/api/v1/org/commerce/{kind}", h.HandleOrgCommerceCreate)
	rg.Put("/api/v1/org/commerce/{kind}/{id}", h.HandleOrgCommerceUpdate)
	rg.Delete("/api/v1/org/commerce/{kind}/{id}", h.HandleOrgCommerceDelete)

	// Organizations Enter-org support session (issue #3378 B2) —
	// mints the audited, time-boxed (≤60min) impersonation into a
	// sub-org's OWN console as a support principal in the org's realm
	// (never the owner's identity). Reuses the handover-redemption
	// flow + the #3374/#3385 cookie fix. Writes the audit event;
	// hidden on the parent row (and rejects entering the parent).
	// #3383: canonical `/api/v1/org/organizations/{slug}/enter`; legacy aliased.
	rg.Post("/api/v1/org/organizations/{slug}/enter", h.HandleEnterOrg)
	// naming-guard: alias — legacy Organization path, one-release deprecation.
}
