package releasebuild

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestWithoutUnbuilt: only the annotation takes a Blueprint out of a release,
// and it is refused where the chart can be installed.
func TestWithoutUnbuilt(t *testing.T) {
	const where = "platform/x/blueprint.yaml"
	bp := func(annotation, spec string) string {
		return "metadata:\n  name: bp-x\n" + annotation + "spec:\n  version: 1.0.0\n" + spec
	}
	const (
		mark     = "  annotations:\n    catalyst.openova.io/image-state: not-built\n"
		unlisted = "  visibility: unlisted\n"
	)
	other := []*slot{{where: "slot-y", chart: ref{Host: "h", Repo: "openova-io/bp-y"}}}
	own := []*slot{{where: "slot-x", chart: ref{Host: "h", Repo: "openova-io/bp-x"}}}
	for name, c := range map[string]struct {
		file  string
		slots []*slot
		kept  int
		fail  string
	}{
		"unlisted without the annotation stays": {bp("", unlisted), other, 1, ""},
		"unlisted with the annotation is out":   {bp(mark, unlisted), other, 0, ""},
		"listed with the annotation":            {bp(mark, "  visibility: listed\n"), other, 0, "is not unlisted (visibility \"listed\")"},
		"no visibility with the annotation":     {bp(mark, ""), other, 0, "is not unlisted (visibility \"\")"},
		"a slot installs the chart":             {bp(mark, unlisted), own, 0, "slot-x installs the chart bp-x"},
		"a slot installs the named chart":       {bp(mark, unlisted+"  manifests:\n    chart: bp-y\n"), other, 0, "slot-y installs the chart bp-y"},
		"the chart is a path":                   {bp(mark, unlisted+"  manifests:\n    chart: ./chart\n"), own, 0, "slot-x installs the chart bp-x"},
		"another value":                         {bp(strings.Replace(mark, "not-built", "later", 1), unlisted), other, 0, `is "later"; the only value is not-built`},
	} {
		tree := writeTree(t, map[string]string{where: c.file})
		got, err := withoutUnbuilt(tree, []found{{value: "h/openova-io/bp-x:1.0.0", where: where}}, c.slots)
		if c.fail != "" {
			if err == nil || !strings.Contains(err.Error(), c.fail) || !strings.HasPrefix(err.Error(), where) {
				t.Errorf("%s: error %v, want %q", name, err, c.fail)
			}
			continue
		}
		if err != nil || len(got) != c.kept {
			t.Errorf("%s: %v, %v; want %d", name, got, err, c.kept)
		}
	}
}

// TestBuildLeavesOutAnUnbuiltBlueprint: the image of the fixture's gamma, which
// no slot installs, is missing at the registry. The build fails until gamma
// says that its image is not built; then release.yaml has neither its chart nor
// its image.
func TestBuildLeavesOutAnUnbuiltBlueprint(t *testing.T) {
	src := filepath.Join(t.TempDir(), "fixture")
	if err := copyTree(fixture, src, "charts"); err != nil {
		t.Fatal(err)
	}
	reg := registry()
	delete(reg, "ghcr.io/fixture/gamma:0.3.0")
	d := testDeps(reg, filepath.Join(fixture, "charts"))
	file := filepath.Join(src, "platform", "gamma", "blueprint.yaml")
	own := string(readFile(file))
	write := func(text string) {
		if err := os.WriteFile(file, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	unlisted := strings.Replace(own, "spec:\n", "spec:\n  visibility: unlisted\n", 1)
	write(unlisted)
	sha := repoOf(t, src)
	if _, err := runBuild(t, src, sha, filepath.Join(t.TempDir(), "out"), d); err == nil || !strings.Contains(err.Error(), "ghcr.io/fixture/gamma:0.3.0: the registry answered 404") {
		t.Fatalf("unlisted alone: %v", err)
	}
	write(strings.Replace(unlisted, "metadata:\n", "metadata:\n  annotations:\n    "+imageState+": "+notBuilt+"\n", 1))
	sha = repoOf(t, src)
	out := filepath.Join(t.TempDir(), "out")
	if _, err := runBuild(t, src, sha, out, d); err != nil {
		t.Fatal(err)
	}
	for _, a := range readRelease(t, out).Artifacts {
		if strings.Contains(a.Path, "gamma") {
			t.Errorf("release.yaml lists %s", a.Path)
		}
	}
}
