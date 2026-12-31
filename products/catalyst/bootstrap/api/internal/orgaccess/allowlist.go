package orgaccess

import (
	"net/http"
	"regexp"
	"strings"
)

// orgSafePathPrefixes is the DENY-BY-DEFAULT allowlist: the ONLY API path
// prefixes an Org-scoped customer session may reach. Everything else under
// the RequireSession group (deployments + deployment-stream, the whole-
// cluster /sovereigns/{id}/k8s estate, BSS/billing/commerce, parent-domains,
// the cross-org organizations directory, sovereign settings) is 403'd.
//
// Deny-by-default is the secure posture for a privilege-escalation fix: a
// new sovereign-admin endpoint added later is locked to customers by
// default and must be EXPLICITLY allowlisted here to reach an Org session —
// the inverse of an allow-by-default block-list, which silently re-leaks on
// every new route. Each entry below is an Org-OWN surface:
//
//   - /api/v1/whoami            — identity + scope (the SPA bootstrap)
//   - /api/v1/auth/             — login/logout/session lifecycle
//   - /api/v1/tenant/discover   — host → Organization bootstrap (public anyway)
//   - /api/v1/org/users         — the Org's OWN users (scoped by X-Tenant-Host)
//   - /api/v1/org/roles         — the Org's OWN role assignments
//   - /api/v1/org/settings      — the Org's OWN settings (a change: its owners)
//   - /api/v1/org/apps          — the Org's OWN application estate
//   - /api/v1/org/applications  — alias of the above
//   - /api/v1/org/self          — the Org's identity card
//   - /api/v1/org/compliance    — the Org's OWN posture (scope forced to it)
//   - /api/v1/org/change-proposals, /machine-test-runs — a PR on the Org's OWN repository; a test run under a TestScope of the Org's OWN namespace (Org from the claim)
//   - /api/v1/catalog           — the read-only blueprint catalog (browse)
//   - /api/v1/sovereign/self    — self-discovery (deployment id + FQDN) the
//     SovereignConsoleLayout + Apps page bootstrap read; carries no per-org secrets.
//   - /api/v1/sovereign/apps    — the Apps grid feed. This is the blueprint
//     CATALOG + per-app install status + launch URL (NOT another Org's
//     secrets/resources); the Org console needs it to render its Apps page
//     incl. the agenity Open link. A true per-Org apps PROJECTION (filtering
//     to the Org's own namespaces + vClusters) is the #4113 follow-up.
//   - /catalyst/v1/catalog/     — the per-Blueprint instances drill-down feed
//     (getApplicationInstances). The customer
//     console's AppDetail / Instances section lists a
//     Blueprint's installed instances here. The
//     handler (HandleListBlueprintInstances) FORCES
//     the org filter to the caller's OWN Org for an
//     Org-scoped session and 403s an explicit
//     cross-Org query, so the allowlist entry never
//     leaks another Org's estate (#4937).
//   - /catalyst/v1/apps/instances — the self-service install seam
//     (createApplicationInstance). HandleCreateInstance
//     FORCES the target Org to the caller's OWN Org for
//     an Org-scoped session (a customer can never
//     create outside its own Org) and drops the
//     Sovereign-tier gate for that confined case (#4937).
//
// NOTE: BSS / billing / commerce / consumption / organizations-directory /
// the deployments API / the whole-cluster /sovereigns/{id}/k8s estate /
// parent-domains are Sovereign-WIDE operator surfaces (some despite an
// `/org/` path prefix) — they are intentionally NOT allowlisted and 403 for
// an Org session.
var orgSafePathPrefixes = []string{
	"/api/v1/whoami",
	"/api/v1/auth/",
	"/api/v1/tenant/discover",
	"/api/v1/org/users",
	"/api/v1/org/roles",
	"/api/v1/org/settings",
	"/api/v1/org/apps",
	"/api/v1/org/applications",
	"/api/v1/org/self",
	"/api/v1/org/compliance",
	"/api/v1/org/change-proposals",
	"/api/v1/org/machine-test-runs",
	"/api/v1/catalog",
	"/api/v1/sovereign/self",
	"/api/v1/sovereign/apps",
	// #4937 — self-service app list + install for a customer's OWN Org.
	// Both handlers below server-side-confine an Org-scoped session to its
	// own Org, so these entries can never span Orgs (see handler comments).
	"/catalyst/v1/catalog/",
	"/catalyst/v1/apps/instances",
}

// PathIsOrgSafe reports whether the request path is on the Org-scoped
// allowlist. Matches an exact path or a path under an allowlisted prefix.
func PathIsOrgSafe(p string) bool {
	for _, pre := range orgSafePathPrefixes {
		if p == pre || strings.HasPrefix(p, strings.TrimSuffix(pre, "/")+"/") {
			return true
		}
	}
	return false
}

// orgSafeExactReadPaths is the METHOD-AWARE, EXACT-PATH half of the allowlist:
// collections whose READ is an Org-OWN surface while every WRITE on the same
// path — and every SUB-path — stays Sovereign-only.
//
//   - /api/v1/organizations — the Organization directory. The console's
//     `listOrganizations()` reads it for the SUB-ORG rows that populate the
//     install wizard's target-Org select; without it a per-Org console cannot
//     name the Organization it is scoped to (#6081, UAT row 218).
//     HandleListOrganizations confines an Org-scoped caller to its own row via
//     orgScopeForRequest, so this entry cannot span Orgs — the same
//     server-side-confinement contract the #4937 entries above rely on.
//
// WHY A SEPARATE LIST INSTEAD OF A PREFIX ENTRY. orgSafePathPrefixes is
// prefix-matched and method-blind, and this path's siblings are the most
// destructive routes on the Organization API: POST /api/v1/organizations
// (create), DELETE /api/v1/organizations/{id} (delete) and POST
// .../{id}/reconcile. A prefix entry would hand every customer session all
// three. org_scope_test.go's wipe test states the rule from the other
// direction — the guard "must not become method-sensitive in a way that lets a
// write through on a path whose reads are denied". Admitting a read on a path
// whose writes stay denied is the inverse of that, and it is deliberately
// narrow: exact path only (no {id} detail route) and read methods only.
var orgSafeExactReadPaths = []string{
	"/api/v1/organizations",
}

// orgSafeReadPatterns is the METHOD-AWARE, PATTERN half of the allowlist
// for read-only, deployment-addressed surfaces whose handler confines an
// Org-scoped session server-side. Read methods only, anchored patterns
// only — a sibling path or a write on the same path stays denied.
//
//   - /api/v1/sovereigns/{id}/console-ui/sidebar-entries — the MERGED
//     console left-menu (EPIC #6723 lane C). Blueprint-sourced entries
//     (bp-agenity's spec.consoleUI) are not Organization-specific and the
//     Org console renders them exactly as the former static Agenity row;
//     HandleConsoleUISidebarEntries FORCES an Org-scoped session to
//     source=blueprint, so the Sovereign-level Application candidates
//     (app:<name>, which name Applications from every Organization) never
//     reach it. The sibling …/sidebar-overrides (the sovereign-admin's
//     mapping store) is NOT matched by this pattern and stays denied.
//   - /api/v1/refs/{organizations,organizations/{org}/environments,regions}
//     — the install dialog's option lists (ADR-0015 D4). The handlers
//     confine an Org-scoped session to its OWN Organization (list filter /
//     403 forbidden-cross-org); the region registry is not Org-specific.
//   - /catalyst/v1/apps/{id}/launch-url — the address the console opens for an
//     application, the agent workspace of the menu included — and
//     /catalyst/v1/apps/{id}/endpoints, the list of its addresses. Both handlers
//     look the id up in the caller's own Organization namespace only, answer 404
//     for everything else and name no address outside the Organization's domain.
var orgSafeReadPatterns = []*regexp.Regexp{
	regexp.MustCompile(`^/catalyst/v1/apps/[^/]+/(launch-url|endpoints)$`),
	regexp.MustCompile(`^/api/v1/sovereigns/[^/]+/console-ui/sidebar-entries$`),
	regexp.MustCompile(`^/api/v1/refs/(organizations|organizations/[^/]+/environments|regions)$`),
}

// RequestIsOrgSafe is the guard's verdict for one request. The method-blind
// prefix allowlist is consulted first and unchanged; the exact-path and
// pattern read allowlists apply to GET/HEAD only.
func RequestIsOrgSafe(method, p string) bool {
	if PathIsOrgSafe(p) {
		return true
	}
	if method != http.MethodGet && method != http.MethodHead {
		return false
	}
	for _, re := range orgSafeReadPatterns {
		if re.MatchString(p) {
			return true
		}
	}
	for _, exact := range orgSafeExactReadPaths {
		if p == exact {
			return true
		}
	}
	return false
}
