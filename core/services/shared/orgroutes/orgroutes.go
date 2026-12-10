// Package orgroutes names the routes of the tenant service that another
// service asks, so the caller and the tenant service's own router are held to
// the same paths. The tenant service's main.go mounts only /healthz and
// /tenant/ (core/services/tenant/main.go routes); its router
// (core/services/tenant/handlers/routes.go) serves these two under /tenant/.
// A test of the tenant service, orgroutes_test.go
// TestOrgRoutes_AreMountedByTheTenantService, drives its real routes() at each
// path named here, so a path that the tenant service does not serve fails there.
// These are the router's /tenant/orgs/ routes (handlers/routes.go); a change
// of them that drops either path fails that test before it reaches a caller.
package orgroutes

import (
	"net/url"
	"strings"
)

const (
	// Members lists the members of Organization {id}: user_id and role.
	Members = "/tenant/orgs/{id}/members"
	// Organization is Organization {id}'s record: its subdomain among others.
	Organization = "/tenant/orgs/{id}"
)

// Path is pattern with {id} replaced by the escaped id.
func Path(pattern, id string) string {
	return strings.Replace(pattern, "{id}", url.PathEscape(id), 1)
}
