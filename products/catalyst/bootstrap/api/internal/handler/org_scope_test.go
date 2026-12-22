package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/auth"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/compliance"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/compliance/decisions"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/store"
)

func TestOrgSlugFromHost(t *testing.T) {
	cases := []struct {
		host string
		want string
	}{
		{"console.demo.omani.homes", "demo"},
		{"api.demo.omani.homes", "demo"},
		{"marketplace.acme.omani.rest", "acme"},
		{"console.omantel.biz", "omantel"}, // resolved against registry, not slug-trusted
		{"demo.omani.homes", ""},           // no service label
		{"omani.homes", ""},                // too short
		{"", ""},
	}
	for _, c := range cases {
		if got := orgSlugFromHost(c.host); got != c.want {
			t.Errorf("orgSlugFromHost(%q) = %q, want %q", c.host, got, c.want)
		}
	}
}

func TestClaimsAreOrgScoped(t *testing.T) {
	if claimsAreOrgScoped(nil) {
		t.Fatal("nil claims must not be org-scoped")
	}
	if claimsAreOrgScoped(&auth.Claims{Tier: "owner"}) {
		t.Fatal("owner tier must not be org-scoped")
	}
	if claimsAreOrgScoped(&auth.Claims{Tier: "admin"}) {
		t.Fatal("admin tier must not be org-scoped")
	}
	if !claimsAreOrgScoped(&auth.Claims{Tier: orgScopedTier}) {
		t.Fatal("org-admin tier must be org-scoped")
	}
	if !claimsAreOrgScoped(&auth.Claims{Tier: "ORG-ADMIN"}) {
		t.Fatal("org-scoped tier match must be case-insensitive")
	}
}

func TestPathIsOrgSafe(t *testing.T) {
	safe := []string{
		"/api/v1/whoami",
		"/api/v1/auth/session",
		"/api/v1/org/users",
		"/api/v1/org/users/abc",
		"/api/v1/catalog",
		"/api/v1/catalog/bp-agenity",
		"/api/v1/sovereign/apps",
		"/api/v1/sovereign/self",
		// #4937 — self-service app list + install (server-side confined to
		// the caller's own Org inside the handlers).
		"/catalyst/v1/catalog/wordpress/instances",
		"/catalyst/v1/apps/instances",
	}
	for _, p := range safe {
		if !pathIsOrgSafe(p) {
			t.Errorf("expected %q to be Org-safe", p)
		}
	}
	unsafe := []string{
		"/api/v1/deployments",
		"/api/v1/deployments/4635277cae4ffed9",
		"/api/v1/deployments/4635277cae4ffed9/logs",
		"/api/v1/sovereigns/abc/k8s/pods",
		"/api/v1/org/bss/overview",
		"/api/v1/org/billing/revenue",
		"/api/v1/organizations",
		"/api/v1/parent-domains",
		"/api/v1/org/commerce/bundles",
		// #5516 — the DEPLOYMENT-ADDRESSED Application seam is Sovereign-wide
		// (HandleApplicationList/Get resolve across every namespace) and stays
		// denied for an Org session. This is why an Org-scoped bearer cannot be
		// made to work on it by stamping a deployment_id claim: the guard never
		// looks at deployment_id, only at the tier. The own-org seam
		// /api/v1/org/applications (allowlisted above) is the reachable path.
		"/api/v1/sovereigns/29b7e14918178f7e/applications",
		"/api/v1/sovereigns/29b7e14918178f7e/applications/shop",
		// #4937 stays NARROW: the sibling catalyst/v1 app surfaces (endpoint
		// mutation, launch-url) are NOT opened to Org sessions by this change.
		"/catalyst/v1/apps/uid-1/endpoints",
		"/catalyst/v1/apps/uid-1/launch-url",
		// #5401 — the DESTRUCTIVE deployment routes, named explicitly.
		//
		// These are already denied transitively: the allowlist is prefix-based
		// and nothing grants "/api/v1/deployments", so every path under it
		// falls through to the 403. Naming them anyway is deliberate. #5401
		// asked whether an org-admin can "destroy the Sovereign hosting every
		// other Organization on it", and the answer should not depend on a
		// reader reconstructing prefix arithmetic — the wipe path is the one
		// route on this API whose successful call is unrecoverable.
		"/api/v1/deployments/4635277cae4ffed9/wipe",
		"/api/v1/deployments/4635277cae4ffed9/cloudinit-log",
		// ADR-0023 — the Sandbox is withdrawn and its routes are gone, so the
		// allowlist holds no entry for them any more.
		"/api/v1/sandbox/sessions",
		"/api/v1/sandbox/byos/claude-code/status",
	}
	for _, p := range unsafe {
		if pathIsOrgSafe(p) {
			t.Errorf("expected %q to be DENIED (not Org-safe)", p)
		}
	}
}

// orgScopeGuardTestHandler is the protected target the guard wraps.
func orgScopeGuardTestHandler(w http.ResponseWriter, _ *http.Request) {
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(`{"ok":true}`))
}

// TestOrgScopeGuard_OrgScoped_CannotReachDeploymentWipe answers the question
// #5401 left open, and answers it about the WIPE specifically.
//
// That issue observed the Sovereign operator panel rendering to an org-admin
// and correctly refused to guess the severity, writing: "The walk observed the
// page rendering; it did not establish whether the controls function for an
// org-admin bearer or whether the backend rejects them. Those are very
// different severities." The Decommission control is a link to a page that
// POSTs /api/v1/deployments/{id}/wipe, so that route is where the severity is
// actually decided.
//
// This asserts the middleware verdict rather than a status code alone. A 403
// can be produced by a downstream handler that already ran and did work; what
// matters for a destructive route is that the target is never ENTERED. So the
// wrapped handler records whether it was invoked, and the assertion is that it
// was not.
//
// The POST method is deliberate: pathIsOrgSafe is method-blind, and the guard
// must not become method-sensitive in a way that lets a write through on a path
// whose reads are denied.
func TestOrgScopeGuard_OrgScoped_CannotReachDeploymentWipe(t *testing.T) {
	h := &Handler{log: quietLog()}

	reached := false
	guard := h.OrgScopeGuard(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		reached = true
		w.WriteHeader(http.StatusOK)
	}))

	req := httptest.NewRequest(http.MethodPost, "/api/v1/deployments/4635277cae4ffed9/wipe", nil)
	req = req.WithContext(context.WithValue(req.Context(), auth.ClaimsKey,
		&auth.Claims{Email: "customer@acme", Tier: orgScopedTier, Org: "acme"}))
	rec := httptest.NewRecorder()
	guard.ServeHTTP(rec, req)

	if reached {
		t.Fatal("an Org-scoped session REACHED the wipe handler — this is the " +
			"privilege-escalation path #5401 asked about, and it is unrecoverable when it succeeds")
	}
	if rec.Code != http.StatusForbidden {
		t.Fatalf("wipe must be 403'd for an Org-scoped session, got %d body=%s", rec.Code, rec.Body.String())
	}
}

// TestOrgScopeGuard_SovereignAdmin_ReachesDeploymentWipe is the control for the
// test above. Without it, deleting the wipe route from the router — or breaking
// the guard closed for everyone — would leave that test green while the
// operator's own Decommission flow was dead.
func TestOrgScopeGuard_SovereignAdmin_ReachesDeploymentWipe(t *testing.T) {
	h := &Handler{log: quietLog()}

	reached := false
	guard := h.OrgScopeGuard(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		reached = true
		w.WriteHeader(http.StatusOK)
	}))

	req := httptest.NewRequest(http.MethodPost, "/api/v1/deployments/4635277cae4ffed9/wipe", nil)
	req = req.WithContext(context.WithValue(req.Context(), auth.ClaimsKey,
		&auth.Claims{Email: "operator@openova.io", Tier: "admin"}))
	rec := httptest.NewRecorder()
	guard.ServeHTTP(rec, req)

	if !reached {
		t.Fatalf("the Sovereign operator must still reach wipe — guard returned %d, "+
			"so the deny above proves nothing", rec.Code)
	}
}

func TestOrgScopeGuard_SovereignAdmin_Passthrough(t *testing.T) {
	h := &Handler{log: quietLog()}
	guard := h.OrgScopeGuard(http.HandlerFunc(orgScopeGuardTestHandler))

	// Sovereign-admin (owner) session reaches a sovereign-only endpoint.
	req := httptest.NewRequest(http.MethodGet, "/api/v1/deployments/4635277cae4ffed9", nil)
	req = req.WithContext(context.WithValue(req.Context(), auth.ClaimsKey,
		&auth.Claims{Email: "emrah.baysal@openova.io", Tier: "owner"}))
	rec := httptest.NewRecorder()
	guard.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("owner must pass deployments endpoint, got %d body=%s", rec.Code, rec.Body.String())
	}
}

func TestOrgScopeGuard_OrgScoped_DeniesSovereignEndpoint(t *testing.T) {
	h := &Handler{log: quietLog()}
	guard := h.OrgScopeGuard(http.HandlerFunc(orgScopeGuardTestHandler))

	// Org-scoped customer session hits the deployments API — must 403.
	req := httptest.NewRequest(http.MethodGet, "/api/v1/deployments/4635277cae4ffed9", nil)
	req = req.WithContext(context.WithValue(req.Context(), auth.ClaimsKey,
		&auth.Claims{Email: "demo@openova.io", Tier: orgScopedTier, Org: "demo"}))
	rec := httptest.NewRecorder()
	guard.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("org-scoped session must be 403'd on deployments, got %d body=%s", rec.Code, rec.Body.String())
	}
}

// TestOrgScopeGuard_OrgScoped_DeniesDeploymentAddressedApplicationRoutes is
// the #5516 root-cause proof, and the reason the fix lives in the openova-MCP
// facade rather than in the bearer the Sovereign mints.
//
// The per-Org agenity MCP is handed an Org-scoped session bearer
// (sovereign_mcp_bearer_seed.go: tier=org-admin, org+org_id=<slug>, NO
// deployment_id). Its read tools used to call the deployment-addressed seam
// GET /api/v1/sovereigns/{id}/applications, which fails on the MCP side with
// "no deployment binding on the caller's token".
//
// The tempting fix — stamp a deployment_id claim onto the minted bearer — does
// NOT work, and this test is what proves it: OrgScopeGuard's verdict is a pure
// function of the TIER (claimsAreOrgScoped) and the PATH, and the
// deployment-addressed path is not allowlisted. So a deployment_id would only
// convert the MCP-side error into an upstream 403 `org-scoped-forbidden` — an
// opaque failure further from its cause. Both legs are asserted below:
// the deployment-addressed seam 403s, the own-org seam passes.
func TestOrgScopeGuard_OrgScoped_DeniesDeploymentAddressedApplicationRoutes(t *testing.T) {
	h := &Handler{log: quietLog()}
	guard := h.OrgScopeGuard(http.HandlerFunc(orgScopeGuardTestHandler))

	// The exact claim set mintOrgScopedMCPBearer produces, PLUS a
	// deployment_id — i.e. the hypothetical "fixed" bearer. It still 403s.
	orgClaimsWithDeployment := &auth.Claims{
		Email:        "openova-mcp@acme",
		Tier:         orgScopedTier,
		Org:          "acme",
		DeploymentID: "29b7e14918178f7e",
	}

	for _, path := range []string{
		"/api/v1/sovereigns/29b7e14918178f7e/applications",
		"/api/v1/sovereigns/29b7e14918178f7e/applications/shop",
	} {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req = req.WithContext(context.WithValue(req.Context(), auth.ClaimsKey, orgClaimsWithDeployment))
		rec := httptest.NewRecorder()
		guard.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Errorf("%s: org-scoped session must be 403'd even WITH a deployment_id claim, got %d body=%s",
				path, rec.Code, rec.Body.String())
		}
	}

	// The seam the MCP must use instead is reachable for the SAME session —
	// otherwise the assertions above would merely prove "everything 403s".
	req := httptest.NewRequest(http.MethodGet, "/api/v1/org/applications", nil)
	req = req.WithContext(context.WithValue(req.Context(), auth.ClaimsKey, orgClaimsWithDeployment))
	rec := httptest.NewRecorder()
	guard.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("the own-org Application seam must be reachable for an Org session, got %d body=%s",
			rec.Code, rec.Body.String())
	}
}

func TestOrgScopeGuard_OrgScoped_AllowsOwnSurface(t *testing.T) {
	h := &Handler{log: quietLog()}
	guard := h.OrgScopeGuard(http.HandlerFunc(orgScopeGuardTestHandler))

	req := httptest.NewRequest(http.MethodGet, "/api/v1/whoami", nil)
	req = req.WithContext(context.WithValue(req.Context(), auth.ClaimsKey,
		&auth.Claims{Email: "demo@openova.io", Tier: orgScopedTier, Org: "demo"}))
	rec := httptest.NewRecorder()
	guard.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("org-scoped session must reach whoami, got %d body=%s", rec.Code, rec.Body.String())
	}
}

// TestOrgScopeGuard_OrgScoped_ReadsMergedSidebarOnly pins the #6723 lane C
// correction at the middleware: an Org-scoped session may READ the merged
// console-ui sidebar (the Blueprint-sourced Agenity entry must keep
// rendering on an Org console exactly as the former static row did — the
// handler confines the body to source=blueprint), while the sovereign-admin
// mapping store next to it, and every write, stay denied.
func TestOrgScopeGuard_OrgScoped_ReadsMergedSidebarOnly(t *testing.T) {
	h := &Handler{log: quietLog()}
	guard := h.OrgScopeGuard(http.HandlerFunc(orgScopeGuardTestHandler))
	claims := &auth.Claims{Email: "demo@openova.io", Tier: orgScopedTier, Org: "demo"}

	cases := []struct {
		method, path string
		want         int
	}{
		{http.MethodGet, "/api/v1/sovereigns/4635277cae4ffed9/console-ui/sidebar-entries", http.StatusOK},
		{http.MethodHead, "/api/v1/sovereigns/4635277cae4ffed9/console-ui/sidebar-entries", http.StatusOK},
		{http.MethodPut, "/api/v1/sovereigns/4635277cae4ffed9/console-ui/sidebar-entries", http.StatusForbidden},
		{http.MethodGet, "/api/v1/sovereigns/4635277cae4ffed9/console-ui/sidebar-overrides", http.StatusForbidden},
		{http.MethodPut, "/api/v1/sovereigns/4635277cae4ffed9/console-ui/sidebar-overrides", http.StatusForbidden},
		{http.MethodGet, "/api/v1/sovereigns/4635277cae4ffed9/console-ui/sidebar-entries/extra", http.StatusForbidden},
		{http.MethodGet, "/api/v1/sovereigns/4635277cae4ffed9/k8s/pods", http.StatusForbidden},
	}
	for _, c := range cases {
		req := httptest.NewRequest(c.method, c.path, nil)
		req = req.WithContext(context.WithValue(req.Context(), auth.ClaimsKey, claims))
		rec := httptest.NewRecorder()
		guard.ServeHTTP(rec, req)
		if rec.Code != c.want {
			t.Errorf("%s %s: want %d got %d body=%s", c.method, c.path, c.want, rec.Code, rec.Body.String())
		}
	}
}

func TestResolveOrgScope_OrgHost(t *testing.T) {
	dir := t.TempDir()
	reg, err := newTestTenantIndex(dir)
	if err != nil {
		t.Fatalf("new registry: %v", err)
	}
	if err := seedIndex(reg, store.TenantRegistration{
		Host:       "console.demo.omani.homes",
		TenantID:   "7283eb4a",
		TenantKind: store.TenantKindOrg,
	}); err != nil {
		t.Fatalf("put: %v", err)
	}
	h := &Handler{log: quietLog(), tenants: reg}

	// Org host → Org scope.
	req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/pin/verify", nil)
	req.Header.Set("X-Forwarded-Host", "console.demo.omani.homes")
	scope, ok := h.resolveOrgScope(req)
	if !ok {
		t.Fatal("expected Org scope for console.demo.omani.homes")
	}
	if scope.Org != "demo" {
		t.Fatalf("scope.Org = %q, want demo", scope.Org)
	}

	// Unknown host (the Sovereign's own front door) → no Org scope.
	req2 := httptest.NewRequest(http.MethodPost, "/api/v1/auth/pin/verify", nil)
	req2.Header.Set("X-Forwarded-Host", "console.omantel.biz")
	if _, ok := h.resolveOrgScope(req2); ok {
		t.Fatal("Sovereign front door must NOT resolve to an Org scope")
	}
}

// TestOrgScopeGuard_HostAnchored_StaleAdminCookieOnOrgHost_Denied is THE
// #4110 regression: a STALE sovereign-admin cookie (tier=admin, minted
// before the Org-scoping fix shipped, or replayed/forged) that lands on an
// Org console host must STILL be confined to the Org allowlist — the
// request HOST is the trust anchor, not the JWT tier. Without host-anchoring
// the guard keyed solely off claimsAreOrgScoped(claims), so a tier=admin
// cookie sailed straight through to /deployments — the live god-mode leak.
func TestOrgScopeGuard_HostAnchored_StaleAdminCookieOnOrgHost_Denied(t *testing.T) {
	dir := t.TempDir()
	reg, err := newTestTenantIndex(dir)
	if err != nil {
		t.Fatalf("new registry: %v", err)
	}
	if err := seedIndex(reg, store.TenantRegistration{
		Host:       "console.demo.omani.homes",
		TenantID:   "7283eb4a",
		TenantKind: store.TenantKindOrg,
	}); err != nil {
		t.Fatalf("put: %v", err)
	}
	h := &Handler{log: quietLog(), tenants: reg}
	guard := h.OrgScopeGuard(http.HandlerFunc(orgScopeGuardTestHandler))

	req := httptest.NewRequest(http.MethodGet, "/api/v1/deployments/4635277cae4ffed9", nil)
	req.Header.Set("X-Forwarded-Host", "console.demo.omani.homes")
	req = req.WithContext(context.WithValue(req.Context(), auth.ClaimsKey,
		&auth.Claims{Email: "demo@openova.io", Tier: "admin"})) // stale god-mode cookie
	rec := httptest.NewRecorder()
	guard.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("stale admin cookie on Org host must be 403'd on deployments, got %d body=%s",
			rec.Code, rec.Body.String())
	}
}

// TestOrgScopeGuard_HostAnchored_AdminOnSovereignHost_Passthrough proves the
// host-anchor introduces ZERO regression: the genuine operator on the
// Sovereign's OWN console host (tenant_kind=otech) is untouched.
func TestOrgScopeGuard_HostAnchored_AdminOnSovereignHost_Passthrough(t *testing.T) {
	dir := t.TempDir()
	reg, err := newTestTenantIndex(dir)
	if err != nil {
		t.Fatalf("new registry: %v", err)
	}
	if err := seedIndex(reg, store.TenantRegistration{
		Host:       "console.omantel.biz",
		TenantID:   "4635277cae4ffed9",
		TenantKind: store.TenantKindOTECH,
	}); err != nil {
		t.Fatalf("put: %v", err)
	}
	h := &Handler{log: quietLog(), tenants: reg}
	guard := h.OrgScopeGuard(http.HandlerFunc(orgScopeGuardTestHandler))

	req := httptest.NewRequest(http.MethodGet, "/api/v1/deployments/4635277cae4ffed9", nil)
	req.Header.Set("X-Forwarded-Host", "console.omantel.biz")
	req = req.WithContext(context.WithValue(req.Context(), auth.ClaimsKey,
		&auth.Claims{Email: "emrah.baysal@openova.io", Tier: "owner"}))
	rec := httptest.NewRecorder()
	guard.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("operator on Sovereign host must pass, got %d body=%s", rec.Code, rec.Body.String())
	}
}

// TestOrgComplianceRoutes_AreOnTheOrgAllowlist — the posture of an
// Organization and its decisions pass the guard for the methods the console
// sends; the routes of the Sovereign's posture stay refused.
func TestOrgComplianceRoutes_AreOnTheOrgAllowlist(t *testing.T) {
	for _, c := range []struct{ method, path string }{
		{http.MethodGet, "/api/v1/org/compliance/posture"},
		{http.MethodGet, "/api/v1/org/compliance/stream"},
		{http.MethodGet, "/api/v1/org/compliance/decisions/policy"},
		{http.MethodPost, "/api/v1/org/compliance/decisions"},
		{http.MethodPost, "/api/v1/org/compliance/decisions/waiver-x/revocation"},
	} {
		if !requestIsOrgSafe(c.method, c.path) {
			t.Errorf("%s %s is refused for an Organization session", c.method, c.path)
		}
	}
	for _, p := range []string{"/api/v1/sovereigns/dep/compliance/posture", "/api/v1/sovereigns/dep/compliance/decisions", "/api/v1/org/compliancex"} {
		if requestIsOrgSafe(http.MethodGet, p) {
			t.Errorf("GET %s must stay refused for an Organization session", p)
		}
	}
}

// orgScopeTwoOrgs is a handler whose console index knows the console hosts of
// the Organizations acme and demo.
func orgScopeTwoOrgs(t *testing.T) *Handler {
	t.Helper()
	reg := NewTenantIndex()
	for _, o := range []string{"acme", "demo"} {
		if err := seedIndex(reg, store.TenantRegistration{Host: "console." + o + ".omani.homes", TenantID: "id-" + o, TenantKind: store.TenantKindOrg}); err != nil {
			t.Fatal(err)
		}
	}
	return &Handler{log: quietLog(), tenants: reg}
}

// orgScopeRequest is a request on host (none when empty) with the session claims.
func orgScopeRequest(method, path, host string, claims *auth.Claims) *http.Request {
	req := httptest.NewRequest(method, path, nil)
	if host != "" {
		req.Header.Set("X-Forwarded-Host", host)
	}
	if claims != nil {
		req = req.WithContext(context.WithValue(req.Context(), auth.ClaimsKey, claims))
	}
	return req
}

// TestOrgScopeForRequest_SessionMustEqualHost: the scope function answers an
// Organization only when the session's Organization is the one the host
// names; a session of one Organization on the host of another is refused and
// answers no Organization. A sovereign-admin session keeps what it had: the
// host's Organization on an Organization host, no scope elsewhere.
func TestOrgScopeForRequest_SessionMustEqualHost(t *testing.T) {
	h := orgScopeTwoOrgs(t)
	acme := &auth.Claims{Email: "a@acme.test", Tier: orgScopedTier, Org: "acme"}
	admin := &auth.Claims{Email: "owner@sov.test", Tier: "owner"}
	for _, c := range []struct {
		name, host      string
		claims          *auth.Claims
		org             string
		scoped, refused bool
	}{
		{"acme session on demo host", "console.demo.omani.homes", acme, "", true, true},
		{"acme session on acme host", "console.acme.omani.homes", acme, "acme", true, false},
		{"acme session in capitals on acme host", "console.acme.omani.homes", &auth.Claims{Tier: orgScopedTier, Org: " ACME "}, "acme", true, false},
		{"Organization session without Organization on demo host", "console.demo.omani.homes", &auth.Claims{Tier: orgScopedTier}, "", true, true},
		{"acme session without host", "", acme, "acme", true, false},
		{"sovereign-admin session on demo host", "console.demo.omani.homes", admin, "demo", true, false},
		{"sovereign-admin session on the Sovereign host", "console.sov.omani.works", admin, "", false, false},
		{"sovereign-admin session without host", "", admin, "", false, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			req := orgScopeRequest(http.MethodGet, "/api/v1/whoami", c.host, c.claims)
			org, scoped, refused := orgScopeOf(h, req)
			if org != c.org || scoped != c.scoped || refused != c.refused {
				t.Fatalf("orgScopeOf = (%q, %v, %v), want (%q, %v, %v)", org, scoped, refused, c.org, c.scoped, c.refused)
			}
			if org, scoped := h.orgScopeForRequest(req); org != c.org || scoped != c.scoped {
				t.Fatalf("orgScopeForRequest = (%q, %v), want (%q, %v)", org, scoped, c.org, c.scoped)
			}
		})
	}
}

// orgScopeCallerRouter mounts every route whose handler calls
// orgScopeForRequest behind OrgScopeGuard, as cmd/api mounts them, and
// records the path a request reached past the guard.
func orgScopeCallerRouter(h *Handler, reached *string) http.Handler {
	r := chi.NewRouter()
	r.Use(h.OrgScopeGuard)
	r.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			*reached = req.URL.Path
			defer func() {
				if recover() != nil {
					w.WriteHeader(http.StatusInternalServerError)
				}
			}()
			next.ServeHTTP(w, req)
		})
	})
	compliance.RegisterOrg(r, h.CompliancePosture())
	(&decisions.Routes{Source: decisions.NewSource(nil)}).RegisterOrg(r, h.CompliancePosture().Org)
	r.Get("/api/v1/sovereigns/{id}/console-ui/sidebar-entries", h.HandleConsoleUISidebarEntries)
	r.Post("/catalyst/v1/apps/instances", h.HandleCreateInstance)
	r.Get("/catalyst/v1/catalog/{blueprint}/instances", h.HandleListBlueprintInstances)
	r.Get("/api/v1/refs/organizations", h.HandleListRefOrganizations)
	r.Get("/api/v1/refs/organizations/{org}/environments", h.HandleListRefEnvironments)
	r.Get("/api/v1/organizations", h.HandleListOrganizations)
	return r
}

// orgScopeCallers is every caller of orgScopeForRequest (file:line) and the
// route that serves it.
var orgScopeCallers = []struct{ caller, method, path string }{
	{"compliance.go:1353 posture of the Organization", http.MethodGet, "/api/v1/org/compliance/posture"},
	{"compliance.go:1353 decisions of the Organization", http.MethodGet, "/api/v1/org/compliance/decisions"},
	{"console_ui.go:210", http.MethodGet, "/api/v1/sovereigns/dep1/console-ui/sidebar-entries"},
	{"endpoint_handler.go:572", http.MethodPost, "/catalyst/v1/apps/instances"},
	{"endpoint_handler.go:999", http.MethodGet, "/catalyst/v1/catalog/bp-wordpress/instances"},
	{"install_refs_api.go:56", http.MethodGet, "/api/v1/refs/organizations"},
	{"install_refs_api.go:81", http.MethodGet, "/api/v1/refs/organizations/demo/environments"},
	{"organization_provisioning.go:1003", http.MethodGet, "/api/v1/organizations"},
}

// TestOrgScope_EveryCallerRefusesAnotherOrganization: a session of acme on the
// console host of demo gets 403 org-scope-mismatch, with the one sentence, at
// every caller of the scope function, and no handler is entered; the scope
// function itself answers no Organization for that request. On acme's own
// host the same session is not refused.
func TestOrgScope_EveryCallerRefusesAnotherOrganization(t *testing.T) {
	h := orgScopeTwoOrgs(t)
	acme := &auth.Claims{Email: "a@acme.test", Tier: orgScopedTier, Org: "acme"}
	for _, c := range orgScopeCallers {
		t.Run(c.caller, func(t *testing.T) {
			var reached string
			router := orgScopeCallerRouter(h, &reached)
			req := orgScopeRequest(c.method, c.path, "console.demo.omani.homes", acme)
			if org, scoped := h.orgScopeForRequest(req); org != "" || !scoped {
				t.Fatalf("orgScopeForRequest = (%q, %v), want (\"\", true)", org, scoped)
			}
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)
			var body map[string]string
			_ = json.Unmarshal(rec.Body.Bytes(), &body)
			if rec.Code != http.StatusForbidden || body["error"] != "org-scope-mismatch" || body["detail"] != orgScopeMismatch {
				t.Fatalf("%s %s: got %d %s, want 403 org-scope-mismatch", c.method, c.path, rec.Code, rec.Body.String())
			}
			if reached != "" {
				t.Fatalf("the handler was entered at %s", reached)
			}
			rec = httptest.NewRecorder()
			router.ServeHTTP(rec, orgScopeRequest(c.method, c.path, "console.acme.omani.homes", acme))
			if bytes.Contains(rec.Body.Bytes(), []byte("org-scope-mismatch")) {
				t.Fatalf("acme on its own host was refused: %d %s", rec.Code, rec.Body.String())
			}
		})
	}
}

// TestOrgScopeGuard_SovereignAdminKeepsItsReach: a sovereign-admin session is
// never refused as a mismatch: on an Organization host it reaches that
// Organization's allowed routes as before, and off one it passes through.
func TestOrgScopeGuard_SovereignAdminKeepsItsReach(t *testing.T) {
	h := orgScopeTwoOrgs(t)
	admin := &auth.Claims{Email: "owner@sov.test", Tier: "owner"}
	for _, c := range []struct{ host, path string }{
		{"console.demo.omani.homes", "/api/v1/org/compliance/posture"},
		{"", "/api/v1/refs/organizations"},
		{"", "/api/v1/organizations"},
	} {
		var reached string
		rec := httptest.NewRecorder()
		orgScopeCallerRouter(h, &reached).ServeHTTP(rec, orgScopeRequest(http.MethodGet, c.path, c.host, admin))
		if reached != c.path || bytes.Contains(rec.Body.Bytes(), []byte("org-scope")) {
			t.Fatalf("sovereign-admin on %q %s: reached %q, got %d %s", c.host, c.path, reached, rec.Code, rec.Body.String())
		}
	}
}

// TestOrgScopeGuard_AccessReads: an Organization session reads the access
// targets and grants, whose routes confine it to its own Organization by its
// claims (internal/accessintent caller.go); it writes neither, and no sibling
// path opens. Those routes read the claims and not the host, so any other
// session on the console host of an Organization stays refused: it would read
// the rows of every Organization there.
func TestOrgScopeGuard_AccessReads(t *testing.T) {
	reg, err := newTestTenantIndex(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := seedIndex(reg, store.TenantRegistration{Host: "console.acme.example.org", TenantID: "t1", TenantKind: store.TenantKindOrg}); err != nil {
		t.Fatal(err)
	}
	guard := (&Handler{log: quietLog(), tenants: reg}).OrgScopeGuard(http.HandlerFunc(orgScopeGuardTestHandler))
	org := &auth.Claims{Email: "ana@example.org", Tier: orgScopedTier, Org: "acme"}
	admin := &auth.Claims{Email: "admin@example.org", Tier: "admin"}
	const own, sov, base = "console.acme.example.org", "console.example.org", "/api/v1/sovereigns/s1"
	for _, c := range []struct {
		name         string
		who          *auth.Claims
		host         string
		method, path string
		want         int
	}{
		{"targets", org, sov, http.MethodGet, "/access/targets", http.StatusOK},
		{"grants", org, sov, http.MethodGet, "/access/grants", http.StatusOK},
		{"targets on its own host", org, own, http.MethodGet, "/access/targets", http.StatusOK},
		{"a request", org, sov, http.MethodPost, "/access/grants", http.StatusForbidden},
		{"a withdrawal", org, sov, http.MethodDelete, "/access/grants/shop/g1", http.StatusForbidden},
		{"an approval", org, sov, http.MethodPost, "/access/grants/shop/g1/approvals", http.StatusForbidden},
		{"a target written", org, sov, http.MethodPut, "/access/targets/shop/db", http.StatusForbidden},
		{"a target deleted", org, sov, http.MethodDelete, "/access/targets/shop/db", http.StatusForbidden},
		{"a write on the list of targets", org, sov, http.MethodPost, "/access/targets", http.StatusForbidden},
		{"a path under targets", org, sov, http.MethodGet, "/access/targets/shop/db", http.StatusForbidden},
		{"a sibling path", org, sov, http.MethodGet, "/access/sessions", http.StatusForbidden},
		{"a path that only starts alike", org, sov, http.MethodGet, "/access/grants-all", http.StatusForbidden},
		{"the generic list of the kind", org, sov, http.MethodGet, "/k8s/accesstarget", http.StatusForbidden},
		{"a session of the Sovereign on the host of an Organization", admin, own, http.MethodGet, "/access/targets", http.StatusForbidden},
		{"the same for grants", admin, own, http.MethodGet, "/access/grants", http.StatusForbidden},
		{"a session of the Sovereign on its own host", admin, sov, http.MethodGet, "/access/targets", http.StatusOK},
	} {
		req := httptest.NewRequest(c.method, base+c.path, nil)
		req.Header.Set("X-Forwarded-Host", c.host)
		rec := httptest.NewRecorder()
		guard.ServeHTTP(rec, req.WithContext(context.WithValue(req.Context(), auth.ClaimsKey, c.who)))
		if rec.Code != c.want {
			t.Errorf("%s: %s %s on %s = %d %s, want %d", c.name, c.method, c.path, c.host, rec.Code, rec.Body.String(), c.want)
		}
	}
}
