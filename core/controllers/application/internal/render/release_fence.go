package render

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"sort"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// The release fence: products that are installed beside each other in one
// Organization namespace are closed to each other.
//
// Every release of an Application carries one CiliumNetworkPolicy that
// denies its pods each endpoint of the same namespace with a release label
// (ReleaseLabel) or a database label (DatabaseLabel) that is not one of the
// Application's OWN names. The rule names no sibling: a product installed
// later is closed from the first second, and no release is edited when it
// comes or goes.
//
// The policy only takes away. enableDefaultDeny is false for both
// directions, so selecting the pods switches no default on, and there is no
// allow rule in it: what the Organization's other policies open (the gateway,
// the cluster DNS, outside hosts) stays as it was. Cilium evaluates a deny
// before every allow, so no allow of the namespace can undo it.
const (
	// ReleaseLabel carries the Helm release name on the pods a chart
	// renders, and the Cluster name on the pods of a CNPG database.
	ReleaseLabel = "app.kubernetes.io/instance"
	// DatabaseLabel carries the Cluster name on the pods of a CNPG database.
	DatabaseLabel = "cnpg.io/cluster"

	// policyClusterLabel names the member of the cluster mesh. A selector
	// that does not name it means "this cluster" only; `Exists` makes the
	// deny reach the same namespace in the other region as well.
	policyClusterLabel = "io.cilium.k8s.policy.cluster"

	releaseFenceSuffix = "-release-fence"

	// helmReleaseNameMax is the longest release name Helm accepts.
	helmReleaseNameMax = 53
	// labelValueMax is the longest value of a Kubernetes label.
	labelValueMax = 63
)

// HelmReleaseName is the name under which helm-controller installs hr:
// spec.releaseName when it is set, else [<targetNamespace>-]<name>. A name
// longer than Helm accepts is shortened the way helm-controller does it: the
// first 40 characters, a dash and 12 characters of the SHA-256 of the whole
// name.
func HelmReleaseName(hr *unstructured.Unstructured) string {
	name, _, _ := unstructured.NestedString(hr.Object, "spec", "releaseName")
	if name == "" {
		name = hr.GetName()
		if ns, _, _ := unstructured.NestedString(hr.Object, "spec", "targetNamespace"); ns != "" {
			name = ns + "-" + name
		}
	}
	return shortReleaseName(name)
}

func shortReleaseName(name string) string {
	if len(name) <= helmReleaseNameMax {
		return name
	}
	sum := sha256.Sum256([]byte(name))
	return name[:40] + "-" + hex.EncodeToString(sum[:])[:12]
}

// HelmReleaseNamespace is the namespace the pods of hr run in.
func HelmReleaseNamespace(hr *unstructured.Unstructured) string {
	if ns, _, _ := unstructured.NestedString(hr.Object, "spec", "targetNamespace"); ns != "" {
		return ns
	}
	return hr.GetNamespace()
}

// ReleaseFence is the fence of one release. own is every name of the
// Application: its releases, the instances bound to it, and the database
// Clusters of all of them. The release itself is always own, whatever the
// caller passes: a release never fences itself.
func ReleaseFence(hr *unstructured.Unstructured, own []string) (*unstructured.Unstructured, error) {
	release := HelmReleaseName(hr)
	if release == "" {
		return nil, fmt.Errorf("release fence: HelmRelease %s/%s has no release name", hr.GetNamespace(), hr.GetName())
	}
	names := map[string]bool{release: true}
	for _, n := range own {
		// A longer string can be no label value, and the API server would
		// refuse the whole policy for it.
		if n != "" && len(n) <= labelValueMax {
			names[n] = true
		}
	}
	sorted := make([]string, 0, len(names))
	for n := range names {
		sorted = append(sorted, n)
	}
	sort.Strings(sorted)

	labels := map[string]interface{}{}
	for k, v := range hr.GetLabels() {
		labels[k] = v
	}
	return &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "cilium.io/v2",
		"kind":       "CiliumNetworkPolicy",
		"metadata": map[string]interface{}{
			"name":      release + releaseFenceSuffix,
			"namespace": HelmReleaseNamespace(hr),
			"labels":    labels,
		},
		"spec": map[string]interface{}{
			"description":       "The pods of this release open no other release and no other database of the same namespace.",
			"endpointSelector":  map[string]interface{}{"matchLabels": map[string]interface{}{ReleaseLabel: release}},
			"enableDefaultDeny": map[string]interface{}{"ingress": false, "egress": false},
			"egressDeny": []interface{}{map[string]interface{}{
				"toEndpoints": []interface{}{
					foreignEndpoints(ReleaseLabel, sorted),
					foreignEndpoints(DatabaseLabel, sorted),
				},
			}},
		},
	}}, nil
}

// foreignEndpoints selects the endpoints of the policy's own namespace that
// carry label with a value outside own.
func foreignEndpoints(label string, own []string) map[string]interface{} {
	values := make([]interface{}, 0, len(own))
	for _, n := range own {
		values = append(values, n)
	}
	return map[string]interface{}{"matchExpressions": []interface{}{
		map[string]interface{}{"key": policyClusterLabel, "operator": "Exists"},
		map[string]interface{}{"key": label, "operator": "Exists"},
		map[string]interface{}{"key": label, "operator": "NotIn", "values": values},
	}}
}
