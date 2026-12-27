// Package handler — ownership.go (issue #689)
//
// Multi-tenancy enforcement for /api/v1/deployments/{id}* endpoints.
//
// The contract: a signed-in operator who is NOT the original creator of a
// deployment MUST receive 404 Not Found, NEVER 403 Forbidden.  The 404
// distinction is deliberate — emitting 403 leaks the existence of someone
// else's deployment via the response code (a network observer can map ids
// to "exists/doesn't-exist" without ever reading any state).  By collapsing
// both "not found" and "found but not yours" into the same 404 response,
// the surface looks identical from the outside regardless of which branch
// fired.
//
// A record without an owner: a Deployment loaded from an on-disk record
// persisted before this issue landed has OwnerEmail == "".  Nobody can prove
// it is his, so on a parent only a sovereign-admin reaches it; everybody else
// gets the same 404 (admitUnowned).  Newly created
// deployments always populate OwnerEmail (CreateDeployment reads the session
// at stamp time).
//
// SSE-stream caveat (GET /events): the helper writes the 404 body BEFORE
// any SSE bytes are written.  Callers MUST invoke the check before
// flushing any "data:" frame; once the response has been hijacked into
// SSE mode, switching back to a JSON 404 is impossible.

package handler

import (
	"net/http"
	"os"
	"strings"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/auth"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/deploymentbearer"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/parentadmission"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
)

// checkOwnership returns true when the request's authenticated session
// owns dep.  Returns false AND writes a 404 response when the session
// email differs from dep.OwnerEmail.  With an empty dep.OwnerEmail (a
// record from before #689) it admits, on a parent, only a sovereign-admin.
//
// The helper writes a JSON 404 body identical to the "deployment not
// found" body emitted by callers when the id is genuinely unknown, so
// the wire shape never distinguishes the two cases.
//
// When auth.RequireSession is wired (production Catalyst-Zero), the
// session-email header is always populated for an authenticated request;
// requests that bypass the middleware (CI, tests) carry no header and
// for an owned record the helper treats those as "no session — skip" so test
// handlers that build a Handler{} directly continue to work unchanged.
//
// Caller must NOT have hijacked the ResponseWriter into SSE mode before
// calling this helper.  The 404 path writes JSON via writeJSON.
func (h *Handler) checkOwnership(w http.ResponseWriter, r *http.Request, dep *Deployment) bool {
	dep.mu.Lock()
	owner := dep.OwnerEmail
	dep.mu.Unlock()

	// A record persisted before #689 names no owner to compare with.
	if strings.TrimSpace(owner) == "" {
		return admitUnowned(h, w, r, dep.ID)
	}

	// Read the session email injected by auth.RequireSession.  Empty
	// means the middleware was not in the chain (CI, tests, or a
	// catalyst-api running without CATALYST_KC_ADDR).  Treat as
	// "passthrough — no session enforcement" so existing tests keep
	// working unchanged; the production routing wires the handler
	// inside RequireSession so this branch only fires off-prod.
	sessionEmail := strings.TrimSpace(r.Header.Get("X-User-Email"))
	if sessionEmail == "" {
		return true
	}

	// Chroot Sovereign co-admin bypass (#4193).
	//
	// `OwnerEmail` is the operator who CREATED the deployment record on the
	// parent, which serves many owners, so the email match is the right
	// guard there. On a Sovereign (SOVEREIGN_FQDN set) there is exactly ONE
	// deployment, and EVERY authenticated sovereign-admin legitimately
	// co-administers it; an exact OwnerEmail match would answer 404 to each
	// of them but the creator.
	//
	// So on a chroot, let a privileged-tier / privileged-realm-role
	// session through. The same tier set the reconciler-mutation RBAC
	// (jobRetryCallerAuthorized) and applicationInstallCallerAuthorized
	// already trust as operator-equivalent — this just moves that trust
	// ahead of the (mothership-shaped) email gate so the request reaches
	// the tier-aware RBAC at all. The mothership path is UNCHANGED
	// (SOVEREIGN_FQDN unset → email match still required).
	if strings.TrimSpace(os.Getenv("SOVEREIGN_FQDN")) != "" {
		claims := auth.ClaimsFromContext(r.Context())
		if claims != nil && (applicationInstallCallerAuthorized(claims) || isPrivilegedSovereignTier(claims.Tier)) {
			return true
		}
	}

	if !strings.EqualFold(sessionEmail, owner) {
		// 404, not 403 — never leak the existence of another user's
		// deployment via the response code.  Log the rejection at
		// info-level (NOT warn) so the catalyst-api log distinguishes
		// "expected hostile probe" from "legitimate misconfiguration".
		if h.log != nil {
			h.log.Info("ownership-check: rejected cross-tenant access",
				"id", dep.ID,
				"path", r.URL.Path,
				"method", r.Method,
			)
		}
		writeJSON(w, http.StatusNotFound, map[string]string{
			"error": "deployment not found",
		})
		return false
	}

	return true
}

// isPrivilegedSovereignTier reports whether the session tier marks a
// Sovereign co-administrator who may manage the chroot's single
// deployment. The Sovereign session middleware stamps `owner`; PIN /
// OIDC flows may stamp `sovereign-admin` or `admin`; the jobs-retry
// path additionally trusts `operator`. Matched case-insensitively.
func isPrivilegedSovereignTier(tier string) bool {
	switch strings.ToLower(strings.TrimSpace(tier)) {
	case "owner", "admin", "operator", "sovereign-admin":
		return true
	}
	return false
}

// callerIsSovereignAdmin reports whether the session of r has the
// sovereign-admin tier. No session is no administrator.
func callerIsSovereignAdmin(r *http.Request) bool {
	return auth.IsSovereignAdmin(auth.ClaimsFromContext(r.Context()))
}

// admitUnowned admits a request for a deployment without a known owner: a
// record that names none, or a log whose record is gone. On a parent only a
// sovereign-admin passes; anybody else gets the 404 of an unknown deployment.
// A Sovereign holds its own deployment alone, and its routes check the tier.
func admitUnowned(h *Handler, w http.ResponseWriter, r *http.Request, id string) bool {
	if isChroot() || callerIsSovereignAdmin(r) {
		return true
	}
	if h.log != nil {
		h.log.Info("ownership-check: rejected, the deployment has no owner and the caller is not a sovereign-admin",
			"id", id, "path", r.URL.Path, "method", r.Method)
	}
	writeJSON(w, http.StatusNotFound, map[string]string{"error": "deployment not found"})
	return false
}

// readableHere asks the owner check for a read on a parent, which holds the
// records of many owners. A Sovereign holds its own alone, and whoever its
// session middleware and OrgScopeGuard let through may read it, a viewer too.
// Never for a write, a credential or a raw machine log: those ask
// checkOwnership (or a tier) on a Sovereign as well.
func readableHere(h *Handler, w http.ResponseWriter, r *http.Request, dep *Deployment) bool {
	return isChroot() || h.checkOwnership(w, r, dep)
}

// admitParentCredentials asks the admission policy whether req may be filled
// from the parent for this caller; the caller has filled and started nothing.
func admitParentCredentials(h *Handler, w http.ResponseWriter, r *http.Request, req *provisioner.Request) bool {
	return noRefusal(h, w, r, parentadmission.Create(callerIsSovereignAdmin(r), parentadmission.Parent{
		RegistrarKey: h.dynadotAPIKey, RegistrarSecret: h.dynadotAPISecret, DelegatesPools: poolRegistrarHere(req.SovereignFQDN),
	}, req))
}

// noRefusal reports whether the policy refused nothing, and answers the refusal.
func noRefusal(h *Handler, w http.ResponseWriter, r *http.Request, ref *parentadmission.Refusal) bool {
	if ref == nil {
		return true
	}
	if h.log != nil {
		h.log.Info("parent credentials refused: the caller is not a sovereign-admin", "path", r.URL.Path, "missing", ref.Missing)
	}
	writeJSON(w, ref.Status, ref.Body)
	return false
}

// admitBearer admits a machine that presents the bearer of deployment id.
func admitBearer(h *Handler, w http.ResponseWriter, r *http.Request, id, storedHash, refusing string) bool {
	ref := deploymentbearer.Check(r.Header.Get("Authorization"), storedHash, refusing)
	if ref == nil {
		return true
	}
	if h.log != nil {
		h.log.Warn("deployment bearer refused", "id", id, "path", r.URL.Path, "error", ref.Body["error"])
	}
	writeJSON(w, ref.Status, ref.Body)
	return false
}

// administersOrReads admits a sovereign-admin and whoever readableHere admits:
// on a Sovereign its session, elsewhere the owner of the deployment.
func administersOrReads(h *Handler, w http.ResponseWriter, r *http.Request, dep *Deployment) bool {
	return callerIsSovereignAdmin(r) || readableHere(h, w, r, dep)
}
