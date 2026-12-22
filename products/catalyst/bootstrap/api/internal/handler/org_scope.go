// org_scope.go — request-host → Organization scope resolution + the
// authorization guard that confines an Org-scoped session to its OWN
// Organization (issue #4110).
//
// THE BUG this file closes (live on omantel.biz dep 4635277cae4ffed9,
// 2026-06-22): a customer (demo@openova.io) PIN-authenticating on their
// Org pool-domain console (console.demo.omani.homes) was minted the SAME
// sovereign-admin session the operator gets on console.omantel.biz.
// pinSessionAuthority() derived the tier purely from /sovereign-admins
// group membership in the SOVEREIGN realm and NEVER consulted the request
// host, so a session minted on an Org host carried full god-mode:
// provisioning wizard, the Sovereign's own deployment-stream, every Org,
// the whole cloud view, sovereign DNS / parent-domain / BSS settings.
//
// The fix has two halves, both in this file:
//
//  1. resolveOrgScope(r) — resolves the request host against the tenant
//     registry. When the host is a registered tenant_kind=org console
//     (e.g. console.demo.omani.homes → org-demo), the session minted on
//     that host MUST be Org-scoped: a non-sovereign tier + the org slug,
//     NEVER catalyst-admin/sovereign-admin. HandlePinVerify consumes this
//     to stamp the JWT (org + tier) at mint time.
//
//  2. OrgScopeGuard / claimsAreOrgScoped(claims) — the authorization guard.
//     A session whose JWT carries the org-scoped tier is a customer; it is
//     FORBIDDEN (deny-by-default outside orgSafePathPrefixes) from the
//     sovereign-admin + cross-org surfaces (the deployments API, parent-
//     domains, the all-orgs directory, sovereign settings, the whole-cluster
//     estate). Enforced as middleware on the RequireSession group so the API
//     returns 403 even if the SPA is bypassed — defense in depth, not
//     UI-only hiding.
//
// Why the request host is the trust anchor: catalyst-api sits behind the
// Cilium Gateway which sets X-Forwarded-Host to the real browser host. A
// browser on console.demo.omani.homes can only ever send that host (the
// gateway routes the Org console host to this same catalyst-api). The PIN
// itself proves inbox control, but the HOST proves WHICH console door the
// customer walked through — and an Org door must never open onto the
// Sovereign estate.

package handler

import (
	"net/http"
	"regexp"
	"strings"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/auth"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/store"
)

// orgScopedTier is the tier stamped on an Org-scoped PIN session. It is
// deliberately NOT one of the sovereign tiers (viewer/developer/operator/
// admin/owner consumed by the sovereign-admin RBAC gates): an Org owner is
// the top of THEIR org, but holds zero authority over the Sovereign. The
// console reads tier=org-admin to render the scoped chrome; the API gate
// (requireNotOrgScoped) reads it to 403 sovereign endpoints.
//
// Single source of truth: aliases auth.OrgScopedTier so the middleware's
// owner-stamp guard (auth.stampSovereignOperatorClaim) and this package
// agree on the exact marker string.
const orgScopedTier = auth.OrgScopedTier

// orgScopedRealmRole mirrors orgScopedTier in the realm_access.roles list
// so the SPA's role-chip projection has something to show without ever
// emitting catalyst-admin/catalyst-owner (which would light up the
// sovereign nav). It is intentionally a NON-catalyst role name so no
// existing sovereign-admin gate (which matches catalyst-*/sovereign-*)
// ever accepts it.
const orgScopedRealmRole = "org-admin"

// orgScope is the resolved Org identity for a request host.
type orgScope struct {
	// Org is the Organization slug (e.g. "demo"). Stamped as the JWT `org`
	// claim so downstream Org-scoped handlers (org_users.go etc.) and the
	// console scope to this Org.
	Org string
	// TenantID is the opaque tenant id from the registry.
	TenantID string
	// Namespace is the Org's Kubernetes namespace from the registry
	// (TenantRegistration.OrganizationNamespace, the real `org-<uuid>` for a
	// free-subdomain Org). Empty when the registry row carries none; callers
	// then fall back to slugging the Org slug (#4937 uses it to confine the
	// per-Blueprint instances listing to the caller's own namespace).
	Namespace string
	// Host is the resolved (lowercased, port-stripped) request host.
	Host string
}

// resolveOrgScope reports whether the request arrived on a registered
// Organization console host (tenant_kind=org) and, if so, returns the Org
// scope. The second return is false for the Sovereign's own front door
// (console.<sov-fqdn>) or any host the registry does not know — those keep
// the existing sovereign-admin resolution path.
//
// Resolution:
//  1. requestHost(r) — the real browser host via X-Forwarded-Host.
//  2. tenant registry lookup. A tenant_kind=org match → Org scope.
//
// A host that is NOT in the registry, OR is registered as tenant_kind=otech
// (the Sovereign's own console), is NOT Org-scoped.
func (h *Handler) resolveOrgScope(r *http.Request) (orgScope, bool) {
	if h == nil || h.tenants == nil {
		return orgScope{}, false
	}
	host := requestHost(r)
	if host == "" {
		return orgScope{}, false
	}
	t, ok := h.tenants.Get(host)
	if !ok || t.TenantKind != store.TenantKindOrg {
		return orgScope{}, false
	}
	// The Org slug is the first label of the console host
	// (console.<slug>.<zone>). Fall back to the tenant id when the host
	// shape is unusual so the claim is never empty.
	slug := orgSlugFromHost(host)
	if slug == "" {
		slug = t.TenantID
	}
	return orgScope{
		Org:       slug,
		TenantID:  t.TenantID,
		Namespace: strings.TrimSpace(t.OrganizationNamespace),
		Host:      host,
	}, true
}

// orgSlugFromHost extracts the Org slug from a console host. For
// "console.demo.omani.homes" it returns "demo" (the label after the
// leading service label). Returns "" when the host has no recognisable
// service label or too few labels to carry a slug.
func orgSlugFromHost(host string) string {
	host = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(host)), ".")
	labels := strings.Split(host, ".")
	if len(labels) < 3 {
		return ""
	}
	switch labels[0] {
	case "console", "api", "marketplace", "auth":
		return labels[1]
	}
	return ""
}

// claimsAreOrgScoped reports whether a session is confined to a single
// Organization (a customer session minted on an Org console host). Such a
// session must never reach the Sovereign-admin or other-org surfaces.
//
// The marker is the dedicated tier value (orgScopedTier) carried in the
// JWT. It is a single, unambiguous discriminant that survives the JWT
// round-trip (the generic auth.Claims has no bool-marker field, but Tier
// is a first-class claim already validated end-to-end). An Org-scoped
// session ALWAYS carries tier=org-admin AND a non-empty Org.
//
// An agent token (claim typ "agent", internal/agenttoken) is confined the
// same way, to the Organization of its org_id claim, whatever its tier.
func claimsAreOrgScoped(claims *auth.Claims) bool {
	return auth.ClaimsAreOrgScoped(claims)
}

// orgScopeMismatch is the one sentence of the 403 org-scope-mismatch that a
// session of one Organization gets on the console host of another.
const orgScopeMismatch = "this Organization session may only access its own Organization"

// orgScopeForRequest returns the Organization slug a request is confined to,
// and whether it is confined at all, by OrgScopeGuard's trust model (#4110,
// #4937). The console host of an Organization (resolveOrgScope) confines any
// session to that Organization, a stale sovereign-admin cookie included; a
// session of an Organization (claimsAreOrgScoped) is confined to its own when
// the host names none. A session of one Organization on the host of another
// is refused (orgScopeOf), as ResolveOrganization binds them: it gets
// ("", true), so no caller answers for any Organization, and the guard 403s
// it first. A sovereign-admin session off an Organization host gets
// ("", false) and keeps its reach. The slug is lower-cased and trimmed.
func (h *Handler) orgScopeForRequest(r *http.Request) (string, bool) {
	org, scoped, _ := orgScopeOf(h, r)
	return org, scoped
}

// orgScopeOf is orgScopeForRequest with the refusal: refused when the session
// is one of an Organization and the host names another, or either is empty.
func orgScopeOf(h *Handler, r *http.Request) (org string, scoped, refused bool) {
	claims := auth.ClaimsFromContext(r.Context())
	session := claimsAreOrgScoped(claims)
	if sc, ok := h.resolveOrgScope(r); ok {
		org = strings.ToLower(strings.TrimSpace(sc.Org))
		if session && (org == "" || org != strings.ToLower(strings.TrimSpace(claims.Org))) {
			return "", true, true
		}
		return org, true, false
	}
	if session {
		return strings.ToLower(strings.TrimSpace(claims.Org)), true, false
	}
	return "", false, false
}

// orgNamespaceForRequest resolves the caller's OWN Organization Kubernetes
// namespace (the `org-<uuid>` a free-subdomain Org lives in, or the slugged
// Org slug for a namespace-named Org) from the request HOST via the tenant
// registry. It returns "" when the request is not Org-scoped by host, or
// when no namespace can be resolved — the caller then falls back to a
// slug-label filter rather than widening the query.
//
// This is what lets HandleListBlueprintInstances confine an Org-scoped
// customer to its own namespace (Kubernetes-authoritative), which is robust
// to the `catalyst.openova.io/organization` label convention differing
// across install paths (slug on the sovereign/create-instance path vs. the
// real `org-<uuid>` on the /org/applications install path). Mirrors the
// namespace resolution HandleOrgApplications already uses (#4113/#4937).
func (h *Handler) orgNamespaceForRequest(r *http.Request) string {
	sc, ok := h.resolveOrgScope(r)
	if !ok {
		return ""
	}
	if ns := strings.TrimSpace(sc.Namespace); ns != "" {
		return orgNamespace(ns)
	}
	if slug := strings.TrimSpace(sc.Org); slug != "" {
		return orgNamespace(slug)
	}
	return ""
}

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
//   - /api/v1/tenant/discover   — host→tenant bootstrap (public anyway)
//   - /api/v1/org/users         — the Org's OWN users (scoped by X-Tenant-Host)
//   - /api/v1/org/roles         — the Org's OWN role assignments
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

// pathIsOrgSafe reports whether the request path is on the Org-scoped
// allowlist. Matches an exact path or a path under an allowlisted prefix.
func pathIsOrgSafe(p string) bool {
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
//     console left-menu (EPIC #6723 lane C). HandleConsoleUISidebarEntries
//     FORCES an Org-scoped session to source=blueprint, so no app:<name>
//     entry of another Organization reaches it. The sibling
//     …/sidebar-overrides (the sovereign-admin's store) stays denied.
//   - /api/v1/refs/{organizations,organizations/{org}/environments,regions}
//     — the install dialog's option lists (ADR-0015 D4). The handlers
//     confine an Org-scoped session to its OWN Organization (list filter /
//     403 forbidden-cross-org); the region registry is not Org-specific.
var orgSafeReadPatterns = []*regexp.Regexp{
	regexp.MustCompile(`^/api/v1/sovereigns/[^/]+/console-ui/sidebar-entries$`),
	regexp.MustCompile(`^/api/v1/refs/(organizations|organizations/[^/]+/environments|regions)$`),
}

// orgSessionReads are confined by the session's claims (accessintent caller.go), not by the
// host: open to a session of an Organization alone, not to every session on an Org host.
var orgSessionReads = regexp.MustCompile(`^/api/v1/sovereigns/[^/]+/access/(targets|grants)$`)

// requestIsOrgSafe is the guard's verdict for one request. The method-blind
// prefix allowlist is consulted first and unchanged; the exact-path and
// pattern read allowlists apply to GET/HEAD only.
func requestIsOrgSafe(method, p string) bool {
	if pathIsOrgSafe(p) {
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

// OrgScopeGuard is the chi middleware on the whole RequireSession group
// (cmd/api/routes.go), installed by rg.Use(h.OrgScopeGuard) after
// RequireSession. A sovereign-admin session off an Organization host passes
// through; a session of one Organization on the host of another gets 403
// org-scope-mismatch; any other Org-scoped request outside the allowlist
// gets 403 org-scoped-forbidden.
func (h *Handler) OrgScopeGuard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// OPTIONS pre-flights pass through (CORS).
		if r.Method == http.MethodOptions {
			next.ServeHTTP(w, r)
			return
		}
		// #4110 host-anchor: a request is Org-scoped if the session was minted
		// Org-scoped OR it arrived on a tenant_kind=org console host, so a
		// STALE sovereign-admin cookie on console.<org>.<zone> is still
		// confined. A session of one Organization on the host of another is
		// refused outright. The Sovereign's OWN console host (tenant_kind=otech)
		// leaves the genuine sovereign-admin session a transparent passthrough.
		_, scoped, refused := orgScopeOf(h, r)
		if refused {
			writeJSON(w, http.StatusForbidden, map[string]string{"error": "org-scope-mismatch", "detail": orgScopeMismatch})
			return
		}
		if !scoped {
			next.ServeHTTP(w, r)
			return
		}
		// Org-scoped customer session: deny-by-default outside the allowlist.
		if requestIsOrgSafe(r.Method, r.URL.Path) || (r.Method == http.MethodGet && claimsAreOrgScoped(auth.ClaimsFromContext(r.Context())) && orgSessionReads.MatchString(r.URL.Path)) {
			next.ServeHTTP(w, r)
			return
		}
		writeJSON(w, http.StatusForbidden, map[string]string{
			"error":  "org-scoped-forbidden",
			"detail": "this Organization session has no access to Sovereign-admin or cross-organization resources",
		})
	})
}
