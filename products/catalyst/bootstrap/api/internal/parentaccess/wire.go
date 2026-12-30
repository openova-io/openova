package parentaccess

import (
	"context"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/cutoverreconcile"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/k8scache"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/registrypivot"
)

// InstallationOf reads the regions that the cutover itself proves, and the copy
// that the console's lists are answered from.
func InstallationOf(cutover cutoverreconcile.Ops, regions registrypivot.RegionsFunc, lists *k8scache.Factory) Installation {
	return Installation{Cutover: cutover, Regions: SourcesOf(regions), Nodes: NodesOf(lists)}
}

// SourcesOf reads the regions that the cutover itself proves.
func SourcesOf(regions registrypivot.RegionsFunc) Sources {
	return func(ctx context.Context) ([]Source, []string) {
		list, missing := regions(ctx)
		out := make([]Source, 0, len(list))
		for _, r := range list {
			out = append(out, Source{Name: r.Name, Core: r.Client})
		}
		return out, missing
	}
}

// NodesOf reads the copy that the console's lists are answered from.
func NodesOf(f *k8scache.Factory) Nodes {
	if f == nil {
		return nil
	}
	return func() map[types.UID]time.Time {
		out := map[types.UID]time.Time{}
		for _, id := range f.Clusters() {
			// A region whose list is refused is absent: its rows are not read.
			nodes, _, _ := f.List(id, "node", labels.Everything())
			for _, n := range nodes {
				if at := dated(n); at.After(out[n.GetUID()]) {
					out[n.GetUID()] = at
				}
			}
		}
		return out
	}
}

func dated(node *unstructured.Unstructured) time.Time {
	conditions, _, _ := unstructured.NestedSlice(node.Object, "status", "conditions")
	for _, c := range conditions {
		if m, ok := c.(map[string]any); ok && m["type"] == "Ready" {
			text, _ := m["lastHeartbeatTime"].(string)
			at, _ := time.Parse(time.RFC3339, text)
			return at
		}
	}
	return time.Time{}
}
