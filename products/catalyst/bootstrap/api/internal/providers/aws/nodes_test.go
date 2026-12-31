package aws

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestAWSNodesMatchTheModule holds RegionNodes equal to the module: each line
// of main.tf that decides a region id or a machine must still say what the
// adapter states.
func TestAWSNodesMatchTheModule(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join(moduleDir(), "main.tf"))
	if err != nil {
		t.Fatal(err)
	}
	module := strings.Join(strings.Fields(string(raw)), " ")
	for _, line := range []string{
		`region_label = { for r in var.regions : r.code => "aws-${r.code}-rtz-prod" }`,
		`workers = merge([for r in var.regions : { for i in range(r.worker_count) : "${r.code}-w${i + 1}" => {`,
		`control_plane_regions = { for code, r in local.region_by_code : code => r if r.control_plane_size != "" }`,
	} {
		if !strings.Contains(module, line) {
			t.Errorf("main.tf no longer says %q: RegionNodes must follow the module", line)
		}
	}
	for _, c := range []struct {
		size          string
		workers, want int
	}{{"m1", 5, 6}, {"m1", 0, 1}, {"", 2, 2}} {
		id, n := New().RegionNodes("eu1", c.size, c.workers)
		if id != "aws-eu1-rtz-prod" || n != c.want {
			t.Errorf("RegionNodes(eu1, %q, %d) = %s, %d, want aws-eu1-rtz-prod, %d", c.size, c.workers, id, n, c.want)
		}
	}
}
