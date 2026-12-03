// org_overage_stop_internal.go — the ServiceAccount-authenticated door for the
// BSS spend limit (products/chargeback DESIGN.md §22.11, #6971).
//
//	POST /api/v1/internal/organizations/{id}/overage-stop    {"until": "<RFC3339>", "reason": "...", "decisionId": "...", "sequence": 7}
//	POST /api/v1/internal/organizations/{id}/overage-resume  {"decisionId": "...", "sequence": 8}
//
// A grow Organization may set a monthly spend limit on the usage above its
// package. When the chargeback application's evaluator finds the period's
// accrued usage above the package has reached that limit, the usage must STOP
// — not be given away on the bill. The stop is the quota: the
// organization-controller renders a grow Organization capped (the package
// headline on the host plan-quota limits, the package disk on the in-vCluster
// app-storage quota) while spec.overageStoppedUntil is in the future, and
// returns it to grow on its own once that instant — the next billing-period
// start — has passed.
//
// This is the same door the collections enforcer uses for suspension
// (org_suspend_internal.go, internalOrganizationDecision): the chargeback Pod
// presents its projected ServiceAccount token, the apiserver's TokenReview
// resolves it, the username must be on the same allow-list
// (orgSuspendCallers), and the decision is committed to the Organization's
// file (intent.ApplyEntitlementDecision). overage-stop sets
// spec.overageStoppedUntil (normalised to UTC) and spec.overageStopReason;
// overage-resume removes both. The actor is recorded in the
// orgs.openova.io/overage-stop-actor annotation. A missing or unparseable
// `until` is 400 and commits nothing.
package handler

import (
	"net/http"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/intent"
)

// orgOverageStopResponse is what both routes answer with.
type orgOverageStopResponse struct {
	Slug                string `json:"slug"`
	OverageStoppedUntil string `json:"overage_stopped_until"`
	Actor               string `json:"actor,omitempty"`
}

// HandleInternalOverageStopOrganization — POST /api/v1/internal/organizations/{id}/overage-stop.
func (h *Handler) HandleInternalOverageStopOrganization(w http.ResponseWriter, r *http.Request) {
	h.internalOrganizationDecision(w, r, intent.DecisionOverageStop)
}

// HandleInternalOverageResumeOrganization — POST /api/v1/internal/organizations/{id}/overage-resume.
func (h *Handler) HandleInternalOverageResumeOrganization(w http.ResponseWriter, r *http.Request) {
	h.internalOrganizationDecision(w, r, intent.DecisionOverageResume)
}
