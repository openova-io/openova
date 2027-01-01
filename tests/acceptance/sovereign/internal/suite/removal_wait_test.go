package suite

import (
	"os"
	"regexp"
	"strconv"
	"testing"
	"time"
)

// The removal of an Organization with agent snapshots reads their store empty
// twice, a fixed time apart, and tries a pass again after its longest pause. A
// journey that removes an Organization waits longer than that, with five
// minutes for the rest. The three times are read from the controller's source.
func TestARemovalWithSnapshotsFitsTheWaits(t *testing.T) {
	const snapshots = "../../../../../core/controllers/organization/internal/controller/agent_snapshots.go"
	const reconciler = "../../../../../core/controllers/organization/internal/controller/agent_space_reconciler.go"
	read := func(file, pattern string) time.Duration {
		src, err := os.ReadFile(file) // #nosec G304 -- a source file of this repository
		if err != nil {
			t.Fatal(err)
		}
		m := regexp.MustCompile(pattern + ` = (\d+) \* time\.(Second|Minute)`).FindSubmatch(src)
		if m == nil {
			t.Fatalf("%s holds no duration %s", file, pattern)
		}
		n, err := strconv.Atoi(string(m[1]))
		if err != nil {
			t.Fatal(err)
		}
		if string(m[2]) == "Minute" {
			return time.Duration(n) * time.Minute
		}
		return time.Duration(n) * time.Second
	}
	settle := read(snapshots, "agentSnapshotSettle")
	pass := read(snapshots, "agentSnapshotTimeout")
	retry := read(reconciler, "AgentSpaceRetry")
	want := settle + 2*pass + 2*retry + 5*time.Minute
	for name, gone := range map[string]time.Duration{
		"the onboarding journey": onboardDefaultWaits.gone,
		"the fixture":            fixtureWaits.gone,
	} {
		if gone < want {
			t.Errorf("%s waits %s for an Organization to be gone, a removal with snapshots takes up to %s", name, gone, want)
		}
	}
}
