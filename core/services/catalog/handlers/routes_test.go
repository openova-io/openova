package handlers

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

// Plans and add-ons are not catalog data: prices and packages come from the
// published offer, so the catalog serves no plan or add-on endpoint, public
// or admin. Every kept route must still resolve to its own pattern, so a
// deleted or shadowed kept route is caught as well as a re-added plan route.
func TestRoutes_NoPlanOrAddOnEndpoints(t *testing.T) {
	mux, ok := (&Handler{}).Routes().(*http.ServeMux)
	if !ok {
		t.Fatalf("Routes() returned %T, want *http.ServeMux", (&Handler{}).Routes())
	}
	pattern := func(method, path string) string {
		_, p := mux.Handler(httptest.NewRequest(method, path, nil))
		return p
	}

	// Every kept route, with the pattern that must serve it.
	for _, tc := range []struct{ method, path, want string }{
		{http.MethodGet, "/catalog/apps", "GET /catalog/apps"},
		{http.MethodGet, "/catalog/apps/search", "GET /catalog/apps/search"},
		{http.MethodGet, "/catalog/apps/wordpress", "GET /catalog/apps/{slug}"},
		{http.MethodGet, "/catalog/industries", "GET /catalog/industries"},
		{http.MethodGet, "/catalog/bundles", "GET /catalog/bundles"},
		{http.MethodGet, "/catalog/bundles/b1", "GET /catalog/bundles/{slug}"},
		{http.MethodGet, "/catalog/regions", "GET /catalog/regions"},
		{http.MethodPost, "/catalog/admin/apps", "POST /catalog/admin/apps"},
		{http.MethodPut, "/catalog/admin/apps/a1", "PUT /catalog/admin/apps/{id}"},
		{http.MethodPatch, "/catalog/admin/apps/wordpress/publish", "PATCH /catalog/admin/apps/{slug}/publish"},
		{http.MethodDelete, "/catalog/admin/apps/a1", "DELETE /catalog/admin/apps/{id}"},
		{http.MethodPost, "/catalog/admin/industries", "POST /catalog/admin/industries"},
		{http.MethodPut, "/catalog/admin/industries/i1", "PUT /catalog/admin/industries/{id}"},
		{http.MethodDelete, "/catalog/admin/industries/i1", "DELETE /catalog/admin/industries/{id}"},
		{http.MethodPost, "/catalog/admin/bundles", "POST /catalog/admin/bundles"},
		{http.MethodPut, "/catalog/admin/bundles/b1", "PUT /catalog/admin/bundles/{id}"},
		{http.MethodDelete, "/catalog/admin/bundles/b1", "DELETE /catalog/admin/bundles/{id}"},
	} {
		if p := pattern(tc.method, tc.path); p != tc.want {
			t.Errorf("%s %s matches route %q, want %q", tc.method, tc.path, p, tc.want)
		}
	}

	// No plan or add-on path, nor a sub-path of one, is served under any
	// method: the mux answers 404, never 405 (a 405 means the path is still
	// registered under another method).
	for _, path := range []string{
		"/catalog/plans", "/catalog/plans/p1",
		"/catalog/addons", "/catalog/addons/a1",
		"/catalog/admin/plans", "/catalog/admin/plans/p1",
		"/catalog/admin/addons", "/catalog/admin/addons/a1",
	} {
		for _, method := range []string{http.MethodGet, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete} {
			if p := pattern(method, path); p != "" {
				t.Errorf("%s %s matches route %q, want no plan or add-on endpoint", method, path, p)
				continue
			}
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, httptest.NewRequest(method, path, nil))
			if rec.Code != http.StatusNotFound {
				t.Errorf("%s %s answers %d, want %d", method, path, rec.Code, http.StatusNotFound)
			}
		}
	}
}
