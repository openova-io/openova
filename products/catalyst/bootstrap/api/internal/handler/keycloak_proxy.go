// Package handler — keycloak_proxy.go: the wiring of the user, group and role
// pages and of the Keycloak admin routes (internal/keycloakadmin).
package handler

import (
	"fmt"
	"net/http"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/auth"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/keycloak"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/keycloakadmin"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/orgaccess"
)

func (h *Handler) keycloakAdmin() *keycloakadmin.API {
	return &keycloakadmin.API{
		Known: func(depID string) bool {
			_, ok := h.lookupDeploymentForInfra(depID)
			return ok
		},
		Connect: h.kcAdminClientFor,
		Log:     h.log,
	}
}

// kcAdminClientFor returns the wired Keycloak client with its admin surface, or
// nil and the reason why there is none: the same client the sign-in uses.
func (h *Handler) kcAdminClientFor() (keycloakadmin.Client, error) {
	c, err := h.keycloakClientFor()
	if c == nil {
		return nil, err
	}
	if cli, ok := c.(*keycloak.Client); ok {
		return cli, nil
	}
	return nil, fmt.Errorf("the wired Keycloak client (%T) has no admin surface", c)
}

func (h *Handler) HandleKeycloakUsersSearch(w http.ResponseWriter, r *http.Request) {
	h.keycloakAdmin().UsersSearch(w, r)
}

func (h *Handler) HandleKeycloakGroupsList(w http.ResponseWriter, r *http.Request) {
	h.keycloakAdmin().GroupsList(w, r)
}

func (h *Handler) HandleKeycloakGroupsCreate(w http.ResponseWriter, r *http.Request) {
	h.keycloakAdmin().GroupsCreate(w, r)
}

func (h *Handler) HandleKeycloakGroupsUpdate(w http.ResponseWriter, r *http.Request) {
	h.keycloakAdmin().GroupsUpdate(w, r)
}

func (h *Handler) HandleKeycloakGroupsDelete(w http.ResponseWriter, r *http.Request) {
	h.keycloakAdmin().GroupsDelete(w, r)
}

func (h *Handler) HandleKeycloakRolesList(w http.ResponseWriter, r *http.Request) {
	h.keycloakAdmin().RolesList(w, r)
}

func (h *Handler) HandleKeycloakRoleMembers(w http.ResponseWriter, r *http.Request) {
	h.keycloakAdmin().RoleMembers(w, r)
}

func (h *Handler) HandleKeycloakClientRolesList(w http.ResponseWriter, r *http.Request) {
	h.keycloakAdmin().ClientRolesList(w, r)
}

func (h *Handler) HandleKeycloakAdminRealmRolesList(w http.ResponseWriter, r *http.Request) {
	h.keycloakAdmin().AdminRealmRolesList(w, r)
}

func (h *Handler) HandleKeycloakAdminRoleComposites(w http.ResponseWriter, r *http.Request) {
	h.keycloakAdmin().AdminRoleComposites(w, r)
}

func (h *Handler) HandleKeycloakAdminIdPList(w http.ResponseWriter, r *http.Request) {
	h.keycloakAdmin().AdminIdPList(w, r)
}

func (h *Handler) HandleKeycloakAdminIdPCreate(w http.ResponseWriter, r *http.Request) {
	h.keycloakAdmin().AdminIdPCreate(w, r)
}

func (h *Handler) HandleKeycloakAdminIdPMapperCreate(w http.ResponseWriter, r *http.Request) {
	h.keycloakAdmin().AdminIdPMapperCreate(w, r)
}

func (h *Handler) HandleKeycloakAdminTokenMint(w http.ResponseWriter, r *http.Request) {
	h.keycloakAdmin().AdminTokenMint(w, r)
}

func (h *Handler) HandleKeycloakAdminClientsByClientID(w http.ResponseWriter, r *http.Request) {
	h.keycloakAdmin().AdminClientsByClientID(w, r)
}

func (h *Handler) HandleKeycloakAdminClientServiceAccountRoles(w http.ResponseWriter, r *http.Request) {
	h.keycloakAdmin().AdminClientServiceAccountRoles(w, r)
}

func rbacRequireSovereignAdmin(w http.ResponseWriter, r *http.Request) bool {
	return keycloakadmin.RequireSovereignAdmin(w, r)
}

func kcUnconfiguredDetail(err error) string { return keycloakadmin.UnconfiguredDetail(err) }

// policyModeCallerAuthorized — same authorization shape as
// rbacAssignCallerAuthorized: realm-role check OR custom `tier` claim.
// Conservative-by-default — any unrecognised shape rejects.
func policyModeCallerAuthorized(claims *auth.Claims) bool {
	return orgaccess.HasGrantRole(claims)
}
