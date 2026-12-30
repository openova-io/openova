// Package handler — compliance_runtime.go: the by-name policy route of the
// compliance aggregator.
//
// The runtime detections are read by package compliance: the sensor's
// side-car publishes them to NATS, adapters.Runtime consumes them, and route
// R13 (GET .../compliance/runtime) lists them (CMP-101). The route that read
// them from Kubernetes Events on each request is deleted, and so are the two
// request-time routes of the scanner's reports (sbom and sbom/summary,
// CMP-091). Nothing in this file reads a cluster.
package handler

import (
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"
)

// HandleCompliancePolicyByName — GET /api/v1/sovereigns/{id}/compliance/policies/{name}
//
// Returns the row GET /compliance/policies lists for that name, from the
// aggregator only (policy objects, reports, the weights of the last ingest):
// nothing is read from the cluster per request. 404 + `{"error": "policy
// not found"}` for a name the aggregator does not hold (or saw deleted).
func (h *Handler) HandleCompliancePolicyByName(w http.ResponseWriter, r *http.Request) {
	if h.compliance == nil {
		http.Error(w, "compliance handler not wired", http.StatusServiceUnavailable)
		return
	}
	clusterID := chi.URLParam(r, "id")
	if clusterID == "" {
		http.Error(w, "missing sovereign id", http.StatusBadRequest)
		return
	}
	name := strings.TrimSpace(chi.URLParam(r, "name"))
	if name == "" {
		http.Error(w, "missing policy name", http.StatusBadRequest)
		return
	}
	clusterID = h.resolveChrootClusterID(clusterID)

	for _, view := range h.compliance.policiesFor(r.Context(), clusterID) {
		if view.Name == name {
			writeJSON(w, http.StatusOK, view)
			return
		}
	}
	writeJSON(w, http.StatusNotFound, map[string]string{"error": "policy not found"})
}
