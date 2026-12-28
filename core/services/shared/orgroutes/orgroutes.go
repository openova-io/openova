// Package orgroutes names the routes of the tenant service that another
// service asks, so the caller and the tenant service's own router are held to
// the same paths. The tenant service's main.go mounts only /healthz and
// /tenant/ (core/services/tenant/main.go routes); its router
// (core/services/tenant/handlers/routes.go) serves these under /tenant/.
// A test of the tenant service, orgroutes_test.go
// TestOrgRoutes_AreMountedByTheTenantService, drives its real routes() at each
// path named here, so a path that the tenant service does not serve fails there.
// These are the router's /tenant/orgs/ routes (handlers/routes.go); a change
// of them that drops one of them fails that test before it reaches a caller.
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
	// OrderCheck (POST) answers whether the caller may place the order in the
	// body for Organization {id}, and whether it can be delivered.
	OrderCheck = "/tenant/orgs/{id}/order-check"
)

// Path is pattern with {id} replaced by the escaped id.
func Path(pattern, id string) string {
	return strings.Replace(pattern, "{id}", url.PathEscape(id), 1)
}
