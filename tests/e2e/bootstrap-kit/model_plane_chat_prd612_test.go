package bootstrapkit

// The switch of the model plane's chat model (PRD-612): kit slot 39 installs
// bp-vllm, switched by the kit key MODEL_PLANE_CHAT of the region's variables
// document (default false), in the region of the model plane only. One row per
// region and value renders the slot as Flux substitutes it and as helm renders
// its chart. Where it serves, the server takes one accelerator and any node
// that offers one may run it: the workers of a creation carry no pool label.

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestModelPlaneChat_Slot39(t *testing.T) {
	root := repoRoot(t)
	helmBin := os.Getenv("HELM_BIN")
	if helmBin == "" {
		helmBin = "helm"
	}
	if _, err := exec.LookPath(helmBin); err != nil {
		t.Fatalf("helm not on PATH (%v): the chart cannot be rendered", err)
	}
	raw, err := os.ReadFile(filepath.Join(root, "clusters/_template/bootstrap-kit/39-bp-vllm.yaml")) //nolint:gosec // a file of the repository, named by the test
	if err != nil {
		t.Fatal(err)
	}
	chart := mpeChart(t, root, helmBin, "platform/vllm/chart")
	for _, tc := range []struct {
		name, edge, value string
		serves            bool
		refused           string
	}{
		{"primary on", "true", "true", true, ""},
		{"primary off", "true", "false", false, ""},
		{"primary key absent", "true", "", false, ""},
		{"secondary on", "false", "true", false, ""},
		{"no boolean", "true", "1", false, "bp-vllm: enabled must be true or false"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			vars := map[string]string{"SOVEREIGN_FQDN": "t1.example.org", "SECONDARY_EDGE_SUSPEND": tc.edge}
			if tc.value != "" {
				vars["MODEL_PLANE_CHAT"] = tc.value
			}
			docs, refusal := mpeRender(t, helmBin, chart, mpeSlot(t, string(raw), vars))
			if tc.refused != "" {
				if !strings.Contains(refusal, tc.refused) {
					t.Fatalf("the render answers %q, want the refusal %q", refusal, tc.refused)
				}
				return
			}
			if refusal != "" {
				t.Fatalf("the render is refused: %s", refusal)
			}
			if !tc.serves {
				if len(docs) != 0 {
					t.Fatalf("the slot renders %d objects, want none", len(docs))
				}
				return
			}
			s := mpeServes(docs)
			for _, p := range s.problems {
				if !strings.HasSuffix(p, "the server has no limits.cpu") { // bp-vllm bounds memory, not CPU
					t.Error(p)
				}
			}
			if !s.addresses["http://vllm.vllm.svc.cluster.local:8000"] {
				t.Errorf("the slot serves at %v, not at the address of the gateway's back end selfhosted", s.addresses)
			}
			for _, d := range docs {
				if d["kind"] != "Deployment" {
					continue
				}
				spec := mpeGet(d, "spec", "template", "spec")
				if got := mpeGet(spec, "containers", 0, "resources", "limits", "nvidia.com/gpu"); got != float64(1) {
					t.Errorf("the server takes %v accelerators, want 1", got)
				}
				if sel := mpeGet(spec, "nodeSelector"); sel != nil {
					t.Errorf("the server asks for the node labels %v, which no worker of a creation carries", sel)
				}
				return
			}
			t.Error("the slot renders no server")
		})
	}
}
