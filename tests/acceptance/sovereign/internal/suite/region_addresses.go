package suite

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// regionAddresses are the public addresses at which the region serves: the
// address of its gateway and, where it differs, the one of its console gateway,
// which serves the Organizations' applications. Each region publishes both in
// the network registry; the entry of the region is the one with the cluster
// name the region's own network states, because the registry's region code is
// not the region id on every provider.
func regionAddresses(ctx context.Context, region kube.Region) ([]string, error) {
	network, err := configMapValue(ctx, region, "kube-system", "cilium-config", "cluster-name")
	if err != nil {
		return nil, err
	}
	registry, err := configMapValue(ctx, region, "flux-system", sovereignObjectRegistry, "NETWORK_REGISTRY_JSON")
	if err != nil {
		return nil, err
	}
	var doc struct {
		Regions []struct {
			ClusterName    string `json:"clusterName"`
			EdgeAddress    string `json:"edgeAddress"`
			ConsoleAddress string `json:"consoleAddress"`
		} `json:"regions"`
	}
	if err := json.Unmarshal([]byte(registry), &doc); err != nil {
		return nil, fmt.Errorf("the network registry of region %s is not JSON: %w", region.ID, err)
	}
	for _, r := range doc.Regions {
		if r.ClusterName != network {
			continue
		}
		var out []string
		for _, address := range []string{r.EdgeAddress, r.ConsoleAddress} {
			if address != "" && !contains(out, address) {
				out = append(out, address)
			}
		}
		if len(out) == 0 {
			return nil, fmt.Errorf("the network registry publishes no address for cluster %s", network)
		}
		return out, nil
	}
	return nil, fmt.Errorf("the network registry has no region with the cluster name %q", network)
}

// chooseRegionIPs takes the published addresses when every region has them;
// else the bootstrap variables of all regions, never a mix of the two.
func chooseRegionIPs(published, variables map[string][]string) (map[string][]string, string) {
	for id := range variables {
		if len(published[id]) == 0 {
			return variables, TEMPORARY + ": CILIUM_LB_IPAM_CIDRS of the bootstrap variables per region (override: ACCEPT_REGION_IPS)"
		}
	}
	return published, "edgeAddress and consoleAddress of each region in the network registry"
}

// configMapValue is one value of one ConfigMap; a missing or empty one is an error.
func configMapValue(ctx context.Context, region kube.Region, namespace, name, key string) (string, error) {
	maps, err := region.GetList(ctx, "configmaps", namespace)
	if err != nil {
		return "", err
	}
	for _, m := range maps {
		if m.Name() == name {
			if v := m.Str("data", key); v != "" {
				return v, nil
			}
			return "", fmt.Errorf("region %s: ConfigMap %s/%s has no %s", region.ID, namespace, name, key)
		}
	}
	return "", fmt.Errorf("region %s has no ConfigMap %s/%s", region.ID, namespace, name)
}
