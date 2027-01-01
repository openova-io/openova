// Package handler — networking.go: the wiring of the networking page
// (internal/networkview).
package handler

import (
	"net/http"

	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/networkview"
)

// cmGVR is the canonical ConfigMap GVR: a ConfigMap is read from the cluster's own
// API, the cache strips its data.
var cmGVR = schema.GroupVersionResource{Version: "v1", Resource: "configmaps"}

func (h *Handler) networkViews() *networkview.API { return &networkview.API{Scope: h.scope()} }

func (h *Handler) HandleNetworkingPolicies(w http.ResponseWriter, r *http.Request) {
	h.networkViews().Policies(w, r)
}

func (h *Handler) HandleNetworkingClusterMesh(w http.ResponseWriter, r *http.Request) {
	h.networkViews().ClusterMesh(w, r)
}

func (h *Handler) HandleNetworkingNetBird(w http.ResponseWriter, r *http.Request) {
	h.networkViews().NetBird(w, r)
}

func (h *Handler) HandleNetworkingHubble(w http.ResponseWriter, r *http.Request) {
	h.networkViews().Hubble(w, r)
}
