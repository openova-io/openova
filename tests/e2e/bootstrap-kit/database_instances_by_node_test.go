// THE INSTANCES OF ONE DATABASE CLUSTER ARE SPREAD BY NODE.
//
// A drain of a worker that held BOTH instances of gitea/gitea-pg never ended:
// the replica was evicted and could not start elsewhere (its volume is bound
// to the drained node), so the primary had no replica to hand over to and its
// disruption budget refused every eviction. Both were on one node because the
// chart keyed the instance anti-affinity on topology.kubernetes.io/region. A
// Cluster runs in one regional Kubernetes cluster whose nodes all carry the
// same region value, so that key separates nothing.
//
// The tests hold the default of every chart that renders a CNPG Cluster with
// its own spread. "preferred" is held too: a cluster of one node must still
// start every instance.
package bootstrapkit

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// dbnRegionSpread is a topologyKey line that names the region, as a literal or
// as the default of an expression.
var dbnRegionSpread = regexp.MustCompile(`topologyKey:.*topology\.kubernetes\.io/region`)

// TestBootstrapKit_NoDatabaseClusterSpreadsByRegion reads every template that
// holds a CNPG Cluster, so a chart added later is held as well.
func TestBootstrapKit_NoDatabaseClusterSpreadsByRegion(t *testing.T) {
	root := repoRoot(t)
	seen := 0
	for _, top := range []string{"platform", "products"} {
		err := filepath.WalkDir(filepath.Join(root, top), func(path string, d os.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() {
				if d.Name() == "node_modules" {
					return filepath.SkipDir
				}
				return nil
			}
			if !strings.Contains(path, "/chart/templates/") || filepath.Ext(path) != ".yaml" {
				return nil
			}
			raw, err := os.ReadFile(path) //nolint:gosec // G304: a chart template of this repository
			if err != nil {
				return err
			}
			text := string(raw)
			if !strings.Contains(text, "postgresql.cnpg.io/v1") || !strings.Contains(text, "kind: Cluster\n") {
				return nil
			}
			seen++
			rel, _ := filepath.Rel(root, path)
			for i, line := range strings.Split(text, "\n") {
				if dbnRegionSpread.MatchString(line) {
					t.Errorf("%s:%d spreads the instances of a database cluster by region; every node of its Kubernetes cluster has the same region, so they may share the node a drain empties: use kubernetes.io/hostname", rel, i+1)
				}
			}
			return nil
		})
		if err != nil {
			t.Fatalf("walk %s: %v", top, err)
		}
	}
	if seen < 5 {
		t.Fatalf("found %d templates with a CNPG Cluster, want at least the five charts of the test below: the walk is broken", seen)
	}
}

// dbnClusterOnly copies the Cluster template of a chart, its helpers and its
// values into a chart without dependencies: the render needs no download.
func dbnClusterOnly(t *testing.T, chart string) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "templates"), 0o750); err != nil {
		t.Fatal(err)
	}
	files, err := filepath.Glob(filepath.Join(chart, "templates", "_*.tpl"))
	if err != nil {
		t.Fatal(err)
	}
	files = append(files, filepath.Join(chart, "templates", "cnpg-cluster.yaml"), filepath.Join(chart, "values.yaml"))
	for _, from := range files {
		raw, err := os.ReadFile(from) //nolint:gosec // G304: a chart file of this repository
		if err != nil {
			t.Fatal(err)
		}
		rel, err := filepath.Rel(chart, from)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, rel), raw, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	raw, err := os.ReadFile(filepath.Join(chart, "Chart.yaml")) //nolint:gosec // G304: a chart file of this repository
	if err != nil {
		t.Fatal(err)
	}
	var meta map[string]any
	if err := yaml.Unmarshal(raw, &meta); err != nil {
		t.Fatal(err)
	}
	delete(meta, "dependencies")
	if raw, err = yaml.Marshal(meta); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "Chart.yaml"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestBootstrapKit_DatabaseInstancesAreSpreadByNode(t *testing.T) {
	helmBin := os.Getenv("HELM_BIN")
	if helmBin == "" {
		helmBin = "helm"
	}
	if _, err := exec.LookPath(helmBin); err != nil {
		t.Skipf("helm not on PATH (%v)", err)
	}
	root := repoRoot(t)
	for _, c := range []struct{ chart, instances string }{
		{"platform/gitea/chart", "postgres.cluster.instances"},
		{"platform/harbor/chart", "postgres.cluster.instances"},
		{"platform/powerdns/chart", "postgres.cluster.instances"},
		{"platform/temporal/chart", "catalystOverlay.cnpg.instances"},
		{"products/chargeback/chart", "cnpg.cluster.instances"},
	} {
		t.Run(c.chart, func(t *testing.T) {
			dir := dbnClusterOnly(t, filepath.Join(root, c.chart))
			render := func(instances string) map[string]any {
				t.Helper()
				var found []map[string]any
				for _, doc := range cbdRender(t, helmBin, dir, "db", ".", "--api-versions", "postgresql.cnpg.io/v1", "--set", c.instances+"="+instances) {
					if doc["kind"] == "Cluster" {
						found = append(found, doc)
					}
				}
				if len(found) != 1 {
					t.Fatalf("%s=%s renders %d Clusters, want 1", c.instances, instances, len(found))
				}
				return found[0]
			}

			two := render("2")
			if got := cbDig(two, "spec", "affinity", "topologyKey"); got != "kubernetes.io/hostname" {
				t.Errorf("two instances: affinity.topologyKey = %v, want kubernetes.io/hostname: any wider key lets both share the node a drain empties", got)
			}
			if got := cbDig(two, "spec", "affinity", "podAntiAffinityType"); got != "preferred" {
				t.Errorf("two instances: affinity.podAntiAffinityType = %v, want preferred: a cluster of one node must still start both", got)
			}
			if got := cbDig(two, "spec", "enablePDB"); got != nil {
				t.Errorf("two instances: enablePDB = %v, want it absent: CNPG keeps its budgets", got)
			}

			one := render("1")
			// A CNPG Cluster takes its tolerations inside affinity; they bind no
			// instance to a node and spread none.
			switch got := cbDig(one, "spec", "affinity").(type) {
			case nil:
			case map[string]any:
				for key, value := range got {
					if key != "tolerations" {
						t.Errorf("one instance: affinity.%s = %v, want nothing but tolerations", key, value)
					}
				}
			default:
				t.Errorf("one instance: affinity = %v, want none", got)
			}
			if got := cbDig(one, "spec", "enablePDB"); got != false {
				t.Errorf("one instance: enablePDB = %v, want false: no drain can finish otherwise", got)
			}
		})
	}
}
