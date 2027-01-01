// Package orgstatus reads what the organization-controller reports on an
// Organization's status.
package orgstatus

import (
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// NotReady is what the organization-controller says while it cannot
// bring the Organization to Ready: the message of the Ready condition, empty
// when it is not False. It is the sovereign-admin's reading: what has to be
// done by a person stands there.
func NotReady(obj *unstructured.Unstructured) string {
	conds, _, _ := unstructured.NestedSlice(obj.Object, "status", "conditions")
	for _, c := range conds {
		cm, ok := c.(map[string]any)
		if !ok || cm["type"] != "Ready" || cm["status"] != "False" {
			continue
		}
		message, _ := cm["message"].(string)
		return strings.TrimSpace(message)
	}
	return ""
}

// Isolation reports the boundary primitive the organization-controller
// was OBSERVED to have authored for this Organization — "vcluster",
// "namespace", or "" when the controller has not reconciled the object yet.
//
// #6145 (UAT row 101). `isolation` renders on the Organization identity card
// as a statement about infrastructure, so it has to be MEASURED. Until this
// function existed every producer of the field answered from intent: the BSS
// door persisted the request's declaration (organization_provisioning.go
// resolveOrgShape) and the CR read path mirrored the then-current plan-keyed
// tier gate. That produced `Isolation: Vcluster` for an
// Organization whose bp-keycloak/bp-agenity StatefulSets ran in the host
// namespace with no vCluster anywhere on the cluster.
//
// The org-controller is the only component that authors the boundary, and it
// records what it authored: `vclusterStatusFor`
// (core/controllers/organization/internal/controller/organization_controller.go)
// stamps `status.vcluster{name,hostCluster,phase}` for a vCluster-backed Org
// and the ZERO VALUE for a host-namespace one (#5489). So:
//
//   - a non-empty name OR phase is POSITIVE evidence a vCluster was authored;
//   - their absence is evidence of a host namespace ONLY once the controller
//     has actually processed the object, which `status.observedGeneration`
//     reports. An untouched CR is byte-identical to a namespace-backed one,
//     and answering "namespace" for it would report every freshly created
//     Organization as host-namespace-backed. That case returns "" and the
//     caller falls back to orgIsolation.
//
// Every Organization is vCluster-backed now (orgIsolation), so the "namespace"
// branch is reachable only for a CR last reconciled by a controller that
// predates that — an Organization that really was authored onto the host
// namespace. It stays an OBSERVATION of that CR, never a plan rule: this
// function reads what the controller stamped and never rewrites a measured
// absence into the constant.
//
// The read is on the VALUE, never the key. The walked CR carries
// `status.vcluster: {}` — an EMPTY block — so `NestedMap(...)` finding the key
// says nothing at all, and a presence test would report "vcluster" for exactly
// the Organization this row is about.
func Isolation(obj *unstructured.Unstructured) string {
	if obj == nil {
		return ""
	}
	if vc, found, _ := unstructured.NestedMap(obj.Object, "status", "vcluster"); found {
		name, _ := vc["name"].(string)
		phase, _ := vc["phase"].(string)
		if strings.TrimSpace(name) != "" || strings.TrimSpace(phase) != "" {
			return "vcluster"
		}
	}
	if gen, found, _ := unstructured.NestedInt64(obj.Object, "status", "observedGeneration"); found && gen > 0 {
		return "namespace"
	}
	return ""
}
