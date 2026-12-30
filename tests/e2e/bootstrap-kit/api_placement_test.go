package bootstrapkit

// Where the API of slot 13 may run. It mounts two volumes, and the storage
// driver of a cloud may run on the workers only, so the kit keeps it off the
// control-plane node. A pack whose driver serves that node too, and whose
// region may have no other machine, says so with one key.

import (
	"os"
	"path/filepath"
	"regexp"
	"testing"
)

const apiPlacementKey = "CATALYST_API_AVOID_CONTROL_PLANE"

func TestAPIPlacement_SlotReadsThePackAndStaysOffByDefault(t *testing.T) {
	b, err := os.ReadFile(filepath.Join(repoRoot(t), "clusters", "_template", "bootstrap-kit", "13-bp-catalyst-platform.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	lines := regexp.MustCompile(`(?m)^ *avoidControlPlane: *(.*)$`).FindAllSubmatch(b, -1)
	if len(lines) != 1 || string(lines[0][1]) != "${"+apiPlacementKey+":=true}" {
		t.Fatalf("slot 13 sets avoidControlPlane %q, want once ${%s:=true}", lines, apiPlacementKey)
	}
}
