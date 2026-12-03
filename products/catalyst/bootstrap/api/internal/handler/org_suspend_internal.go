// org_suspend_internal.go — the ServiceAccount-authenticated door for billing
// enforcement (products/chargeback DESIGN.md §9, EPIC #6867).
//
//	POST /api/v1/internal/organizations/{id}/suspend   {"reason": "...", "decisionId": "...", "sequence": 7}
//	POST /api/v1/internal/organizations/{id}/resume    {"decisionId": "...", "sequence": 8}
//
// Why a second pair of routes
// ───────────────────────────
// The operator routes in org_suspend.go live inside RequireSession: they
// accept a `catalyst_session` cookie minted for a human. The chargeback
// application's collections Enforcer is a Pod — no browser, no cookie jar —
// and until these routes existed it POSTed
// /api/v1/organizations/{slug}/suspend with a bearer nothing on the platform
// could accept, so on a Sovereign it was a Nop: the customer flipped to
// suspended inside chargeback and the Organization kept reconciling.
//
// These routes live OUTSIDE RequireSession, exactly like
// /api/v1/internal/cutover/trigger (#935), and authenticate the SAME way: the
// caller presents its projected ServiceAccount token as `Authorization:
// Bearer`, the apiserver's TokenReview resolves it, and the username must be
// on this route's allow-list (internal_auth.go — orgSuspendCallers:
// system:serviceaccount:chargeback:chargeback by default, overridable with
// CATALYST_INTERNAL_ORG_SUSPEND_SA_USERNAME[S]). The chargeback chart projects
// that token at /var/run/secrets/platform-api/token (products/chargeback/
// chart, platformApi.*) and the binary re-reads the file on every call, so a
// rotated token is picked up without a restart.
//
// What happens next is the operator route's own body
// (applyOrganizationDecision): the decision is committed to the Organization's
// file (intent.ApplyEntitlementDecision), Via event, with the ServiceAccount
// username as the actor and the caller's decisionId and sequence when it
// sends them; the billing engine's decision keeps its identifier, and a
// redelivered or older decision commits nothing. Until the billing area
// publishes its decisions as events, these routes are its transport.
package handler

import (
	"net/http"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/intent"
)

// HandleInternalSuspendOrganization — POST /api/v1/internal/organizations/{id}/suspend.
func (h *Handler) HandleInternalSuspendOrganization(w http.ResponseWriter, r *http.Request) {
	h.internalOrganizationDecision(w, r, intent.DecisionSuspend)
}

// HandleInternalResumeOrganization — POST /api/v1/internal/organizations/{id}/resume.
func (h *Handler) HandleInternalResumeOrganization(w http.ResponseWriter, r *http.Request) {
	h.internalOrganizationDecision(w, r, intent.DecisionResume)
}

// internalOrganizationDecision is the door of the four internal routes:
// POST only, a ServiceAccount of orgSuspendCallers, then the shared body.
func (h *Handler) internalOrganizationDecision(w http.ResponseWriter, r *http.Request, decision string) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{
			"error":  "method-not-allowed",
			"detail": "this endpoint accepts POST only",
		})
		return
	}
	// The TokenReview needs the cluster client: without it nothing could be
	// verified, and 503 says so.
	deps, err := h.sovereignDepsFor()
	if err != nil || deps == nil || deps.core == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{
			"error":  "sovereign-dynamic-client-unavailable",
			"detail": "no in-cluster client; the caller's token cannot be reviewed from here",
		})
		return
	}
	actor, ok := h.authenticateInternalCaller(w, r, deps.core, orgSuspendCallers())
	if !ok {
		return
	}
	h.applyOrganizationDecision(w, r, decision, actor, true)
}
