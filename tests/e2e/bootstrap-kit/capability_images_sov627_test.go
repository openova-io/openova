package bootstrapkit

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// TestCapabilityImages_ImagesBeforeWorkload (SOV-627): the cutover and every
// later release leave out the images of a capability that is off, so one that is
// switched on later must fetch them before its workload starts. Three texts of
// the kit name the switches and none reads another, so this test compares them:
//
//   - slot 06a: what cutover steps 3 and 11 leave out;
//   - the CronJob release-sync (slot 06c): what the copy of a new release leaves out;
//   - slot 06d: what its hook fetches before the workload starts.
//
// And each slot whose release a switch turns on waits for slot 06d.
func TestCapabilityImages_ImagesBeforeWorkload(t *testing.T) {
	root := repoRoot(t)
	kit := filepath.Join(root, "clusters", "_template", "bootstrap-kit")
	const gateSlot, gate = "06d-capability-images.yaml", "capability-images"

	text, _ := dig(readYAMLDocs(t, filepath.Join(kit, gateSlot))[0], "spec", "values", "capabilities").(string)
	var switches []string
	for _, e := range strings.Split(text, ",") {
		name, value, _ := strings.Cut(e, "=")
		if want := "${" + name + ":=false}"; name == "" || value != want {
			t.Errorf("slot 06d: %q is not <NAME>=%s: a switch nobody set must read as off, as in its own slot", e, want)
		}
		switches = append(switches, name)
	}

	var cutover, sync interface{}
	for _, d := range readYAMLDocs(t, filepath.Join(kit, "06a-bp-self-sovereign-cutover.yaml")) {
		if dig(d, "kind") == "HelmRelease" {
			cutover = dig(d, "spec", "values", "closureCopy", "capabilities")
		}
	}
	for _, d := range readYAMLDocs(t, filepath.Join(root, "clusters", "_template", "release-sync", "cronjob.yaml")) {
		for _, c := range list(dig(d, "spec", "jobTemplate", "spec", "template", "spec", "containers")) {
			for _, e := range list(dig(c, "env")) {
				if dig(e, "name") == "RELEASE_CAPABILITIES" {
					sync = dig(e, "value")
				}
			}
		}
	}
	if cutover != text {
		t.Errorf("slot 06a leaves out by %q, slot 06d fetches by %q: an image left out by one and unknown to the other never comes", cutover, text)
	}
	if sync != text {
		t.Errorf("release-sync leaves out by %q, slot 06d fetches by %q: an image left out by one and unknown to the other never comes", sync, text)
	}

	turnsOn := regexp.MustCompile(`(?m)^    enabled: "?\$\{(` + strings.Join(switches, "|") + `)\b`)
	files, err := filepath.Glob(filepath.Join(kit, "*.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	read := map[string]bool{}
	for _, f := range files {
		b, err := os.ReadFile(f) //nolint:gosec // a file of this repository
		if err != nil {
			t.Fatal(err)
		}
		found := turnsOn.FindAllSubmatch(b, -1)
		for _, m := range found {
			read[string(m[1])] = true
		}
		waits := false
		for _, d := range readYAMLDocs(t, f) {
			for _, dep := range list(dig(d, "spec", "dependsOn")) {
				waits = waits || dig(dep, "name") == gate
			}
		}
		if len(found) > 0 && !waits {
			t.Errorf("%s is turned on by a capability's switch and does not depend on %s: after the cutover its workload would start before its images are in the region's registry", filepath.Base(f), gate)
		}
	}
	for _, key := range switches {
		if !read[key] {
			t.Errorf("no slot is turned on by %s: the test no longer sees the workload it guards", key)
		}
	}
}
