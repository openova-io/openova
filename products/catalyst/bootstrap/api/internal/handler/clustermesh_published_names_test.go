package handler

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"strconv"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/sitetunnel"
)

// The names and ids the two packs of a Huawei + AWS pair publish, each
// applied as a group of one region: the Huawei group is given an empty mesh
// name (the request of one region derives none) and names itself
// `<stem>-<code with its digits removed>`, id 233; the AWS group names itself
// `<first label>-<code>`, id 233 + its index. The parent's own derivation
// would give `pairsov-mesh` and `pairsov-eu-central` instead.
const (
	pairHuaweiCode    = "site-a1"
	pairHuaweiCluster = "pairsov-site-a"
	pairHuaweiID      = 233
	pairAWSCode       = "eu-central-1"
	pairAWSCluster    = "pairsov-eu-central-1"
	pairAWSID         = 234
)

// pairRegistryEntry is one region of the merged network registry in the
// contract's field names, as the engine leaves it in Result.NetworkRegistry.
type pairRegistryEntry struct {
	Code         string         `json:"code"`
	ClusterName  string         `json:"clusterName"`
	ClusterID    int            `json:"clusterID"`
	NodeCIDR     string         `json:"nodeCIDR"`
	PodCIDR      string         `json:"podCIDR"`
	MeshEndpoint map[string]any `json:"meshEndpoint"`
	SiteTunnel   map[string]any `json:"siteTunnel"`
}

// pairRegistryEntries returns the two published regions. Each carries a mesh
// endpoint so the site tunnel's entry check reaches the name match (a group
// of one region publishing none is a separate finding).
func pairRegistryEntries() []pairRegistryEntry {
	region := func(code, cluster string, id, i int) pairRegistryEntry {
		gw := "10." + strconv.Itoa(i) + ".0.10"
		return pairRegistryEntry{
			Code: code, ClusterName: cluster, ClusterID: id,
			NodeCIDR:     "10." + strconv.Itoa(i) + ".0.0/16",
			PodCIDR:      "10." + strconv.Itoa(100+i) + ".0.0/16",
			MeshEndpoint: map[string]any{"port": 2379, "ips": []string{gw + "/32"}},
			SiteTunnel: map[string]any{
				"endpoint": "192.0.2." + strconv.Itoa(10+i), "port": sitetunnel.DefaultListenPort,
				"gatewayAddress": gw, "tunnelAddress": "10." + strconv.Itoa(i) + ".255.1/32",
			},
		}
	}
	return []pairRegistryEntry{
		region(pairHuaweiCode, pairHuaweiCluster, pairHuaweiID, 0),
		region(pairAWSCode, pairAWSCluster, pairAWSID, 1),
	}
}

func marshalPairRegistry(t *testing.T, entries []pairRegistryEntry) string {
	t.Helper()
	b, err := json.Marshal(map[string]any{"regions": entries, "mtu": 1400})
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// newPairFixture builds the deployment record of a Huawei + AWS pair as the
// engine leaves it: two regions of two providers, no mesh name in the
// request, the merged registry of both groups in Result.NetworkRegistry, a
// kubeconfig and fake clients per region.
func newPairFixture(t *testing.T, regions []provisioner.RegionSpec, registry string) *testFixture {
	t.Helper()
	dir := t.TempDir()
	const depID = "deppairtest"
	fx := &testFixture{
		dir:        dir,
		clients:    map[string]kubernetes.Interface{},
		dynClients: map[string]dynamic.Interface{},
	}
	secondaries := map[string]string{}
	for i := range regions {
		key := regionKeyFromSpec(regions[i], i)
		kc := writeFakeKubeconfig(t, dir, depID, key)
		fx.clients[kc] = buildFakeClusterMeshCluster(t, i, len(regions), true)
		fx.dynClients[kc] = newFakeKustomizationDynClient(t, buildBootstrapKitKustomization(defaultBootstrapKitSubstitute()))
		if i == 0 {
			fx.primaryKubeconfigPath = kc
			continue
		}
		secondaries[key] = kc
		if fx.secondaryKubeconfigPath == "" {
			fx.secondaryKubeconfigPath = kc
		}
	}
	fx.dep = &Deployment{
		ID:        depID,
		Status:    "ready",
		StartedAt: time.Now(),
		eventsCh:  make(chan provisioner.Event, 256),
		done:      make(chan struct{}),
		Request: provisioner.Request{
			SovereignFQDN: "pairsov.example.test",
			Provider:      regions[0].Provider,
			ClusterMeshID: pairHuaweiID,
			Regions:       regions,
		},
		Result: &provisioner.Result{
			SovereignFQDN:   "pairsov.example.test",
			KubeconfigPath:  fx.primaryKubeconfigPath,
			NetworkRegistry: registry,
		},
		secondaryKubeconfigPaths: secondaries,
	}
	fx.handler = &Handler{log: silentLogger(), kubeconfigsDir: dir}
	fx.handler.deployments.Store(fx.dep.ID, fx.dep)
	return fx
}

func huaweiAWSPairRegions() []provisioner.RegionSpec {
	return []provisioner.RegionSpec{
		{Provider: "huawei", CloudRegion: pairHuaweiCode, Role: "primary"},
		{Provider: "aws", CloudRegion: pairAWSCode, Role: "secondary"},
	}
}

// TestAutoEstablishClusterMesh_PairTunnelEntriesMatchThePublishedClusters —
// the cross-region step of a Huawei + AWS pair, through its real entry: the
// site-tunnel entries the step takes from the record each match the region
// that published them, so the tunnel is written to both regions (each with
// its own gateway and the peer's published name) and the step ends on the
// tunnel not answering, never on "no region of the deployment carries that
// cluster name"; the record names both clusters by their published names.
func TestAutoEstablishClusterMesh_PairTunnelEntriesMatchThePublishedClusters(t *testing.T) {
	entries := pairRegistryEntries()
	fx := newPairFixture(t, huaweiAWSPairRegions(), marshalPairRegistry(t, entries))
	defer installClusterMeshClientFactory(fx.clients)()
	defer installClusterMeshDynamicClientFactory(fx.dynClients)()
	kubeconfigs := []string{fx.primaryKubeconfigPath, fx.secondaryKubeconfigPath}
	// Each region's agent has published its public key (and no handshake
	// yet), so the tunnel names its peer and does not answer.
	for i, kc := range kubeconfigs {
		cm := &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Namespace: sitetunnel.StatusNamespace, Name: sitetunnel.StatusName},
			Data:       map[string]string{sitetunnel.StatusKeyPublicKey: base64.StdEncoding.EncodeToString([]byte(strings.Repeat(string(rune('e'+i)), 32)))},
		}
		if _, err := fx.clients[kc].CoreV1().ConfigMaps(sitetunnel.StatusNamespace).Create(context.Background(), cm, metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_, converged, err := fx.handler.autoEstablishClusterMesh(ctx, fx.dep)
	if err != nil && strings.Contains(err.Error(), "no region of the deployment carries that cluster name") {
		t.Fatalf("the published entries match no region of the pair: %v\n%s", err, dumpClusterMeshEvents(fx.dep))
	}
	if err == nil || converged || !strings.Contains(err.Error(), "not answering in both directions") {
		t.Fatalf("converged=%v err=%v, want the tunnel written and not answering\n%s", converged, err, dumpClusterMeshEvents(fx.dep))
	}
	for i, e := range entries {
		if !hasClusterMeshEvent(fx.dep, "warn", strconv.Quote(e.ClusterName), "not answering", "stays up alone") {
			t.Errorf("the record does not name cluster %q (region %s):\n%s", e.ClusterName, e.Code, dumpClusterMeshEvents(fx.dep))
		}
		sub := substituteOf(t, fx, kubeconfigs[i], bootstrapKitKustomizationName)
		var value []sitetunnel.TunnelValue
		if err := json.Unmarshal([]byte(sub[sitetunnel.KeyTunnel]), &value); err != nil || len(value) != 1 {
			t.Fatalf("region %s: tunnel value %q: %v", e.Code, sub[sitetunnel.KeyTunnel], err)
		}
		peer := entries[1-i]
		if got, want := value[0].NodeAddress, e.SiteTunnel["gatewayAddress"]; got != want {
			t.Errorf("region %s carries the tunnel of node address %q, want its own gateway %q", e.Code, got, want)
		}
		if len(value[0].Peers) != 1 || value[0].Peers[0].Name != peer.ClusterName {
			t.Errorf("region %s: tunnel peers %+v, want the one peer %q", e.Code, value[0].Peers, peer.ClusterName)
		}
	}
}
