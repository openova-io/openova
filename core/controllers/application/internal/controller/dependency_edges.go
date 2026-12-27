package controller

import (
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	topo "github.com/openova-io/openova/core/controllers/application/internal/render"
)

// dependencyRelease is the release of the Application target that a consumer's
// release on cluster (in region) waits for, and whether there is one to wait
// for. Flux in a region sees only the releases of its own region, and a wait
// for a release that never appears there holds the consumer for good. So the
// name comes from what the target recorded:
//
//   - status.perCluster[] (topology fan-out): the release it has in region;
//   - else status.regions[] (per-region path): the release named like the
//     Application, in each region listed;
//   - a target that has recorded neither, or does not exist yet (nil): the name
//     the fan-out gives a first install, so the consumer waits for it.
//
// A target that runs only in other regions has no release to wait for here.
func dependencyRelease(target *unstructured.Unstructured, name, cluster, region string, canonical func(string) (string, error)) (string, bool) {
	convention := topo.HRNameFor(name, cluster)
	if target == nil {
		return convention, true
	}
	if recorded := recordedReleaseNames(target); len(recorded) > 0 {
		here := recorded[region]
		if len(here) == 0 {
			return "", false
		}
		if containsString(here, convention) {
			return convention, true
		}
		return here[0], true
	}
	rows, _, _ := unstructured.NestedSlice(target.Object, "status", "regions")
	if len(rows) == 0 {
		return convention, true
	}
	for _, row := range rows {
		m, _ := row.(map[string]interface{})
		n, _ := m["name"].(string)
		if id, err := canonical(n); err == nil && id == region {
			return name, true
		}
	}
	return "", false
}
