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
//     FORBIDDEN (deny-by-default outside orgaccess.RequestIsOrgSafe) from the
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
	"context"
	"errors"
	"net/http"
	"strings"

	"k8s.io/client-go/dynamic"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/auth"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/intent"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/orgaccess"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/orgroster"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/routehosts"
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
	slug := routehosts.OrgSlug(host)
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

// OrgAccess gives the records of h to a route of another package.
func OrgAccess(h *Handler) orgaccess.Records { return orgAccess(h) }

// orgAccess is internal/orgaccess over the records this handler holds.
func orgAccess(h *Handler) orgaccess.Records {
	return orgaccess.Records{
		Log: h.log, Users: h.orgDeps.UserProvisionStore, Provisioning: h.orgTenantDeps.Store, SlugOfHost: routehosts.OrgSlug,
		Registrations: func() []store.TenantRegistration {
			if h.tenants == nil {
				return nil
			}
			return h.tenants.List()
		},
		Cluster: func() (dynamic.Interface, error) {
			if h.sovereignDepsFactory == nil {
				return orgroster.InCluster()
			}
			deps, err := h.sovereignDepsFactory()
			if err != nil {
				return nil, err
			}
			if deps == nil || deps.dyn == nil {
				return nil, errors.New("no client for the Organization objects")
			}
			return deps.dyn, nil
		},
		Accept: func(ctx context.Context, name, email string) error {
			d, err := intent.OrganizationsReady(ctx, h.orgIntent)
			if err != nil {
				return err
			}
			return intent.AcceptOrganizationInvitationHere(ctx, d, name, email)
		},
	}
}

// admitToOrg reports whether the person with email may enter the Organization
// of scope, and answers the request when they may not.
func admitToOrg(h *Handler, w http.ResponseWriter, r *http.Request, scope orgaccess.Scope, email string) bool {
	status, code, detail := orgAccess(h).RefusalOf(r.Context(), scope, email)
	return answersAdmission(w, status, code, detail)
}

// admitUserManager is admitToOrg for a change of the Organization's users.
func admitUserManager(h *Handler, w http.ResponseWriter, r *http.Request, t store.TenantRegistration) bool {
	status, code, detail := orgAccess(h).RefusalOfUserManager(r.Context(), auth.ClaimsFromContext(r.Context()), t)
	return answersAdmission(w, status, code, detail)
}

// answersAdmission answers a refusal; status 0 is none.
func answersAdmission(w http.ResponseWriter, status int, code, detail string) bool {
	if status == 0 {
		return true
	}
	if status == http.StatusServiceUnavailable {
		w.Header().Set("Retry-After", "5")
	}
	writeJSON(w, status, map[string]string{"error": code, "detail": detail})
	return false
}

// memberMayPass is OrgScopeGuard's check of the person on an allowlisted path:
// the role in the Organization's record says whether they may read or change
// (orgaccess/roles.go). Without claims there is no session gate either
// (RequireSession without a configuration). An agent token is bound to its
// Organization by its signature; agenttoken.Restrict says what it may change.
// The request it returns is the one to serve.
func memberMayPass(h *Handler, w http.ResponseWriter, r *http.Request) (*http.Request, bool) {
	claims := auth.ClaimsFromContext(r.Context())
	if !askTheRecord(claims) || orgaccess.IsIdentityPath(r.URL.Path) {
		return r, true
	}
	records, scope := recordsFor(h, r, claims)
	r, status, code, detail := records.Admit(r, scope, claims.Email)
	return r, answersAdmission(w, status, code, detail)
}

// askTheRecord: the Organization's record says what the person of claims may.
func askTheRecord(claims *auth.Claims) bool {
	return claims != nil && !strings.EqualFold(strings.TrimSpace(claims.Typ), "agent") && !orgaccess.IsSovereignAdmin(claims)
}

// recordsFor returns the records and the Organization of an Organization's request.
func recordsFor(h *Handler, r *http.Request, claims *auth.Claims) (orgaccess.Records, orgaccess.Scope) {
	records := orgAccess(h)
	if own, ok := h.resolveOrgScope(r); ok {
		return records, orgaccess.Scope(own)
	}
	return records, records.ScopeOfSession(claims)
}

// RequireSovereignAdmin guards a route that acts on any Organization.
func RequireSovereignAdmin(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if claims := auth.ClaimsFromContext(r.Context()); claims != nil && !orgaccess.IsSovereignAdmin(claims) {
			writeSovereignAdminRequired(w)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// RequireSovereignAdminOrOwnOrg is RequireSovereignAdmin for a read that
// answers an Organization's session with its own row only.
func RequireSovereignAdminOrOwnOrg(h *Handler) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		admin := RequireSovereignAdmin(next)
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if _, scoped := h.orgScopeForRequest(r); scoped {
				next.ServeHTTP(w, r)
				return
			}
			admin.ServeHTTP(w, r)
		})
	}
}

func writeSovereignAdminRequired(w http.ResponseWriter) {
	writeJSON(w, http.StatusForbidden, map[string]string{
		"error":  "sovereign-admin-required",
		"detail": "only a sovereign-admin may act on the Organizations of this Sovereign",
	})
}

// SovereignDepsWith is a test-only factory over a given dynamic client, for the
// tests of another package (the route tests of cmd/api).
func SovereignDepsWith(dyn dynamic.Interface) SovereignDepsFactory {
	return func() (*sovereignDeps, error) { return &sovereignDeps{dyn: dyn}, nil }
}

// OrgScopeGuard is the chi middleware on the whole RequireSession group
// (cmd/api/routes.go), installed by rg.Use(h.OrgScopeGuard) after
// RequireSession. A sovereign-admin session off an Organization host passes
// through, a viewer's only to read; a session of one Organization on the host
// of another gets 403 org-scope-mismatch; any other Org-scoped request outside
// the allowlist gets 403 org-scoped-forbidden, and inside it 403
// org-membership-required when the person is not of the Organization, or 403
// org-admin-required when their role in it may not make this change.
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
		// leaves the genuine sovereign-admin session a transparent passthrough;
		// a viewer there may read only (orgaccess.MayWrite).
		_, scoped, refused := orgScopeOf(h, r)
		if refused {
			writeJSON(w, http.StatusForbidden, map[string]string{"error": "org-scope-mismatch", "detail": orgScopeMismatch})
			return
		}
		if !scoped {
			if !orgaccess.MayWrite(r, auth.ClaimsFromContext(r.Context())) {
				writeJSON(w, http.StatusForbidden, map[string]string{"error": "read-only-session", "detail": "a viewer may read; this change needs a higher role"})
				return
			}
			next.ServeHTTP(w, r)
			return
		}
		// Org-scoped customer session: deny-by-default outside the allowlist.
		// The host or the claim says which Organization; its record says
		// whether the person belongs to it, asked on every request so that a
		// removed person is out at once.
		if orgaccess.RequestIsOrgSafe(r.Method, r.URL.Path) {
			if r, ok := memberMayPass(h, w, r); ok {
				next.ServeHTTP(w, r)
			}
			return
		}
		writeJSON(w, http.StatusForbidden, map[string]string{
			"error":  "org-scoped-forbidden",
			"detail": "this Organization session has no access to Sovereign-admin or cross-organization resources",
		})
	})
}
