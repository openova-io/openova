// Package orgsignin is the one place that says whether an Organization has a
// sign-in of its own (a Keycloak in its own namespace) and where it answers.
//
// The organization controller installs it, catalyst-api writes its address into
// the settings of the Applications that sign their users in there, and the
// application controller holds such an Application back until it is ready. All
// read the rule here, so an Application can never be pointed at a sign-in
// nobody installs. The Organization's realm in the Sovereign's Keycloak
// (ADR-0050) is another thing: status.perOrgRealm names it.
//
// The rule is the Organization's own identity, never who created it: every
// Organization with a tenant id has one, whether the console's form or a paid
// storefront order made it. The Organization the Sovereign makes for its own
// control plane carries no tenant id and signs in at the Sovereign's Keycloak.
package orgsignin

import "strings"

const (
	// TenantIDLabel carries the Organization's id. Every maker of a customer's
	// Organization writes it, and the sign-in release needs it.
	TenantIDLabel = "openova.io/tenant-id"

	// Release is the HelmRelease of the sign-in, in the Organization's
	// namespace of its home region.
	Release = "bp-keycloak"
)

// Own reports whether the Organization with these labels has a sign-in of its
// own, and gives its tenant id.
func Own(labels map[string]string) (tenantID string, ok bool) {
	tenantID = strings.TrimSpace(labels[TenantIDLabel])
	return tenantID, tenantID != ""
}

// Pool is the DNS zone the sign-in's host lies in: the zone the Organization
// was given (spec.tenantPublic.parentDomain), else the Sovereign it names
// (spec.sovereignRef), else the Sovereign it runs on.
func Pool(parentDomain, sovereignRef, sovereignFQDN string) string {
	for _, zone := range []string{parentDomain, sovereignRef, sovereignFQDN} {
		if zone = strings.TrimSpace(zone); zone != "" {
			return zone
		}
	}
	return ""
}

// Issuer is the address the sign-in issues its tokens under, "" when the slug
// or the zone is unknown.
func Issuer(slug, pool string) string {
	if slug == "" || pool == "" {
		return ""
	}
	return "https://keycloak." + slug + "." + pool + "/realms/org-" + slug
}

// RealmCharts are the charts of the catalog that sign their users in at the
// Organization's realm, which the application controller hands them as
// openova.identity. A Blueprint's own word, spec.sso.realm, does not decide:
// Blueprints name the Organization's realm there whose charts sign in
// elsewhere. catalyst-api's test
// TestRealmChartsAreTheChartsThatReadTheRealm holds the list equal to the
// catalog.
var RealmCharts = map[string]bool{
	"bp-wordpress-tenant": true,
	"bp-librechat":        true,
	"bp-cortex":           true,
	"bp-fingate":          true,
}
