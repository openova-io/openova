package handlers

import (
	"fmt"
	"net/http"
)

// deprecatedAlias wraps a handler registered on a LEGACY route path so the
// response carries RFC-8594 deprecation signalling. #3383 renamed the
// marketplace org-create/list path `POST|GET /tenant/orgs` (exposed by the
// gateway as `/api/tenant/orgs`) to the canonical `/organizations`. The old
// path stays for exactly ONE release so the marketplace SPA keeps working
// across the rename; the removal of these aliases is a checklist row on
// #3383 for next release.
func deprecatedAlias(canonical string, next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Deprecation", "true")
		w.Header().Set("Sunset", "Wed, 01 Jul 2026 00:00:00 GMT")
		if canonical != "" {
			w.Header().Add("Link", fmt.Sprintf("<%s>; rel=\"successor-version\"", canonical))
		}
		next(w, r)
	}
}

// Routes returns an http.Handler with all tenant endpoints registered.
func (h *Handler) Routes() http.Handler {
	mux := http.NewServeMux()

	// Public — slug availability check.
	mux.HandleFunc("GET /tenant/check-slug/{slug}", h.CheckSlug)

	// Authenticated — Organization CRUD (#3383: canonical `/organizations`).
	// The marketplace SPA + console org pages create/list Organizations
	// here; the gateway exposes these as `/api/organizations`.
	mux.HandleFunc("POST /organizations", h.CreateOrg)
	mux.HandleFunc("GET /organizations", h.ListOrgs)
	mux.HandleFunc("GET /organizations/{id}", h.GetOrg)
	mux.HandleFunc("PUT /organizations/{id}", h.UpdateOrg)
	mux.HandleFunc("DELETE /organizations/{id}", h.DeleteOrg)
	// naming-guard: alias — legacy `/tenant/orgs` paths, one-release
	// deprecation (marketplace SPA stays on these until the alias-removal
	// release; each emits a Deprecation/Sunset header).
	mux.HandleFunc("POST /tenant/orgs", deprecatedAlias("/api/organizations", h.CreateOrg))
	mux.HandleFunc("GET /tenant/orgs", deprecatedAlias("/api/organizations", h.ListOrgs))
	mux.HandleFunc("GET /tenant/orgs/{id}", deprecatedAlias("/api/organizations/{id}", h.GetOrg))
	mux.HandleFunc("PUT /tenant/orgs/{id}", deprecatedAlias("/api/organizations/{id}", h.UpdateOrg))
	mux.HandleFunc("DELETE /tenant/orgs/{id}", deprecatedAlias("/api/organizations/{id}", h.DeleteOrg))

	// Authenticated — member management (#3383: canonical `/organizations`).
	mux.HandleFunc("GET /organizations/{id}/members", h.ListMembers)
	mux.HandleFunc("POST /organizations/{id}/members", h.InviteMember)
	mux.HandleFunc("DELETE /organizations/{id}/members/{userId}", h.RemoveMember)
	mux.HandleFunc("GET /organizations/{id}/environments", h.ListEnvironments)

	// Authenticated — day-2 app install/uninstall.
	mux.HandleFunc("POST /organizations/{id}/apps", h.InstallApp)
	mux.HandleFunc("DELETE /organizations/{id}/apps/{slug}", h.UninstallApp)
	// Preview: what data will be purged vs retained before an uninstall. Feeds
	// the console's confirm modal so the user sees exactly what they're
	// about to lose before clicking through.
	mux.HandleFunc("GET /organizations/{id}/apps/{slug}/uninstall-preview", h.UninstallPreview)

	// Authenticated — backing-service inventory per Organization (databases,
	// caches). Metadata comes from the catalog; pod status is proxied from
	// provisioning.
	mux.HandleFunc("GET /organizations/{id}/backing-services", h.ListBackingServices)

	// Authenticated — live runtime state per installed application (#5451).
	// The Apps list records what was purchased; this reports whether it
	// actually serves, so the console can stop badging dead apps INSTALLED.
	mux.HandleFunc("GET /organizations/{id}/app-statuses", h.ListAppStatuses)

	// naming-guard: alias — legacy `/tenant/orgs/{id}/...` sub-resource paths,
	// one-release deprecation. #3383 renamed the member / app / backing-service
	// sub-resources to the canonical `/organizations/{id}/...` block above; the
	// aliases stay for exactly one release so any consumer still pinned to the
	// old path keeps working (each emits a Deprecation/Sunset header). Removal
	// is a checklist row on #3383.
	mux.HandleFunc("GET /tenant/orgs/{id}/members", deprecatedAlias("/api/organizations/{id}/members", h.ListMembers))
	// The alias of the invitation had no caller left; it is retired in exchange for
	// the list of the Environments above (ACC-671): the storefront back end keeps
	// its number of routes.
	mux.HandleFunc("DELETE /tenant/orgs/{id}/members/{userId}", deprecatedAlias("/api/organizations/{id}/members/{userId}", h.RemoveMember))
	mux.HandleFunc("POST /tenant/orgs/{id}/apps", deprecatedAlias("/api/organizations/{id}/apps", h.InstallApp))
	// Asked by billing with the customer's own token before it debits a change of
	// a running Organization; it writes nothing (order_change.go). The alias of the
	// uninstall preview had no caller left and is retired in exchange (BSS-620).
	mux.HandleFunc("POST /tenant/orgs/{id}/order-check", h.OrderCheck)
	// The backing-services alias had no caller left; it is retired in exchange
	// for the owned-organizations route below (BSS-623): the storefront back
	// end keeps its number of routes.

	// Internal — service-to-service routes. The gateway answers 404 to an
	// internal path, and inside the cluster internalOnly admits only the
	// projected service-account token of billing, their one caller
	// (internal_caller.go). The mount carries the check, so a route added here
	// has it too.
	internal := http.NewServeMux()
	mux.Handle("/tenant/internal/", h.internalOnly(internal))
	// Used by billing to enrich order.placed events with the tenant's
	// subdomain (issue #105).
	internal.HandleFunc("GET /tenant/internal/tenants/{id}/subdomain", h.InternalGetSubdomain)
	// TBD-V27 (#2042) — provisioning consumer reads per-app configSchema
	// values (Tenant.AppConfigs) here so dispatchOrderPlaced can attach
	// them to order.placed events; without this the customer-picked
	// replicas/disk_gb/backups_enabled values were dropped between the
	// store (PR #2043) and the rendered manifest.
	internal.HandleFunc("GET /tenant/internal/tenants/{id}/app-configs", h.InternalGetAppConfigs)
	// #4956 — billing calls this after a checkout settles (credit-only or
	// Stripe webhook) to launch a DEFERRED (pending_payment) funnel Org. Only
	// billing's token is admitted, so nobody else can launch an Org and skip
	// its payment. Idempotent.
	internal.HandleFunc("POST /tenant/internal/tenants/{id}/launch", h.InternalLaunchTenant)
	// Billing asks these before it pays an order back (BSS-629): what a
	// confirmation shows, and the closure itself. Idempotent.
	internal.HandleFunc("GET /tenant/internal/tenants/{id}/close-unlaunched", h.InternalUnlaunched)
	internal.HandleFunc("POST /tenant/internal/tenants/{id}/close-unlaunched", h.InternalCloseUnlaunched)
	internal.HandleFunc("GET /tenant/internal/tenants/{id}/orders/{order}/withdraw", h.InternalChangeOutcome)
	internal.HandleFunc("POST /tenant/internal/tenants/{id}/orders/{order}/withdraw", h.InternalWithdrawChange)
	// Billing asks this before it erases a customer (BSS-623). The path lies
	// outside the prefixes the gateway forwards; the caller check is the same.
	mux.Handle("GET /internal/users/{id}/organizations", h.internalOnly(http.HandlerFunc(h.InternalListOwnedOrganizations)))

	// Admin — tenant management (superadmin only).
	mux.HandleFunc("GET /tenant/admin/tenants", h.AdminListTenants)
	mux.HandleFunc("GET /tenant/admin/tenants/{id}", h.AdminGetTenant)
	mux.HandleFunc("GET /tenant/admin/tenants/{id}/backing-services", h.AdminListBackingServices)
	mux.HandleFunc("PUT /tenant/admin/tenants/{id}/status", h.AdminUpdateStatus)
	mux.HandleFunc("DELETE /tenant/admin/tenants/{id}", h.AdminDeleteTenant)
	// The alias DELETE /tenant/orgs/{id}/apps/{slug} had no caller left and is
	// retired in exchange (SVC-641).
	mux.HandleFunc("GET /tenant/admin/move-rehearsal", h.AdminMoveRehearsal)

	return mux
}
