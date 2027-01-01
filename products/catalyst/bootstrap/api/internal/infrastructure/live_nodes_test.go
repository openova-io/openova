package infrastructure

import (
	"context"
	"fmt"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	dynamicfake "k8s.io/client-go/dynamic/fake"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
)

// nodesClient is a cluster of one control-plane Node on version and workers
// Nodes on an older kubelet.
func nodesClient(prefix, version string, workers int) dynamic.Interface {
	scheme := runtime.NewScheme()
	_ = corev1.AddToScheme(scheme)
	node := func(name, kubelet string, labels map[string]string) *corev1.Node {
		return &corev1.Node{
			ObjectMeta: metav1.ObjectMeta{Name: name, Labels: labels},
			Status: corev1.NodeStatus{
				NodeInfo:   corev1.NodeSystemInfo{KubeletVersion: kubelet},
				Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: corev1.ConditionTrue}},
			},
		}
	}
	objs := []runtime.Object{node(prefix+"-server", version, map[string]string{"node-role.kubernetes.io/control-plane": "true"})}
	for i := 0; i < workers; i++ {
		objs = append(objs, node(fmt.Sprintf("%s-agent-%d", prefix, i), "v1.0.0", nil))
	}
	return dynamicfake.NewSimpleDynamicClientWithCustomListKinds(scheme,
		map[schema.GroupVersionResource]string{{Group: "vcluster.com", Version: "v1alpha1", Resource: "vclusters"}: "VClusterList"}, objs...)
}

func twoDeclaredRegions(primary dynamic.Interface, cache K8sCacheReader) LoaderInput {
	return LoaderInput{
		DeploymentID: "dep1", Status: "ready", SovereignFQDN: "sovereign.example", Region: "region-a",
		Regions: []provisioner.RegionSpec{
			{Provider: "example", CloudRegion: "region-a", WorkerSize: "large", WorkerCount: 4},
			{Provider: "example", CloudRegion: "region-b", WorkerSize: "large", WorkerCount: 4},
		},
		DynamicClient: primary, K8sCache: cache,
	}
}

// Both regions were requested with 4 workers and run 5: the list holds the 12
// Nodes the clusters report, under the names the graph counts them by.
func TestLoad_DeclaredRegionsListEveryReportedNode(t *testing.T) {
	a, b := nodesClient("a", "v1.99.1", 5), nodesClient("b", "v1.99.2", 5)
	cache := &fakeK8sCache{clients: map[string]dynamic.Interface{"dep1": a, "dep1-region-b-1": b}}
	regions := Load(context.Background(), twoDeclaredRegions(a, cache)).Topology.Regions
	if len(regions) != 2 {
		t.Fatalf("regions: got %d want 2", len(regions))
	}
	ids := map[string]bool{}
	for i, want := range []string{"v1.99.1", "v1.99.2"} {
		c := regions[i].Clusters[0]
		if c.Version != want {
			t.Errorf("%s version: got %q want %q", regions[i].Name, c.Version, want)
		}
		if c.NodeCount != 6 {
			t.Errorf("%s nodeCount: got %d want 6", regions[i].Name, c.NodeCount)
		}
		pools := map[string]NodePool{}
		for _, p := range c.NodePools {
			pools[p.ID] = p
		}
		if p := pools["pool-worker-"+regions[i].Name]; p.DesiredSize != 4 || p.CurrentSize != 5 {
			t.Errorf("worker pool: got %+v want 4 declared, 5 running", p)
		}
		for _, n := range c.Nodes {
			ids[n.ID] = true
			if _, ok := pools[n.NodePoolID]; !ok {
				t.Errorf("node %s names pool %q, which is not listed", n.ID, n.NodePoolID)
			}
			if n.Role == "worker" && n.SKU != "large" {
				t.Errorf("node %s SKU: got %q want the declared one", n.ID, n.SKU)
			}
		}
	}
	if len(ids) != 12 || !ids["a-server"] || !ids["b-agent-4"] {
		t.Errorf("node ids: got %v want the 12 reported names", ids)
	}
}

// Workers that joined a region declared without any get their pool.
func TestLoad_WorkersOfARegionDeclaredWithNone(t *testing.T) {
	in := twoDeclaredRegions(nodesClient("a", "v1.99.1", 2), nil)
	in.Regions = in.Regions[:1]
	in.Regions[0].WorkerCount = 0
	c := Load(context.Background(), in).Topology.Regions[0].Clusters[0]
	if len(c.NodePools) != 2 || c.NodePools[1].DesiredSize != 0 || c.NodePools[1].CurrentSize != 2 {
		t.Errorf("pools: got %+v want a worker pool of 0 declared, 2 running", c.NodePools)
	}
}

// No cluster answers yet: the declared rows stand and no version is made up.
func TestLoad_NoClusterAnswers(t *testing.T) {
	for _, r := range Load(context.Background(), twoDeclaredRegions(nil, nil)).Topology.Regions {
		if c := r.Clusters[0]; c.Version != "" || c.NodeCount != 5 {
			t.Errorf("%s: got version %q and %d nodes, want none and the 5 declared", r.Name, c.Version, c.NodeCount)
		}
	}
}

// Without a client of its own a second region never shows the first one's Nodes.
func TestLoad_SecondRegionNeverTakesThePrimarysNodes(t *testing.T) {
	regions := Load(context.Background(), twoDeclaredRegions(nodesClient("a", "v1.99.1", 5), nil)).Topology.Regions
	if c := regions[0].Clusters[0]; c.Version != "v1.99.1" || c.NodeCount != 6 {
		t.Errorf("primary: got %q and %d nodes", c.Version, c.NodeCount)
	}
	if c := regions[1].Clusters[0]; c.Version != "" || c.Nodes[0].ID != "node-cp-region-b" {
		t.Errorf("second region: got %q and node %q, want its declared rows", c.Version, c.Nodes[0].ID)
	}
}

// The live path (no declared regions) reports the cluster's version as well.
func TestLoad_LivePathReportsTheVersion(t *testing.T) {
	in := LoaderInput{DeploymentID: "dep1", Status: "ready", SovereignFQDN: "sovereign.example", DynamicClient: nodesClient("a", "v1.99.1", 1)}
	if v := Load(context.Background(), in).Topology.Regions[0].Clusters[0].Version; v != "v1.99.1" {
		t.Errorf("version: got %q want v1.99.1", v)
	}
}
