package clusterread

import (
	"path/filepath"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
)

// nodeWithLabels is a Node object that carries only labels.
func nodeWithLabels(labels map[string]interface{}) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "v1",
		"kind":       "Node",
		"metadata":   map[string]interface{}{"name": "node-1", "labels": labels},
	}}
}

// TestFlattenK8sListItems_NodeRegionFromProfileLabels: the region of a node
// is the standard topology label first; a node without the standard labels
// takes the region label its cloud's profile names
// (spec.compute.nodeRegionLabels of the repository's hetzner profile); a node
// with neither has no region.
func TestFlattenK8sListItems_NodeRegionFromProfileLabels(t *testing.T) {
	dir := provisioner.ProvidersDir
	provisioner.ProvidersDir = filepath.Join("..", "..", "..", "..", "..", "..", "infra", "providers")
	t.Cleanup(func() { provisioner.ProvidersDir = dir })
	cases := []struct {
		name   string
		labels map[string]interface{}
		want   interface{}
	}{
		{"standard label wins over the profile label", map[string]interface{}{
			"topology.kubernetes.io/region":   "eu-central",
			"instance.hetzner.cloud/location": "fsn1",
		}, "eu-central"},
		{"profile label when no standard label", map[string]interface{}{
			"instance.hetzner.cloud/location": "nbg1",
		}, "nbg1"},
		{"second profile label when the first is absent", map[string]interface{}{
			"csi.hetzner.cloud/location": "hel1",
		}, "hel1"},
		{"no region label at all", map[string]interface{}{
			"node.kubernetes.io/instance-type": "cx23",
		}, nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			out := FlattenItems("node", []*unstructured.Unstructured{nodeWithLabels(c.labels)})
			if got := out[0].Object["region"]; got != c.want {
				t.Fatalf("region = %v, want %v", got, c.want)
			}
		})
	}
}
