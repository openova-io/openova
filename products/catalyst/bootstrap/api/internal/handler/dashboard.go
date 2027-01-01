// Package handler — dashboard.go: the wiring of the treemaps of the console
// (internal/treemap) to the deployments and the fleet this process holds.
package handler

import (
	"context"
	"net/http"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/treemap"
)

func (h *Handler) treemaps() *treemap.API {
	return &treemap.API{Scope: h.scope(), Regions: h.declaredRegions, Sovereigns: h.treemapSovereigns}
}

func (h *Handler) GetDashboardTreemap(w http.ResponseWriter, r *http.Request) {
	h.treemaps().Dashboard(w, r)
}

func (h *Handler) HandleFleetTreemap(w http.ResponseWriter, r *http.Request) {
	h.treemaps().Fleet(w, r)
}

// declaredRegions gives the regions and the domain a deployment was created with.
func (h *Handler) declaredRegions(depID string) ([]provisioner.RegionSpec, string, bool) {
	var dep *Deployment
	if val, ok := h.deployments.Load(depID); ok {
		dep = val.(*Deployment)
	} else {
		dep = h.chrootEnsureDeployment(depID)
	}
	if dep == nil {
		return nil, "", false
	}
	dep.mu.Lock()
	defer dep.mu.Unlock()
	return append([]provisioner.RegionSpec(nil), dep.Request.Regions...), dep.Request.SovereignFQDN, true
}

func (h *Handler) treemapSovereigns(ctx context.Context) []treemap.Sovereign {
	sums := h.collectFleetSovereigns(ctx)
	out := make([]treemap.Sovereign, 0, len(sums))
	for _, s := range sums {
		out = append(out, treemap.Sovereign{ID: s.ID, FQDN: s.FQDN, Health: s.Health, CreatedAt: s.CreatedAt})
	}
	return out
}
