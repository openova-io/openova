package controller

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

// kitAgentPlatformFile is the kit file, relative to this package's folder.
const kitAgentPlatformFile = "../../../../../clusters/_template/bootstrap-kit/86-bp-kagent.yaml"

// TestAgentSpaceSeeds_AreTheDerivationForNoOrganization holds the
// configurations slot 86 of the kit seeds to this package's derivation: deriving
// a seed for no Organization gives the seed back, byte for byte, so the
// controller's first pass changes nothing. That the seeds also match the chart
// is TestKagentSlot86_SeedsMatchTheChart of tests/e2e/bootstrap-kit.
func TestAgentSpaceSeeds_AreTheDerivationForNoOrganization(t *testing.T) {
	raw, err := os.ReadFile(filepath.FromSlash(kitAgentPlatformFile))
	if err != nil {
		t.Fatalf("read the kit file: %v", err)
	}
	seed := func(name, key string) string {
		t.Helper()
		for _, part := range strings.Split("\n"+string(raw), "\n---") {
			var cm struct {
				Kind     string `json:"kind"`
				Metadata struct {
					Name string `json:"name"`
				} `json:"metadata"`
				Data map[string]string `json:"data"`
			}
			// The split takes the newline that ends a document's last value.
			if err := yaml.Unmarshal([]byte(part+"\n"), &cm); err != nil {
				t.Fatalf("%s: %v", kitAgentPlatformFile, err)
			}
			if cm.Kind == "ConfigMap" && cm.Metadata.Name == name && cm.Data[key] != "" {
				return cm.Data[key]
			}
		}
		t.Fatalf("%s seeds no ConfigMap %s with %s", kitAgentPlatformFile, name, key)
		return ""
	}
	for _, c := range []struct {
		name, key string
		derive    func(string, []string) (string, error)
	}{
		{agentSpaceRouterDerived, agentSpaceRouterKey, deriveRouterConfig},
		{agentSpaceInjectorDerived, agentSpaceInjectorKey, deriveNamespacePolicy},
		{AgentDatabaseClientsConfigMap, agentDatabaseClientsKey, func(_ string, live []string) (string, error) { return deriveDatabaseClients(live) }},
	} {
		want := seed(c.name, c.key)
		got, err := c.derive(want, nil)
		if err != nil {
			t.Errorf("%s: %v", c.name, err)
			continue
		}
		if got != want {
			t.Errorf("%s: the controller derives another %s for no Organization:\n got %s\nwant %s", c.name, c.key, got, want)
		}
	}
}
