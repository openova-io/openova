package main

import (
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/openova-io/openova/core/services/tenant/handlers"
)

// Billing asks without a session which Organizations a person owns (BSS-623).
// The route is served, and not below /tenant/ or /organizations, the two
// prefixes the gateway forwards here for every signed-in user. No reviewer is
// wired, so the caller check answers 401 on the served route, never a 404
// (TestInternalRoutes_AdmitOnlyBilling holds who is admitted).
func TestOwnedOrganizations_ServedOutsideTheGatewaysPrefixes(t *testing.T) {
	var ready atomic.Bool
	ready.Store(true)
	served := routes(&handlers.Handler{}, []byte("s"), nil, "*", &ready)
	for path, want := range map[string]int{
		"/internal/users/u1/organizations":        http.StatusUnauthorized,
		"/tenant/internal/users/u1/organizations": http.StatusUnauthorized,
		"/organizations/internal/users/u1":        http.StatusNotFound,
	} {
		w := httptest.NewRecorder()
		served.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
		if w.Code != want {
			t.Errorf("GET %s = %d, want %d", path, w.Code, want)
		}
	}
}
