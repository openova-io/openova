package huawei

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// TestNodesMatchTheModule holds RegionNodes equal to the module: each line of
// main.tf and variables.tf that decides a region id or a machine must still
// say what the adapter states.
func TestNodesMatchTheModule(t *testing.T) {
	read := func(name string) string {
		raw, err := fs.ReadFile(os.DirFS(filepath.Dir(moduleMainTF)), name)
		if err != nil {
			t.Fatal(err)
		}
		return strings.Join(strings.Fields(string(raw)), " ")
	}
	module := read("main.tf")
	for _, line := range []string{
		`sovereign_region_key = "hw-${r.code}-rtz-prod"`,
		"for i in range(r.worker_count > 0 ? r.worker_count : " + strconv.Itoa(workersWhenNone) + ") : {",
	} {
		if !strings.Contains(module, line) {
			t.Errorf("main.tf no longer says %q: RegionNodes must follow the module", line)
		}
	}
	_, block, _ := strings.Cut(read("variables.tf"), `variable "huawei_control_plane_count" {`)
	block, _, _ = strings.Cut(block, ` variable "`)
	if m := regexp.MustCompile(` default = (\d+) `).FindStringSubmatch(block + " "); m == nil || m[1] != strconv.Itoa(controlPlaneMachines) {
		t.Errorf("the default of huawei_control_plane_count is %v, RegionNodes states %d", m, controlPlaneMachines)
	}
	for _, c := range []struct {
		size          string
		workers, want int
	}{{"m1", 5, 6}, {"m1", 0, 4}, {"", 2, 3}} {
		id, n := New().RegionNodes("a1", c.size, c.workers)
		if id != "hw-a1-rtz-prod" || n != c.want {
			t.Errorf("RegionNodes(a1, %q, %d) = %s, %d, want hw-a1-rtz-prod, %d", c.size, c.workers, id, n, c.want)
		}
	}
}
