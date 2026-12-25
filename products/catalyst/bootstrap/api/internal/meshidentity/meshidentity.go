// Package meshidentity is the Cilium cluster name and cluster id each region
// of a deployment carries in the cross-region mesh: for a deployment of more
// than one provider, the ones the pack of the region's provider group
// published in the merged network registry; for one provider, the ones the
// parent derives exactly as the single pack derives them.
package meshidentity

import (
	"fmt"
	"strings"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
)

// OfRegion returns the cluster name and cluster id of rs, the region at
// position idx of the deployment's regions (idx 0 is the primary).
//
// published is the merged network registry the provider groups' packs
// published (Result.RegistryEntries: nil for a deployment of one provider, or
// before a registry is recorded). When it is non-nil, the name — and the id,
// when the entry carries one — is the one the pack of rs's group published for
// its code, because that pack named the cluster itself and its cilium-config
// carries that name; nothing is derived. A region with no entry, or an entry
// with no clusterName, returns an error and no name. When published is nil,
// the name and id are derived exactly as the single pack derives them
// (DeriveClusterMeshName / DeriveSecondaryClusterMeshName / DeriveClusterMeshID).
func OfRegion(req provisioner.Request, published []provisioner.RegistryEntry, rs provisioner.RegionSpec, idx int) (name string, id int, err error) {
	// Cilium cluster IDs are deterministic: primary gets the derived id,
	// each secondary gets primary+1, primary+2, … (matching infra
	// /hetzner/main.tf's allocation). When req.ClusterMeshID is unset
	// (operator submitted the canonical multi-region body without pinning
	// IDs), derive via the same hash main.tf uses so the orchestrator +
	// tofu + cilium-config agree byte-identically. Caught on t125
	// (2026-05-16): primaryID stayed 0 → every peer's clusterName fell back
	// to req.ClusterMeshName which was also empty → empty-string key in
	// cilium-clustermesh Secret → "Invalid value" Create rejection.
	primaryID := provisioner.DeriveClusterMeshID(req)
	if idx == 0 {
		id = primaryID
	} else if primaryID != 0 {
		id = primaryID + idx
	}

	if published != nil {
		e, ok := provisioner.EntryOfRegion(published, rs)
		switch {
		case !ok:
			return "", id, fmt.Errorf("the merged network registry publishes no entry for region %q (code %q)", rs.CloudRegion, rs.Code)
		case strings.TrimSpace(e.ClusterName) == "":
			return "", id, fmt.Errorf("the entry the pack published for region code %q carries no clusterName", e.Code)
		}
		if e.ClusterID != 0 {
			id = e.ClusterID
		}
		return strings.TrimSpace(e.ClusterName), id, nil
	}

	if name = strings.TrimSpace(rs.ClusterMeshName); name != "" {
		return name, id, nil
	}
	if idx == 0 {
		if name = strings.TrimSpace(req.ClusterMeshName); name == "" {
			name = provisioner.DeriveClusterMeshName(req)
		}
		return name, id, nil
	}
	// Match tofu's `secondary_region_cluster_mesh_name` local exactly:
	// `<sovereign-stem>-<region-stem-no-digits>` (e.g. `t129-nbg`). Tofu
	// sets the SECONDARY's cilium-config cluster.name to this value via
	// CLUSTER_MESH_NAME envsubst; the orchestrator MUST use the same string
	// as the peer-name key in `cilium-clustermesh` so the agent's
	// `cilium/cluster-config/v1/<peer-name>` etcd query hits an existing
	// key. Caught on t129 (2026-05-16): orchestrator used
	// `<primary>-<region-key>` (e.g. `t129-mesh-nbg1-1`) but actual
	// cluster.name was `t129-nbg` → agent got `failed to retrieve cluster
	// configuration: not found`.
	return provisioner.DeriveSecondaryClusterMeshName(req, rs), id, nil
}
