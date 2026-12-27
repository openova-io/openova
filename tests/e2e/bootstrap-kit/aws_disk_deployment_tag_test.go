package bootstrapkit

// The storage driver of the second cloud makes disks no state of a destroy
// knows. A wipe finds them by the tag of the deployment, which the kit gives
// the driver (SOV-614). Before, the disks carried no tag of the deployment and
// a wipe left every one of them.

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"gopkg.in/yaml.v3"
)

// TestAWSDisksCarryTheDeploymentTag renders the chart with the values of slot
// 55d and reads the tag from the arguments of the driver's controller.
func TestAWSDisksCarryTheDeploymentTag(t *testing.T) {
	const id = "0a1b2c3d4e5f6071"
	slot, err := os.ReadFile(adcSlotFile)
	if err != nil {
		t.Fatal(err)
	}
	docs, err := ppDocs([]byte(pgwSubstitute(string(slot), map[string]string{"SOVEREIGN_DEPLOYMENT_ID": id})))
	if err != nil {
		t.Fatal(err)
	}
	valuesFile := ""
	for _, d := range docs {
		if d["kind"] != "HelmRelease" {
			continue
		}
		b, err := yaml.Marshal(ppGet(d, "spec", "values"))
		if err != nil {
			t.Fatal(err)
		}
		valuesFile = filepath.Join(t.TempDir(), "slot-55d-values.yaml")
		if err := os.WriteFile(valuesFile, b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if valuesFile == "" {
		t.Fatal("slot 55d holds no HelmRelease")
	}
	helmBin := os.Getenv("HELM_BIN")
	if helmBin == "" {
		helmBin = "helm"
	}
	dir := filepath.Join(repoRoot(t), awsCharts[0].dir)
	ensureChartDeps(t, helmBin, dir)
	rendered, err := n184Render(helmBin, dir, awsCharts[0].release, "kube-system", valuesFile)
	if err != nil {
		t.Fatalf("%s: helm template with the values of slot 55d: %v", awsCharts[0].dir, err)
	}
	for _, ct := range awsContainers(rendered) {
		if slices.Contains(asSlice(ct["args"]), any("--extra-tags=plat/deployment="+id)) {
			return
		}
	}
	t.Error("no container of the storage driver tags its disks with the deployment")
}
