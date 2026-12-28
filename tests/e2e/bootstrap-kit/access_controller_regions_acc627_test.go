package bootstrapkit

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// The access plane's decision record (docs/adr/0033-access-plane.md) and
// section 2.22 of the runbook say where the access controller runs and which
// region answers the common host. This test renders bp-guacamole for both
// regions of a two-region Sovereign, before and after a promotion, and holds
// the two texts to what the render shows (ACC-627).

const (
	acc627Global      = "access-controller-global"
	acc627RegionLabel = "access.openova.io/region"
)

// acc627Region is what the render of one region shows.
type acc627Region struct {
	controller bool            // the Deployment access-controller stands here
	label      string          // the region its pods carry
	selects    string          // the region the common host's Service selects
	shared     bool            // this region gives its pods to that Service
	services   map[string]bool // every Service of the render
}

func acc627Render(t *testing.T, helmBin, chart, region, role, peer, writer string) acc627Region {
	t.Helper()
	file := filepath.Join(t.TempDir(), "values.yaml")
	values := fmt.Sprintf(`bootstrapOwned:
  enabled: true
  helmRelease: {name: bp-guacamole}
access:
  sovereignFQDN: t1.omani.works
  regionID: %s
  controller: {image: {digest: "sha256:%s"}}
  crossRegion:
    enabled: true
    regions: '[{"cloudRegion":"region-a"},{"cloudRegion":"region-b"}]'
    role: %s
    writerRegion: %s
    peerClusters: [%s]
`, region, strings.Repeat("0123456789abcdef", 4), role, writer, peer)
	if err := os.WriteFile(file, []byte(values), 0o600); err != nil {
		t.Fatal(err)
	}
	docs, err := n184Render(helmBin, chart, "guacamole", "guacamole", file)
	if err != nil {
		t.Fatalf("bp-guacamole in %s with writer %s: %v", region, writer, err)
	}
	got := acc627Region{services: map[string]bool{}}
	for _, doc := range docs {
		name, _ := ftbDig(doc, "metadata", "name").(string)
		switch doc["kind"] {
		case "Deployment":
			if name == "access-controller" {
				got.controller = true
				got.label, _ = ftbDig(doc, "spec", "template", "metadata", "labels", acc627RegionLabel).(string)
			}
		case "Service":
			got.services[name] = true
			if name == acc627Global {
				got.selects, _ = ftbDig(doc, "spec", "selector", acc627RegionLabel).(string)
				got.shared = ftbDig(doc, "metadata", "annotations", "service.cilium.io/shared") == "true"
			}
		}
	}
	return got
}

// acc627Between is the part of text from the first line that starts with from
// up to the next line that starts with to.
func acc627Between(t *testing.T, file, text, from, to string) string {
	t.Helper()
	_, rest, ok := strings.Cut("\n"+text, "\n"+from)
	if !ok {
		t.Fatalf("%s has no line that starts with %q", file, from)
	}
	part, _, ok := strings.Cut(rest, "\n"+to)
	if !ok {
		t.Fatalf("%s has no line that starts with %q after %q", file, to, from)
	}
	return part
}

func TestAccessControllerRegions_TextsAgreeWithTheChart_ACC627(t *testing.T) {
	root := repoRoot(t)
	helmBin := os.Getenv("HELM_BIN")
	if helmBin == "" {
		helmBin = "helm"
	}
	if _, err := exec.LookPath(helmBin); err != nil {
		t.Skipf("helm not on PATH (%v)", err)
	}
	chart := filepath.Join(root, "platform", "guacamole", "chart")
	ensureChartDeps(t, helmBin, chart)

	// The roles stay through a promotion; only the writer moves.
	for _, writer := range []string{"region-a", "region-b"} {
		for _, r := range []struct{ id, role, peer string }{
			{"region-a", "primary", "mesh-b"},
			{"region-b", "secondary", "mesh-a"},
		} {
			got := acc627Render(t, helmBin, chart, r.id, r.role, r.peer, writer)
			if !got.controller || got.label != r.id {
				t.Errorf("writer %s: %s runs a controller: %v, its pods carry region %q; the texts say each region runs its own", writer, r.id, got.controller, got.label)
			}
			if got.selects != writer || got.shared != (r.id == writer) {
				t.Errorf("writer %s: %s of %s selects %q, shared %v; the texts say it leads every region to the writer", writer, acc627Global, r.id, got.selects, got.shared)
			}
			for _, id := range []string{"region-a", "region-b"} {
				if !got.services["access-controller-"+id] {
					t.Errorf("writer %s: %s renders no Service access-controller-%s; the texts name one per region", writer, r.id, id)
				}
			}
		}
	}

	adr := "docs/adr/0033-access-plane.md"
	runbook := "docs/RUNBOOKS.md"
	header := acc627Between(t, adr, n164Read(t, root, "docs", "adr", "0033-access-plane.md"), "Status: ", "Written by work package ")
	section := acc627Between(t, runbook, n164Read(t, root, "docs", "RUNBOOKS.md"), "### 2.22 ", "### ")
	for _, text := range []struct{ name, body string }{
		{adr + " (the header above the decisions)", header},
		{runbook + " section 2.22", section},
	} {
		for _, want := range []string{
			"Each region runs one",
			"targets of its own region",
			acc627Global,
			"to the controller of the region that writes",
			"moves with a promotion",
			"`access-controller-<region id>`",
		} {
			if !strings.Contains(text.body, want) {
				t.Errorf("%s does not say %q, which the chart renders", text.name, want)
			}
		}
	}
	for _, stale := range []string{"in the primary region only", "In the primary region:", "runs no controller"} {
		if strings.Contains(section, stale) {
			t.Errorf("%s section 2.22 still says %q; the chart renders a controller in every region", runbook, stale)
		}
	}
}
