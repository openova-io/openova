package bootstrapkit

// The database operator's replicas (CTL-827): kit slot 16 hands the kit key
// CNPG_OPERATOR_REPLICAS to bp-cnpg. The slot is substituted as Flux does and
// the chart rendered with the result: two replicas, never on one machine,
// where the provider module writes 2; one replica without the key.

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestDatabaseOperatorReplicasCTL827(t *testing.T) {
	helmBin, err := exec.LookPath("helm")
	if err != nil {
		t.Skip("helm is not on the PATH")
	}
	root := repoRoot(t)
	text, err := os.ReadFile(filepath.Clean(filepath.Join(root, "clusters/_template/bootstrap-kit/16-cnpg.yaml")))
	if err != nil {
		t.Fatal(err)
	}
	chart := filepath.Join(root, "platform/cnpg/chart")
	ensureChartDeps(t, helmBin, chart)
	for _, c := range []struct {
		name string
		vars map[string]string
		want float64
	}{
		{"no key", map[string]string{}, 1},
		{"a single machine", map[string]string{"CNPG_OPERATOR_REPLICAS": "1"}, 1},
		{"two machines", map[string]string{"CNPG_OPERATOR_REPLICAS": "2"}, 2},
	} {
		t.Run(c.name, func(t *testing.T) {
			docs, msg := mpeRender(t, helmBin, chart, mpeSlot(t, string(text), c.vars))
			if msg != "" {
				t.Fatal(msg)
			}
			seen := 0
			for _, d := range docs {
				if d["kind"] != "Deployment" || mpeGet(d, "spec", "template", "metadata", "labels", "app.kubernetes.io/name") != "cloudnative-pg" {
					continue
				}
				seen++
				if got := mpeGet(d, "spec", "replicas"); got != c.want {
					t.Errorf("replicas %v, want %v", got, c.want)
				}
				spread := []any{"spec", "template", "spec", "topologySpreadConstraints", 0}
				if key, when := mpeGet(d, append(spread, "topologyKey")...), mpeGet(d, append(spread, "whenUnsatisfiable")...); key != "kubernetes.io/hostname" || when != "DoNotSchedule" {
					t.Errorf("spread %v %v: two replicas may stand on one machine", key, when)
				}
			}
			if seen != 1 {
				t.Fatalf("%d operator Deployments, want 1", seen)
			}
		})
	}
}
