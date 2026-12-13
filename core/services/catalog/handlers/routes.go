package handlers

import "net/http"

// Routes returns an http.Handler with all catalog endpoints registered.
func (h *Handler) Routes() http.Handler {
	mux := http.NewServeMux()

	// Public — read-only catalog browsing.
	mux.HandleFunc("GET /catalog/apps", h.ListApps)
	mux.HandleFunc("GET /catalog/apps/search", h.SearchApps)
	mux.HandleFunc("GET /catalog/apps/{slug}", h.GetApp)
	mux.HandleFunc("GET /catalog/industries", h.ListIndustries)
	mux.HandleFunc("GET /catalog/bundles", h.ListBundles)
	mux.HandleFunc("GET /catalog/bundles/{slug}", h.GetBundle)
	// #4525 — the Sovereign's REAL configured regions (CATALYST_CONFIGURED_REGIONS)
	// so the marketplace BCP picker never offers a region the Sovereign
	// cannot honor. Public, read-only — same tier as /catalog/apps.
	mux.HandleFunc("GET /catalog/regions", h.ListRegions)

	// Admin — mutating operations (require superadmin JWT).
	mux.HandleFunc("POST /catalog/admin/apps", h.CreateApp)
	mux.HandleFunc("PUT /catalog/admin/apps/{id}", h.UpdateApp)
	// #710 wave 2: Sovereign-console operator's per-app publish toggle.
	// Slug-keyed because the Sovereign console renders rows by slug, not
	// internal Mongo _id — saves a round-trip to look up the id.
	mux.HandleFunc("PATCH /catalog/admin/apps/{slug}/publish", h.SetAppPublished)
	mux.HandleFunc("DELETE /catalog/admin/apps/{id}", h.DeleteApp)
	mux.HandleFunc("POST /catalog/admin/industries", h.CreateIndustry)
	mux.HandleFunc("PUT /catalog/admin/industries/{id}", h.UpdateIndustry)
	mux.HandleFunc("DELETE /catalog/admin/industries/{id}", h.DeleteIndustry)
	mux.HandleFunc("POST /catalog/admin/bundles", h.CreateBundle)
	mux.HandleFunc("PUT /catalog/admin/bundles/{id}", h.UpdateBundle)
	mux.HandleFunc("DELETE /catalog/admin/bundles/{id}", h.DeleteBundle)

	return mux
}
