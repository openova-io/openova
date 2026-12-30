// org_boundary_observation.go — #5501. The Organization provisioning
// pipeline (organization_provisioning.go) is a chain of SUBMITS: it commits
// a GitOps overlay, writes DNS rrsets, creates Keycloak clients, writes a
// registry row and POSTs the canonical Organization CR. Not one of those
// steps observes that the Organization's boundary — the per-Org namespace or
// the dedicated vCluster — actually came up, because the boundary is authored
// downstream by the org-controller reconciling the CR the pipeline mints.
//
// Before this file the pipeline nevertheless marched to the terminal STSDone
// in the same request, so `POST /api/v1/organizations` answered
// `state:"done"` with six `"done"` steps in ZERO seconds while the walked
// Sovereign had no namespace, no vCluster and an empty `status.phase`
// (a live cluster, 2026-07-29). The truth was already on the cluster: the CR the
// pipeline had just minted said `status.vcluster.phase: Pending`.
//
// This file is the read-back seam. It resolves the SAME dynamic client the
// CR mint uses (sovereignDepsFor — test-overridable via
// SetSovereignDepsFactory) and reports the observed boundary phase, which
// the pipeline stamps onto the record, gates STSDone on, and the wire
// response derives its substrate-side steps from.
//
// Deliberately fail-CLOSED: "no in-cluster client" / "the read errored" is
// reported as UNOBSERVED (empty phase, ready=false), never as ready. An
// Organization whose substrate nobody could look at is not a provisioned
// Organization, and publishing terminal success for it is the exact defect
// this file exists to remove. The held record is re-run by the console index
// pass (orgconsole.Run, then orgpromote) while its CR exists, until the
// boundary is observed Ready.

package handler

import (
	"context"
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/orgboundary"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/store"
)

// observeOrgBoundary reads back the canonical Organization CR for rec and
// reports (phase, ready, vclusterReady).
//
//   - ready is true ONLY for an observed Ready boundary.
//   - vclusterReady: see orgboundary.Observe.
//   - phase is "" whenever the substrate could not be observed at all (no
//     in-cluster dynamic client — CI / out-of-cluster catalyst-api — or the
//     Get errored). An absent CR is a real observation, not an unknown: the
//     pipeline mints the CR before calling this, so a missing object means
//     the mint did not land, and the boundary is reported Pending.
func (h *Handler) observeOrgBoundary(ctx context.Context, rec store.OrganizationProvisionRecord) (phase string, ready, vclusterReady bool) {
	slug := strings.ToLower(strings.TrimSpace(rec.Subdomain))
	if slug == "" {
		return "", false, false
	}
	deps, err := h.sovereignDepsFor()
	if err != nil || deps == nil || deps.dyn == nil {
		// Unobservable — NOT "ready". See the fail-closed note in the file
		// header.
		h.log.Info("org-tenant: boundary unobserved — no in-cluster dynamic client; holding non-terminal",
			"slug", slug, "org_tenant_id", rec.OrganizationID, "err", err)
		return "", false, false
	}
	obj, err := deps.dyn.Resource(organizationGVR()).Get(ctx, slug, metav1.GetOptions{})
	if err != nil || obj == nil {
		h.log.Warn("org-tenant: boundary unobserved — Organization CR read failed; holding non-terminal",
			"slug", slug, "org_tenant_id", rec.OrganizationID, "err", err)
		return "", false, false
	}
	return orgboundary.Observe(obj)
}
