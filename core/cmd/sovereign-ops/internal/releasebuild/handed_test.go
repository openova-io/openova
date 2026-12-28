package releasebuild

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestTheReleaseListsTheImagesAControllerStarts: the images of the Jobs and
// Pods that a controller of the kit starts are artifacts of the release. Such
// an image stands in no image field of the chart, only in an argument or an
// environment variable of the controller; an installed environment's registry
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
		{"bp-machine-operations", "platform/machine-operations/chart", []string{"machine-runner"}},
		{"bp-guacamole", "platform/guacamole/chart", []string{"guacd", "access-session-agent", "access-db-proxy",
			"access-tool-psql", "access-browser", "access-tool-db-desktop"}},
	} {
		t.Run(c.release, func(t *testing.T) {
			chart := filepath.Join(t.TempDir(), c.release)
			if err := copyTree(filepath.Join(realTree, filepath.FromSlash(c.chart)), chart, "charts"); err != nil {
				t.Fatal(err)
			}
			if c.release == "bp-guacamole" {
				// Its dependency is a library chart of which it uses nothing: an
				// empty stand-in, so the test downloads nothing.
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
			if j == nil {
				t.Fatalf("the kit has no slot of %s", c.release)
			}
			d := deps{
				fetch: func(_ context.Context, _ ref, dst string) (string, error) {
					out := filepath.Join(dst, c.release)
					return out, copyTree(chart, out, "")
				},
				render: helmTemplate("helm"),
			}
			images, err := chartImages(context.Background(), d, j, t.TempDir(), nil)
			if err != nil {
				t.Fatal(err)
			}
			for _, name := range c.images {
				listed := ""
				for _, f := range images {
					if strings.HasPrefix(f.value, firstParty+name+":") || strings.HasPrefix(f.value, firstParty+name+"@") {
						listed = f.value
					}
				}
				if listed == "" {
					t.Errorf("the renderings of %s list no image %s%s, which its controller starts", j.where, firstParty, name)
					continue
				}
				t.Logf("listed: %s", listed)
			}
		})
	}
}
