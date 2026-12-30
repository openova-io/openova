package bootstrapkit

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

var (
	seedNameRe  = regexp.MustCompile(`(?m)^  name: (bp-[a-z0-9-]+)$`)
	seedChartRe = regexp.MustCompile(`(?m)^  source:\n(?:    .*\n)*?    chart: "?([^"\s]+)"?$`)
)

// TestCatalogSeed_SourceChartIsTheChartTheReleasePublishes holds that the
// source of every seeded Blueprint names the chart its release publishes: the
// chart spec.manifests.chart names, as the release bill reads it, and the
// Blueprint's own name where that field is absent or a path such as ./chart.
// A source with another chart name points at an artifact nobody publishes.
func TestCatalogSeed_SourceChartIsTheChartTheReleasePublishes(t *testing.T) {
	root := repoRoot(t)
	raw, err := os.ReadFile(filepath.Join(root, "products", "catalyst", "chart", "templates", "catalog-seed", "blueprints.yaml")) //nolint:gosec // G304: a fixed file of this repository
	if err != nil {
		t.Fatal(err)
	}
	seeded := map[string]string{}
	for _, doc := range strings.Split(string(raw), "\n---\n") {
		name := seedNameRe.FindStringSubmatch(doc)
		if name == nil {
			continue
		}
		chart := seedChartRe.FindStringSubmatch(doc)
		if chart == nil {
			t.Errorf("%s: the seeded object has no spec.source.chart", name[1])
			continue
		}
		seeded[name[1]] = chart[1]
	}

	named, path := 0, 0
	for _, top := range []string{"platform", "products"} {
		files, err := filepath.Glob(filepath.Join(root, top, "*", "blueprint.yaml"))
		if err != nil {
			t.Fatal(err)
		}
		for _, file := range files {
			raw, err := os.ReadFile(file) //nolint:gosec // G304: a file of this repository, found by the glob above
			if err != nil {
				t.Fatal(err)
			}
			var bp struct {
				Metadata struct {
					Name string `yaml:"name"`
				} `yaml:"metadata"`
				Spec struct {
					Manifests struct {
						Chart string `yaml:"chart"`
					} `yaml:"manifests"`
				} `yaml:"spec"`
			}
			if err := yaml.Unmarshal(raw, &bp); err != nil {
				t.Fatalf("%s: %v", file, err)
			}
			got, ok := seeded[bp.Metadata.Name]
			if !ok {
				continue // named by a seed-exclusions.yaml
			}
			want := bp.Spec.Manifests.Chart
			if want == "" || strings.Contains(want, "/") {
				want = bp.Metadata.Name
				path++
			} else {
				named++
			}
			if got != want {
				t.Errorf("%s: the seed's source has the chart %q, the release publishes %q", bp.Metadata.Name, got, want)
			}
		}
	}
	if named == 0 || path == 0 {
		t.Fatalf("read %d Blueprints that name their chart and %d that do not: the test judged nothing", named, path)
	}
	if got := seeded["bp-vcluster"]; got != "vcluster" {
		t.Errorf("bp-vcluster: the seed's source has the chart %q, want vcluster", got)
	}
}
