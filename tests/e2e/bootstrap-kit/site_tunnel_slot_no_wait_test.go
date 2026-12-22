package bootstrapkit

// Slot 26c, bp-site-tunnel, must not wait for its Pods to be Ready. An audit
// of 22 December found the slot waiting the full 10 minutes on the install
// and again on each upgrade of a paired region. The reason is in the chart
// and in the parent, not in the slot:
//
//   - the agent's readiness probe is the tunnel itself (`/site-tunnel probe`,
//     exit 1 while the peer does not answer), so the gateway node's Pod is
//     Ready only once the other region's agent is up and keyed;
//   - the parent writes the tunnel in passes: the first pass turns the tunnel
//     on with no peer yet (its key is read later), so the first install, and
//     the upgrade of each later pass until the peer answers, cannot reach
//     Ready inside the timeout, and the kit's later slots sit behind it;
//   - the parent reads the probe's own status ConfigMap, never the wait of
//     this release, so not waiting loses no signal.
//
// So the release does as 01-cilium does: disableWait under install and
// under upgrade. S1 pins the reason (the readiness probe is the tunnel
// probe), S2 the slot, for both values of SITE_TUNNEL_ENABLED.

import (
	"os"
	"path/filepath"
	"regexp"
	"testing"
)

// stwProbe is the readiness probe of the agent's container in the chart.
var stwProbe = regexp.MustCompile(`readinessProbe:\s*\n\s*exec:\s*\n\s*command:\s*\n\s*- /site-tunnel\s*\n\s*- probe\b`)

func TestSiteTunnelSlotDoesNotWait(t *testing.T) {
	root := repoRoot(t)
	ds, err := os.ReadFile(filepath.Join(root, "platform", "site-tunnel", "chart", "templates", "daemonset.yaml")) //nolint:gosec // a file of this repository
	if err != nil {
		t.Fatal(err)
	}
	if !stwProbe.Match(ds) {
		t.Fatal("S1: the agent's readiness probe is not `/site-tunnel probe`; re-read why slot 26c does not wait")
	}

	raw, err := os.ReadFile(filepath.Join(root, "clusters", "_template", "bootstrap-kit", "26c-bp-site-tunnel.yaml")) //nolint:gosec // a slot file of this repository
	if err != nil {
		t.Fatal(err)
	}
	for _, enabled := range []string{"true", "false"} {
		vars := map[string]string{"SITE_TUNNEL_ENABLED": enabled}
		docs, err := ppDocs([]byte(pgwSubstitute(string(raw), vars)))
		if err != nil {
			t.Fatalf("S2 (enabled %s): %v", enabled, err)
		}
		var release map[string]any
		for _, d := range docs {
			if d["kind"] == "HelmRelease" {
				release = d
			}
		}
		if release == nil {
			t.Fatalf("S2 (enabled %s): slot 26c holds no HelmRelease", enabled)
		}
		for _, phase := range []string{"install", "upgrade"} {
			if got := ftbDig(release, "spec", phase, "disableWait"); got != true {
				t.Errorf("S2 (enabled %s): spec.%s.disableWait is %v, want true", enabled, phase, got)
			}
		}
	}
}
