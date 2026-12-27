package bootstrapkit

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// TestCloudInstallation_ReachesTheSovereignsAPI: the installation name the
// provider pack substitutes reaches the environment of a Sovereign's own
// catalyst-api. Without it the API reads the pack profile alone, which names
// no region and no VM size of an installation.
func TestCloudInstallation_ReachesTheSovereignsAPI(t *testing.T) {
	root := repoRoot(t)

	raw, err := os.ReadFile(filepath.Join(root, "clusters", "_template", "bootstrap-kit", "13-bp-catalyst-platform.yaml")) //nolint:gosec // a file of this repository
	if err != nil {
		t.Fatal(err)
	}
	cloud := map[string]string{}
	for _, part := range strings.Split(string(raw), "\n---\n") {
		var doc struct {
			Kind string `yaml:"kind"`
			Spec struct {
				Values struct {
					Global struct {
						Cloud map[string]string `yaml:"cloud"`
					} `yaml:"global"`
				} `yaml:"values"`
			} `yaml:"spec"`
		}
		if err := yaml.Unmarshal([]byte(part), &doc); err == nil && doc.Kind == "HelmRelease" {
			cloud = doc.Spec.Values.Global.Cloud
		}
	}
	// The empty default is what a kit gets from a parent that sets no name.
	if cloud["provider"] == "" || cloud["installation"] != "${CLOUD_INSTALLATION:-}" {
		t.Fatalf("slot 13 sets global.cloud to %v, want provider and installation ${CLOUD_INSTALLATION:-}", cloud)
	}

	pack, err := os.ReadFile(filepath.Join(root, "infra", "providers", "huawei", "provider-substitutes.yaml.tftpl")) //nolint:gosec // a file of this repository
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(pack), "CLOUD_INSTALLATION:") {
		t.Fatal("the pack substitutes no CLOUD_INSTALLATION")
	}

	env, err := renderCatalystAPI(t, root, "global.cloud.provider=huawei", "global.cloud.installation=test-installation")
	if err != nil {
		t.Fatal(err)
	}
	if got := env["CLOUD_INSTALLATION"]; got != "test-installation" {
		t.Fatalf("CLOUD_INSTALLATION of catalyst-api is %q", got)
	}
}
