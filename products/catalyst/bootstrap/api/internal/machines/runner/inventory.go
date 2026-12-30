package runner

import (
	"context"
	"encoding/json"
	"path/filepath"
)

// trivyEnv keeps Trivy from reaching any server: no telemetry, no version check.
var trivyEnv = []string{"TRIVY_DISABLE_TELEMETRY=true", "TRIVY_SKIP_VERSION_CHECK=true", "TRIVY_NO_PROGRESS=true"}

// inventory writes the software inventory of the node's file system as CycloneDX. Trivy
// runs offline: it updates no database and fetches nothing.
func inventory(ctx context.Context, _ Config, env Env) taskResult {
	out := filepath.Join(env.WorkDir, FileSBOM)
	if r := collect(ctx, trivyEnv, []int{0}, env.Trivy,
		"rootfs", "--format", "cyclonedx", "--skip-db-update", "--offline-scan",
		"--cache-dir", filepath.Join(env.WorkDir, "trivy-cache"),
		"--output", out, env.HostRoot); r != nil {
		return *r
	}
	return finishInventory(env)
}

// isCycloneDX says whether data is a CycloneDX document.
func isCycloneDX(data []byte) bool {
	var bom struct {
		BOMFormat string `json:"bomFormat"`
	}
	return json.Unmarshal(data, &bom) == nil && bom.BOMFormat == "CycloneDX"
}
