// keycloak_proxy_test.go — what the handler tests share of the Keycloak
// administration. Its own tests lie in internal/keycloakadmin.
package handler

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/auth"
)

// registerKCAdminProxyRoutes mirrors the production wiring in
// cmd/api/main.go for the Fix #104 admin proxy endpoints. Tests build
// their own chi router so the catalyst-api auth middleware (which
// would block unauth'd test requests) is bypassed.
func registerKCAdminProxyRoutes(r chi.Router, h *Handler) {
	r.Get("/api/v1/sovereigns/{id}/keycloak/admin/realms/{realm}/roles", h.HandleKeycloakAdminRealmRolesList)
	r.Get("/api/v1/sovereigns/{id}/keycloak/admin/realms/{realm}/roles/{role}/composites", h.HandleKeycloakAdminRoleComposites)
	r.Get("/api/v1/sovereigns/{id}/keycloak/admin/realms/{realm}/identity-provider/instances", h.HandleKeycloakAdminIdPList)
	r.Post("/api/v1/sovereigns/{id}/keycloak/admin/realms/{realm}/identity-provider/instances", h.HandleKeycloakAdminIdPCreate)
	r.Post("/api/v1/sovereigns/{id}/keycloak/admin/realms/{realm}/identity-provider/instances/{alias}/mappers", h.HandleKeycloakAdminIdPMapperCreate)
	r.Post("/api/v1/sovereigns/{id}/keycloak/admin/realms/{realm}/protocol/openid-connect/token", h.HandleKeycloakAdminTokenMint)
	r.Get("/api/v1/sovereigns/{id}/keycloak/admin/realms/{realm}/clients", h.HandleKeycloakAdminClientsByClientID)
	r.Get("/api/v1/sovereigns/{id}/keycloak/admin/realms/{realm}/clients/{client}/service-account-user/role-mappings/realm", h.HandleKeycloakAdminClientServiceAccountRoles)
}

func reqWithClaims(method, path string, body string, claims *auth.Claims) *http.Request {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	if claims != nil {
		ctx := context.WithValue(req.Context(), auth.ClaimsKey, claims)
		req = req.WithContext(ctx)
	}
	return req
}

// adminClaims returns claims that pass both the tier-admin gate
// (rbacAssignCallerAuthorized) and the sovereign-admin gate
// (policyModeCallerAuthorized).
func adminClaims() *auth.Claims {
	return &auth.Claims{Tier: "admin"}
}

// developerClaims pass NEITHER gate — used to exercise 403 paths.
func developerClaims() *auth.Claims {
	return &auth.Claims{Tier: "developer"}
}
