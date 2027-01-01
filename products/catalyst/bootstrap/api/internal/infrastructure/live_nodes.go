// live_nodes.go: what a cluster itself reports about its Nodes.
package infrastructure

import (
	"context"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/dynamic"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
)

const (
	roleControlPlane = "control-plane"
	roleWorker       = "worker"
)

// listLiveNodes returns the Nodes the cluster behind client reports, or nil
// when there is no client or the cluster does not answer. A panic of a test
// client without the Node list kind counts as no answer (as in loadVClusters).
func listLiveNodes(ctx context.Context, client dynamic.Interface) (items []unstructured.Unstructured) {
	if client == nil {
		return nil
	}
	defer func() {
		if recover() != nil {
			items = nil
		}
	}()
	listCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	list, err := client.Resource(nodeGVR).List(listCtx, metav1.ListOptions{})
	if err != nil || list == nil {
		return nil
	}
	return list.Items
}

// liveNode maps one reported Node to its topology row. The id is the bare
// Node name, so that the architecture graph folds this row into the same
// Node of its own Kubernetes snapshot instead of drawing it twice.
func liveNode(n unstructured.Unstructured, status, region string) Node {
	labels := n.GetLabels()
	role := roleWorker
	if _, ok := labels["node-role.kubernetes.io/control-plane"]; ok {
		role = roleControlPlane
	} else if _, ok := labels["node-role.kubernetes.io/master"]; ok {
		role = roleControlPlane
	}
	sku := labels["node.kubernetes.io/instance-type"]
	if sku == "" {
		sku = labels["beta.kubernetes.io/instance-type"]
	}
	ip := ""
	addrs, _, _ := unstructuredAddresses(n.Object)
	for _, a := range addrs {
		if m, ok := a.(map[string]any); ok && m["type"] == "InternalIP" {
			ip, _ = m["address"].(string)
			break
		}
	}
	switch nodeReadyStatus(n.Object) {
	case "True":
		status = "healthy"
	case "False":
		status = "degraded"
	}
	return Node{
		ID:         n.GetName(),
		Name:       n.GetName(),
		SKU:        sku,
		Region:     region,
		Role:       role,
		IP:         ip,
		Status:     status,
		NodePoolID: "pool-" + role + "-" + region,
	}
}

// reportedVersion is the Kubernetes version the Nodes report, a control-plane
// Node's before a worker's. Empty when none reports one: never a guess.
func reportedVersion(items []unstructured.Unstructured) string {
	version := ""
	for _, n := range items {
		v, _, _ := unstructured.NestedString(n.Object, "status", "nodeInfo", "kubeletVersion")
		if v == "" {
			continue
		}
		if liveNode(n, "", "").Role == roleControlPlane {
			return v
		}
		if version == "" {
			version = v
		}
	}
	return version
}

// liveRegionNodes returns the Node rows and pools of a declared region from
// the Nodes its cluster reports. The pools keep the declared ids and desired
// sizes; their current size is the number of reported Nodes.
func liveRegionNodes(in LoaderInput, rs provisioner.RegionSpec, items []unstructured.Unstructured) ([]Node, []NodePool) {
	poolIDs := map[string]string{
		roleControlPlane: "pool-cp-" + rs.CloudRegion,
		roleWorker:       "pool-worker-" + rs.CloudRegion,
	}
	declaredSKU := map[string]string{roleControlPlane: rs.ControlPlaneSize, roleWorker: rs.WorkerSize}
	count := map[string]int{}
	nodes := make([]Node, 0, len(items))
	for _, item := range items {
		n := liveNode(item, in.Status, rs.CloudRegion)
		n.NodePoolID = poolIDs[n.Role]
		// k3s labels a Node "k3s" where no cloud controller names its size.
		if n.SKU == "" || n.SKU == "k3s" {
			n.SKU = declaredSKU[n.Role]
		}
		count[n.Role]++
		nodes = append(nodes, n)
	}

	pools := buildNodePools(in, rs)
	if rs.WorkerCount == 0 && count[roleWorker] > 0 {
		pools = append(pools, workerPool(in, rs))
	}
	for i := range pools {
		pools[i].CurrentSize = count[pools[i].Role]
	}
	return nodes, pools
}
