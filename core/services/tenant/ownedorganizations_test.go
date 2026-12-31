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
// (TestInternalRoutes_AdmitOnlyBilling holds who is admitted). The path below
// /organizations needs a session, and with one there is no such route.
func TestOwnedOrganizations_ServedOutsideTheGatewaysPrefixes(t *testing.T) {
	var ready atomic.Bool
	ready.Store(true)
	secret := []byte("s")
	served := routes(&handlers.Handler{}, secret, nil, "*", &ready)
	session := "Bearer " + hs256(t, secret, "u1")
	for _, c := range []struct {
		path, authorization string
		want                int
	}{
		{"/internal/users/u1/organizations", "", http.StatusUnauthorized},
		{"/internal/users/u1/organizations", session, http.StatusUnauthorized},
		{"/tenant/internal/users/u1/organizations", "", http.StatusUnauthorized},
		{"/organizations/internal/users/u1", "", http.StatusUnauthorized},
		{"/organizations/internal/users/u1", session, http.StatusNotFound},
	} {
		r := httptest.NewRequest(http.MethodGet, c.path, nil)
		if c.authorization != "" {
			r.Header.Set("Authorization", c.authorization)
		}
		w := httptest.NewRecorder()
		served.ServeHTTP(w, r)
		if w.Code != c.want {
			t.Errorf("GET %s, signed in: %v = %d, want %d", c.path, c.authorization != "", w.Code, c.want)
		}
	}
}
