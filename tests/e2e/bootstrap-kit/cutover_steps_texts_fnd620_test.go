package bootstrapkit

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// Four texts and the gate's browser helper list the steps by which a Sovereign
// becomes independent. This test renders the cutover chart and holds each of
// them to the steps, the order and the number the chart ships (FND-620).

// fnd620Removed are the steps SOV-240 deleted from the chart.
var fnd620Removed = []string{
	"gitea-mirror", "harbor-projects", "flux-gitrepository-patch",
	"helmrepository-patches", "catalyst-api-env-patch", "gitea-token-mint",
	"vcluster-registry-pivot", "crossplane-provider-pivot",
}

var (
	fnd620Count  = regexp.MustCompile("([0-9]+)-step (?:chain|`bp-self-sovereign-cutover`)")
	fnd620Quoted = regexp.MustCompile(`'([a-z0-9-]+)'`)
)

// fnd620Steps are the names of the chart's steps in the order they run.
func fnd620Steps(t *testing.T, root string) []string {
	t.Helper()
	helmBin := os.Getenv("HELM_BIN")
	if helmBin == "" {
		helmBin = "helm"
	}
	if _, err := exec.LookPath(helmBin); err != nil {
		t.Skipf("helm not on PATH (%v)", err)
	}
	values := filepath.Join(t.TempDir(), "values.yaml")
	if err := os.WriteFile(values, []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	chart := filepath.Join(root, "platform", "self-sovereign-cutover", "chart")
	docs, err := n184Render(helmBin, chart, "self-sovereign-cutover", "catalyst", values)
	if err != nil {
		t.Fatalf("bp-self-sovereign-cutover: %v", err)
	}
	byOrder := map[int]string{}
	for _, doc := range docs {
		label, ok := ftbDig(doc, "metadata", "labels", "bp.openova.io/cutover-order").(string)
		if !ok || doc["kind"] != "ConfigMap" {
			continue
		}
		order, err := strconv.Atoi(label)
		if err != nil {
			t.Fatalf("cutover-order %q: %v", label, err)
		}
		name, _ := ftbDig(doc, "data", "stepName").(string)
		if name == "" || byOrder[order] != "" {
			t.Fatalf("order %d: step %q beside %q", order, name, byOrder[order])
		}
		byOrder[order] = name
	}
	if len(byOrder) == 0 {
		t.Fatal("the chart renders no step ConfigMap")
	}
	var steps []string
	for i := 1; i <= len(byOrder); i++ {
		if byOrder[i] == "" {
			t.Fatalf("the chart renders %d steps and none has order %d", len(byOrder), i)
		}
		steps = append(steps, byOrder[i])
	}
	return steps
}

func TestCutoverSteps_TextsAgreeWithTheChart_FND620(t *testing.T) {
	root := repoRoot(t)
	steps := fnd620Steps(t, root)

	// from and to bound the part of each text that lists the steps.
	for _, text := range []struct{ file, from, to string }{
		{"CLAUDE.md", "### Sovereignty cutover", "### "},
		{"docs/ARCHITECTURE.md", "The seam is a single Helm chart", "The local Gitea"},
		{"docs/DOD.md", "Sovereignty\" CTA.", "**No cutover claim"},
		{"docs/SYSTEM-DESIGN.md", "`bp-self-sovereign-cutover` (dormant", "```\n"},
	} {
		body := n164Read(t, root, strings.Split(text.file, "/")...)
		for _, name := range fnd620Removed {
			if strings.Contains(body, name) {
				t.Errorf("%s names the step %s, which the chart does not have", text.file, name)
			}
		}
		counts := fnd620Count.FindAllStringSubmatch(body, -1)
		if len(counts) == 0 {
			t.Errorf("%s does not say how many steps the chain has", text.file)
		}
		for _, m := range counts {
			if m[1] != strconv.Itoa(len(steps)) {
				t.Errorf("%s says %q, the chart has %d steps", text.file, m[0], len(steps))
			}
		}
		rest := acc627Between(t, text.file, body, text.from, text.to)
		for i, name := range steps {
			_, after, ok := strings.Cut(rest, name)
			if !ok {
				t.Errorf("%s does not list step %d, %s, after the steps before it", text.file, i+1, name)
				break
			}
			rest = after
		}
	}

	for _, file := range []string{"README.md", "DESIGN.md"} {
		body := n164Read(t, root, "platform", "self-sovereign-cutover", "chart", file)
		for _, name := range fnd620Removed {
			if strings.Contains(body, name) {
				t.Errorf("the cutover chart's %s names the step %s, which the chart does not have", file, name)
			}
		}
	}

	helper := "products/catalyst/bootstrap/ui/e2e/gate/assurance/lib.ts"
	_, list, ok := strings.Cut(n164Read(t, root, strings.Split(helper, "/")...), "CUTOVER_STEPS = [")
	if !ok {
		t.Fatalf("%s has no CUTOVER_STEPS", helper)
	}
	list, _, _ = strings.Cut(list, "]")
	var got []string
	for _, m := range fnd620Quoted.FindAllStringSubmatch(list, -1) {
		got = append(got, m[1])
	}
	if !slices.Equal(got, steps) {
		t.Errorf("%s lists the steps %v, the chart runs %v", helper, got, steps)
	}
}
