package suite

import (
	"context"
	"strings"
	"testing"
)

// fakeAddressRegistry answers for region a: its network has the cluster name
// name, and the registry holds text.
func fakeAddressRegistry(name, text string) map[string]string {
	return map[string]string{
		"a configmaps kube-system": kubeList(obj{"metadata": kubeMeta("kube-system", "cilium-config"), "data": obj{"cluster-name": name}}),
		"a configmaps flux-system": kubeList(obj{"metadata": kubeMeta("flux-system", sovereignObjectRegistry), "data": obj{"NETWORK_REGISTRY_JSON": text}}),
	}
}

func init() {
	// The region codes are no region ids, as on the providers whose id has a prefix.
	const registry = `{"regions":[
		{"code":"one","clusterName":"mesh-1","edgeAddress":"192.0.2.10","consoleAddress":"192.0.2.11"},
		{"code":"two","clusterName":"mesh-2","edgeAddress":"198.51.100.20","consoleAddress":"198.51.100.20"},
		{"code":"three","clusterName":"mesh-3"}]}`
	fakeAnswers["addresses-two-doors"] = fakeAddressRegistry("mesh-1", registry)
	fakeAnswers["addresses-one-door"] = fakeAddressRegistry("mesh-2", registry)
	fakeAnswers["addresses-none"] = fakeAddressRegistry("mesh-3", registry)
	fakeAnswers["addresses-other-cluster"] = fakeAddressRegistry("mesh-9", registry)
	fakeAnswers["addresses-no-name"] = fakeAddressRegistry("", registry)
	fakeAnswers["addresses-not-json"] = fakeAddressRegistry("mesh-1", "regions")
}

func TestRegionAddressesComeFromTheNetworkRegistry(t *testing.T) {
	for scenario, want := range map[string]string{
		"addresses-two-doors":     "192.0.2.10,192.0.2.11",
		"addresses-one-door":      "198.51.100.20",
		"addresses-none":          "publishes no address for cluster mesh-3",
		"addresses-other-cluster": `no region with the cluster name "mesh-9"`,
		"addresses-no-name":       "cilium-config has no cluster-name",
		"addresses-not-json":      "is not JSON",
	} {
		t.Setenv(fakeKubectlEnv, scenario)
		got, err := regionAddresses(context.Background(), fakeRegions(t)[0])
		switch {
		case err != nil && !strings.Contains(err.Error(), want):
			t.Errorf("%s: want an error naming %q, got %v", scenario, want, err)
		case err == nil && strings.Join(got, ",") != want:
			t.Errorf("%s: got %v, want %s", scenario, got, want)
		}
	}
}

func TestPublishedAddressesReplaceTheVariablesOnlyWhole(t *testing.T) {
	variables := map[string][]string{"a": {"10.0.0.1"}, "b": {"10.0.0.2"}}
	both := map[string][]string{"a": {"192.0.2.10"}, "b": {"198.51.100.20"}}
	if m, source := chooseRegionIPs(both, variables); m["b"][0] != "198.51.100.20" || !strings.Contains(source, "network registry") {
		t.Errorf("both regions publish their addresses: got %v from %q", m, source)
	}
	if m, source := chooseRegionIPs(map[string][]string{"a": {"192.0.2.10"}}, variables); m["a"][0] != "10.0.0.1" || !strings.HasPrefix(source, TEMPORARY) {
		t.Errorf("one region publishes none: want the variables of both, got %v from %q", m, source)
	}
}
