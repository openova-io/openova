package releasebuild

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// firstParty is where the platform's own images are published.
const firstParty = "ghcr.io/openova-io/openova/"

// TestTheReleaseListsTheImagesAControllerStarts: the images of the Jobs and
// Pods that a controller of the kit starts are artifacts of the release. Such
// an image stands in no image field of the chart, only in an argument, an
// environment variable or a ConfigMap of the controller; an installed environment's registry
// holds what the release lists and nothing else, so an image the build leaves
// out ends in ImagePullBackOff. The charts are those of this tree, rendered
// with the values of their slots in the real kit.
func TestTheReleaseListsTheImagesAControllerStarts(t *testing.T) {
	if _, err := exec.LookPath("helm"); err != nil {
		t.Fatal("helm is not on PATH: the build renders with it")
	}
	k := realKit(t)
	for _, c := range []struct {
		release, chart string
		images         []string
	}{
		{"bp-machine-operations", "platform/machine-operations/chart", []string{firstParty + "machine-runner"}},
		{"bp-guacamole", "platform/guacamole/chart", []string{firstParty + "guacd", firstParty + "access-session-agent",
			firstParty + "access-db-proxy", firstParty + "access-tool-psql", firstParty + "access-browser", firstParty + "access-tool-db-desktop"}},
		{"bp-system-upgrade-controller", "platform/system-upgrade-controller/chart", []string{"rancher/kubectl"}},
		// No slot installs it, and without a binding it starts nothing: its
		// image stands in its values.
		{"bp-capability-probe", "platform/capability-probe/chart", []string{firstParty + "capability-probe"}},
	} {
		t.Run(c.release, func(t *testing.T) {
			chart := filepath.Join(t.TempDir(), c.release)
			if err := copyTree(filepath.Join(realTree, filepath.FromSlash(c.chart)), chart, "charts"); err != nil {
				t.Fatal(err)
			}
			if c.release == "bp-machine-operations" || c.release == "bp-guacamole" {
				// Both take their sign-in to the message bus from the
				// repository's own library chart.
				lib := filepath.Join(realTree, "platform", "secrets-lib", "chart")
				if err := copyTree(lib, filepath.Join(chart, "charts", "secrets-lib"), "charts"); err != nil {
					t.Fatal(err)
				}
			}
			if c.release == "bp-guacamole" {
				// Its other dependency is a library chart of which it uses
				// nothing: an empty stand-in, so the test downloads nothing.
				common := filepath.Join(chart, "charts", "common")
				if err := os.MkdirAll(common, 0o750); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(common, "Chart.yaml"), []byte("apiVersion: v2\nname: common\nversion: 0.1.3\ntype: library\n"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			var j *chartJob
			for _, s := range k.slots {
				if strings.Contains(s.where, "(HelmRelease "+c.release+")") {
					j = &chartJob{r: s.chart, where: s.where, slots: []*slot{s}}
				}
			}
			if c.release == "bp-capability-probe" {
				j = probeJob(t)
			}
			if j == nil {
				t.Fatalf("the kit has no slot of %s", c.release)
			}
			d := deps{
				fetch: func(_ context.Context, _ ref, dst string) (string, error) {
					out := filepath.Join(dst, c.release)
					return out, copyTree(chart, out, "")
				},
				render: helmTemplate("helm"),
				kube:   realKube(t),
			}
			images, err := chartImages(context.Background(), d, j, t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			for _, name := range c.images {
				listed := ""
				for _, f := range images {
					if v := "/" + f.value; strings.Contains(v, "/"+name+":") || strings.Contains(v, "/"+name+"@") {
						listed = f.value
					}
				}
				if listed == "" {
					t.Errorf("the renderings of %s list no image %s, which it starts", j.where, name)
					continue
				}
				t.Logf("listed: %s", listed)
			}
		})
	}
}

// probeJob is the build's job of the capability probe's chart, taken from the
// Blueprints of this tree the way the build takes them: the catalog's charts
// without those that say their image is not built.
func probeJob(t *testing.T) *chartJob {
	t.Helper()
	bps, err := blueprintCharts(realTree, "ghcr.io", "openova-io")
	if err == nil {
		bps, err = withoutUnbuilt(realTree, bps, nil)
	}
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range bps {
		if f.where == "platform/capability-probe/blueprint.yaml" {
			r, err := parseRef(f.value)
			if err != nil {
				t.Fatal(err)
			}
			return &chartJob{r: r, where: f.where}
		}
	}
	t.Fatal("the capability probe is no chart of the release")
	return nil
}
