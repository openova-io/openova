package gitops

import (
	"testing"

	"sigs.k8s.io/yaml"
)

// TestVClusterReleaseInstallsTheBlueprintChart: an Organization's virtual
// cluster installs bp-vcluster, which every release's bill lists, so its source
// follows the registry variables through the sovereignty cutover. That chart
// hands values to the upstream chart only below its subchart's name: a key
// beside it would be dropped without an error.
func TestVClusterReleaseInstallsTheBlueprintChart(t *testing.T) {
	files := renderPlan(t, "s")
	var hr struct {
		Spec struct {
			Chart struct {
				Spec struct {
					Chart     string            `json:"chart"`
					SourceRef map[string]string `json:"sourceRef"`
				} `json:"spec"`
			} `json:"chart"`
			Values map[string]map[string]any `json:"values"`
		} `json:"spec"`
	}
	if err := yaml.Unmarshal(files["vcluster/vcluster.yaml"], &hr); err != nil {
		t.Fatal(err)
	}
	c := hr.Spec.Chart.Spec
	if c.Chart != "bp-vcluster" || c.SourceRef["name"] != "loft" || c.SourceRef["namespace"] != "vcluster-system" {
		t.Errorf("the release installs %q from %v, want bp-vcluster from vcluster-system/loft", c.Chart, c.SourceRef)
	}
	if len(hr.Spec.Values) != 1 || hr.Spec.Values["vcluster"]["controlPlane"] == nil {
		t.Errorf("the values must lie below the one key vcluster, got %v", hr.Spec.Values)
	}
}
