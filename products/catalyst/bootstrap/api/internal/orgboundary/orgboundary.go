// Package orgboundary reads the state of an Organization's substrate from its
// custom resource: the phase of its boundary, whether that is Ready, and whether
// its vCluster is up while another part is still missing.
package orgboundary

import (
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/intent"
)

// Boundary phases. These mirror the org-controller's ladder
// (core/controllers/organization/internal/controller/organization_controller.go
// vclusterReadiness): Pending → Provisioning → Ready, plus Failed.
const (
	PhaseReady        = "Ready"
	PhaseProvisioning = "Provisioning"
	PhasePending      = "Pending"
	PhaseFailed       = "Failed"
)

// PhaseFromCR derives the observed boundary phase from an
// Organization CR. Both boundary shapes are covered by the SAME read, because
// the org-controller reports them differently (#5489):
//
//   - vCluster-backed (every Organization authored now — orgIsolation, on
//     every plan and for both kinds): `status.vcluster.phase` carries the
//     ladder — the controller only stamps that block when it actually
//     authors a vCluster.
//   - host-namespace-backed (Organizations authored before every plan became
//     vCluster-backed): NO vcluster block was ever written, so readiness is
//     the top-level Ready condition the controller stamps once the `<slug>`
//     namespace exists.
//
// Returns "" ONLY for an object that carries no status at all — an honest
// "the controller has not observed this object yet", which is exactly what
// a walked Organization looked like seconds after create.
func PhaseFromCR(obj *unstructured.Unstructured) string {
	if obj == nil {
		return ""
	}
	if phase, _, _ := unstructured.NestedString(obj.Object, "status", "vcluster", "phase"); strings.TrimSpace(phase) != "" {
		switch strings.ToLower(strings.TrimSpace(phase)) {
		case "ready":
			return PhaseReady
		case "failed":
			return PhaseFailed
		case "provisioning":
			return PhaseProvisioning
		default:
			return PhasePending
		}
	}
	// Host-namespace-backed CR (authored before every plan became
	// vCluster-backed): the Ready condition is the boundary signal.
	conds, _, _ := unstructured.NestedSlice(obj.Object, "status", "conditions")
	for _, c := range conds {
		cm, ok := c.(map[string]any)
		if !ok {
			continue
		}
		ctype, _ := cm["type"].(string)
		if !strings.EqualFold(ctype, "Ready") {
			continue
		}
		cstatus, _ := cm["status"].(string)
		if strings.EqualFold(cstatus, "True") {
			return PhaseReady
		}
		// An explicit Ready=False means the controller HAS observed the
		// object and is still working on it.
		return PhaseProvisioning
	}
	return ""
}

// Observe returns the phase of the Organization's boundary, whether it is Ready,
// and whether its vCluster is up. The last is true for a Ready boundary, and for
// one that misses another part (Ready=False ProvisioningIncomplete,
// intent.VClusterReady): the certificate of its hosts comes minutes later, and
// its Applications need not wait for it (NET-632). An object being deleted is
// never Ready, whatever its status says.
func Observe(obj *unstructured.Unstructured) (phase string, ready, vclusterReady bool) {
	if obj.GetDeletionTimestamp() != nil {
		return "Deleting", false, false
	}
	phase = PhaseFromCR(obj)
	ready = phase == PhaseReady
	return phase, ready, ready || intent.VClusterReady(obj)
}

// StepFor maps an observed boundary phase onto the wire step value
// the SPA renders. An UNOBSERVED boundary ("") is "pending" — the honest
// rendering of "this has not been seen to exist", never "done".
func StepFor(phase string) string {
	switch phase {
	case PhaseReady:
		return "done"
	case PhaseFailed:
		return "failed"
	default:
		return "pending"
	}
}
