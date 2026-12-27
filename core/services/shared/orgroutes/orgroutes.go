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

// DefaultURL is the address of the tenant service when TENANT_URL is not set:
// the Service the chart creates
// (products/catalyst/chart/templates/org-services/organization.yaml). Every
// service that asks the tenant service takes its default from here. The chart
// test products/catalyst/chart/tests/tenant-service-default-address.sh compares
// it with the rendered Service.
const DefaultURL = "http://organizations.org-services.svc.cluster.local:8083"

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
