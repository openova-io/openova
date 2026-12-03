// org_suspend.go — billing enforcement on an Organization (products/chargeback
// DESIGN.md §9.7), by commit (CTL-190).
//
// The chargeback application suspends an Organization when collections
// escalate, a prepaid balance reaches zero, an operator decides, or the
// operator's external billing system commands it — and resumes it when the
// account is settled. Two operator-only routes carry that decision:
//
//	POST /api/v1/organizations/{id}/suspend   {"reason": "..."}
//	POST /api/v1/organizations/{id}/resume
//
// The chargeback application has no operator session, so the same decisions,
// and the overage stop, are ALSO reachable on the ServiceAccount-authenticated
// internal routes of org_suspend_internal.go and org_overage_stop_internal.go.
// All six run applyOrganizationDecision below: it builds an intent.Decision
// and calls intent.ApplyEntitlementDecision, which commits the Organization's
// file clusters/<fqdn>/intent/organizations/<slug>.yaml of the fleet
// repository (spec.suspended and the reason, or the overage stop, the actor
// annotation and the decision's identifier and sequence). The Kustomization
// sovereign-intent applies it, and the org-controller parks the per-Org Flux
// Kustomizations of a suspended Organization and surfaces a Suspended
// condition. Nothing is written to the cluster here.
//
// `{id}` is the provision-record id OR the Organization slug (the chargeback
// application knows the slug). The decision's identifier is
// <decision>-<slug>-<request id> and its sequence the current time in Unix
// milliseconds (nextDecisionSequence); an internal route takes both from the
// body when the caller sends decisionId and sequence. A decision whose
// sequence the file has already passed commits nothing (noop). The answer is
// the route's body with changeId, commit and noop when the cluster shows the
// change within the sync wait, 202 with the change when it does not; 404 for
// an Organization that has neither a file nor a live object; 400 for a
// malformed body or decision; otherwise the refusal of intent.Refusal (503
// when Git or the intent dependencies are not there, 409 on a conflict).
package handler

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/auth"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/intent"
)

// orgSuspendResponse is what the suspend and resume routes answer with.
type orgSuspendResponse struct {
	Slug          string `json:"slug"`
	Suspended     bool   `json:"suspended"`
	SuspendReason string `json:"suspend_reason,omitempty"`
	Generation    int64  `json:"generation,omitempty"`
	// Actor is who decided: the operator session's email on the operator
	// routes, the ServiceAccount username on the internal ones.
	Actor string `json:"actor,omitempty"`
}

// sessionActor names the operator behind the request for the audit: the
// session's email, else its subject, else a constant that says a session
// (not a ServiceAccount) did it.
func sessionActor(r *http.Request) string {
	if c := auth.ClaimsFromContext(r.Context()); c != nil {
		if e := strings.TrimSpace(c.Email); e != "" {
			return e
		}
		if s := strings.TrimSpace(c.Sub); s != "" {
			return s
		}
	}
	return "operator-session"
}

// HandleSuspendOrganization — POST /api/v1/organizations/{id}/suspend.
func (h *Handler) HandleSuspendOrganization(w http.ResponseWriter, r *http.Request) {
	h.applyOrganizationDecision(w, r, intent.DecisionSuspend, sessionActor(r), false)
}

// HandleResumeOrganization — POST /api/v1/organizations/{id}/resume.
func (h *Handler) HandleResumeOrganization(w http.ResponseWriter, r *http.Request) {
	h.applyOrganizationDecision(w, r, intent.DecisionResume, sessionActor(r), false)
}

// organizationSlugFor resolves `{id}` to the Organization slug: a provision
// record's subdomain when the id names one, else the id itself as a slug.
func (h *Handler) organizationSlugFor(id string) string {
	id = strings.TrimSpace(id)
	if deps := h.orgTenantDeps; deps.Store != nil {
		if rec, ok := deps.Store.Get(id); ok && strings.TrimSpace(rec.Subdomain) != "" {
			return strings.ToLower(strings.TrimSpace(rec.Subdomain))
		}
	}
	return strings.ToLower(id)
}

// decisionBody is the body of the six routes: until is read on overage-stop
// only, decisionId and sequence on the internal routes only.
type decisionBody struct {
	Reason     string `json:"reason"`
	Until      string `json:"until"`
	DecisionID string `json:"decisionId"`
	Sequence   int64  `json:"sequence"`
}

// decisionRequestID is the request's identifier (chi's RequestID) when it is
// one token of visible ASCII of at most 64 characters, else a new one.
func decisionRequestID(r *http.Request) string {
	id := middleware.GetReqID(r.Context())
	if id == "" || len(id) > 64 || strings.IndexFunc(id, func(c rune) bool { return c <= ' ' || c > '~' }) >= 0 {
		return gitwrite.NewChangeID()
	}
	return id
}

// decisionClock gives the sequence of a decision the caller did not number:
// the current time in Unix milliseconds, or one above the last it gave, so
// that two decisions of this process within one millisecond are ordered.
var decisionClock struct {
	sync.Mutex
	last int64
}

func nextDecisionSequence() int64 {
	decisionClock.Lock()
	defer decisionClock.Unlock()
	decisionClock.last = max(time.Now().UnixMilli(), decisionClock.last+1)
	return decisionClock.last
}

// applyOrganizationDecision is the shared body of the six routes: resolve
// `{id}` to a slug, read the body, build the decision and commit it. With
// internal the caller is a ServiceAccount: it may name the decision's
// identifier and sequence, and the commit is the robot's, Via event; an
// operator route commits as the session's person, Via api.
func (h *Handler) applyOrganizationDecision(w http.ResponseWriter, r *http.Request, decision, actor string, internal bool) {
	d, err := intent.OrganizationsReady(r.Context(), h.orgIntent)
	if err != nil {
		intent.WriteRefusal(w, err)
		return
	}
	slug := h.organizationSlugFor(chi.URLParam(r, "id"))
	if !orgSlugRE.MatchString(slug) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "org-tenant-not-found"})
		return
	}
	var body decisionBody
	if r.Body != nil {
		// An empty body is fine (resume needs none); a malformed one is not.
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil && !errors.Is(err, io.EOF) {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid-json-body"})
			return
		}
	}
	dec := intent.Decision{DecisionID: body.DecisionID, Sequence: body.Sequence, Organization: slug, Decision: decision,
		Reason: body.Reason, Actor: actor, Via: gitwrite.ViaEvent}
	if !internal || (body.DecisionID == "" && body.Sequence == 0) {
		dec.DecisionID, dec.Sequence = decision+"-"+slug+"-"+decisionRequestID(r), nextDecisionSequence()
	}
	if !internal {
		dec.Author, dec.Via = intentAuthor(r.Context()), gitwrite.ViaAPI
	}
	if decision == intent.DecisionOverageStop {
		t, err := time.Parse(time.RFC3339, strings.TrimSpace(body.Until))
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{
				"error":  "invalid-until",
				"detail": "until must be an RFC3339 instant — the next billing-period start the stop lifts at, e.g. 2026-11-01T00:00:00Z",
			})
			return
		}
		dec.Until = &t
	}
	out, err := intent.ApplyEntitlementDecision(r.Context(), d, dec)
	switch {
	case errors.Is(err, gitwrite.ErrNotFound):
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "org-tenant-not-found"})
		return
	case errors.Is(err, intent.ErrDecision):
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid-decision", "detail": err.Error()})
		return
	case err != nil:
		h.log.Error("org-decision: not committed", "slug", slug, "decision", decision, "actor", actor, "err", err)
		intent.WriteRefusal(w, err)
		return
	}
	h.log.Info("org-decision: committed", "slug", slug, "decision", decision, "decision_id", dec.DecisionID,
		"sequence", dec.Sequence, "change_id", out.ChangeID, "noop", out.Noop, "actor", actor)
	var legacy any
	if obj := intent.Object(d, out); obj != nil {
		legacy = decisionResponse(slug, decision, actor, obj)
	}
	intent.Answer(w, out, intent.OfferRepo, out.Status(http.StatusOK), legacy)
}

// decisionResponse is the route's own body, read from the Organization as
// the cluster holds it after the decision.
func decisionResponse(slug, decision, actor string, obj *unstructured.Unstructured) any {
	if decision == intent.DecisionOverageStop || decision == intent.DecisionOverageResume {
		until, _, _ := unstructured.NestedString(obj.Object, "spec", "overageStoppedUntil")
		return orgOverageStopResponse{Slug: slug, OverageStoppedUntil: until, Actor: actor}
	}
	got, _, _ := unstructured.NestedBool(obj.Object, "spec", "suspended")
	why, _, _ := unstructured.NestedString(obj.Object, "spec", "suspendReason")
	return orgSuspendResponse{Slug: slug, Suspended: got, SuspendReason: why, Generation: obj.GetGeneration(), Actor: actor}
}
