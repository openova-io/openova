package bootstrapkit

import (
	"bufio"
	"bytes"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// TestCapabilityImages_ImagesBeforeWorkload (SOV-627): the cutover leaves out
// the images of a capability that is off, so a capability that is switched on
// later must fetch them before its workload starts. Three lists hold that order
// and none of them reads another, so this test compares them:
//
//   - tests/fixtures/variables/model-plane.env, the switches by which the
//     builder of a release tells which image belongs to which capability;
//   - the capabilities of slot 06d, whose release fetches the images;
//   - the dependsOn of each slot that reads one of the switches.
func TestCapabilityImages_ImagesBeforeWorkload(t *testing.T) {
	root := repoRoot(t)
	kit := filepath.Join(root, "clusters", "_template", "bootstrap-kit")
	const gateSlot, gate = "06d-capability-images.yaml", "capability-images"

	// The model gateway reads two switches for its routes and starts no image
	// for them: its proxy and its meter run without a capability too.
	routesOnly := map[string]bool{"81-bp-model-gateway.yaml": true}

	env, err := os.ReadFile(filepath.Join(root, "tests", "fixtures", "variables", "model-plane.env")) //nolint:gosec // a file of this repository
	if err != nil {
		t.Fatal(err)
	}
	var switches []string
	for s := bufio.NewScanner(bytes.NewReader(env)); s.Scan(); {
		line := strings.TrimSpace(s.Text())
		if key, _, ok := strings.Cut(line, "="); ok && !strings.HasPrefix(line, "#") {
			switches = append(switches, key)
		}
	}
	if len(switches) == 0 {
		t.Fatal("model-plane.env holds no switch")
	}

	fetched, _ := dig(readYAMLDocs(t, filepath.Join(kit, gateSlot))[0], "spec", "values", "capabilities").(map[string]any)
	for _, key := range switches {
		if got, want := fetched[key], "${"+key+":=false}"; got != want {
			t.Errorf("slot 06d: capabilities.%s is %v, want %s: the images of this capability would never be fetched", key, got, want)
		}
	}
	if len(fetched) != len(switches) {
		t.Errorf("slot 06d lists %d capabilities, model-plane.env %d: a switch the builder does not know marks no image", len(fetched), len(switches))
	}

	reads := regexp.MustCompile(`(?m)^[^#\n]*\$\{(` + strings.Join(switches, "|") + `)\b`)
	files, err := filepath.Glob(filepath.Join(kit, "*.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	read := map[string]bool{}
	for _, f := range files {
		name := filepath.Base(f)
		b, err := os.ReadFile(f) //nolint:gosec // a file of this repository
		if err != nil {
			t.Fatal(err)
		}
		found := reads.FindAllSubmatch(b, -1)
		if name == gateSlot || routesOnly[name] || len(found) == 0 {
			continue
		}
		for _, m := range found {
			read[string(m[1])] = true
		}
		waits := false
		for _, d := range readYAMLDocs(t, f) {
			for _, dep := range list(dig(d, "spec", "dependsOn")) {
				waits = waits || dig(dep, "name") == gate
			}
		}
		if !waits {
			t.Errorf("%s reads a capability's switch and does not depend on %s: after the cutover its workload would start before its images are in the region's registry", name, gate)
		}
	}
	for _, key := range switches {
		if !read[key] {
			t.Errorf("no slot reads %s: the test no longer sees the workload it guards", key)
		}
	}
}
