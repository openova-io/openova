package handlers

import "net/http"

// Routes returns an http.Handler with all provisioning endpoints registered.
func (h *Handler) Routes() http.Handler {
	mux := http.NewServeMux()

	// The provision of an Organization: a member of it, or the superadmin role
	// (provision_reads.go; Serve puts both reads behind the JWT).
	mux.HandleFunc("GET /provisioning/status/{id}", h.GetStatus)
	mux.HandleFunc("GET /provisioning/tenant/{tenantId}", h.GetByTenant)
	// Public — #5205 same-origin readiness proxy for the marketplace funnel
	// completion interstitial (LaunchingStep.svelte). Must be public: it is
	// polled before the customer has any session, from the SAME marketplace
	// origin, replacing the old cross-origin no-cors browser probe that could
	// never read the per-Org console's actual readiness.
	mux.HandleFunc("GET /provisioning/console-ready", h.ConsoleReady)

	// Admin — manual provisioning and listing.
	mux.HandleFunc("POST /provisioning/start", h.Start)
	mux.HandleFunc("GET /provisioning/admin/list", h.List)

	// Day-2 apply endpoints: a verified caller who is owner or admin of the
	// Organization (caller.go; Serve puts them behind the JWT). They mirror the
	// tenant.app_*_requested events and share their Job (IdempotencyKey).
	mux.HandleFunc("POST /provisioning/apps/install", h.ApplyAppInstall)
	mux.HandleFunc("POST /provisioning/apps/uninstall", h.ApplyAppUninstall)

	// Internal — the tenant service asks whether a name is free before it takes
	// an order, with the ordering person's identity.
	mux.HandleFunc("GET "+organizationNamePath+"{slug}", h.CheckOrganizationName)

	// Day-2 jobs — install / uninstall records the console Jobs page renders
	// alongside the initial provision.
	mux.HandleFunc("GET /provisioning/jobs", h.ListJobs)
	// Internal — backing-service pod status used by the tenant service to
	// build the per-tenant "Backing services" view, by its Service name, with
	// its caller's token: the same readers as above. The gateway does not serve
	// it (gateway notServed).
	mux.HandleFunc("GET /provisioning/backing-services", h.GetTenantBackingServices)

	// Internal: what of an Organization is ready at this moment; only the
	// organizations service's projected token is admitted (ready_applications.go).
	mux.HandleFunc(readyApplicationsPath, h.internalOnly(h.InternalReadyApplications))

	return mux
}
