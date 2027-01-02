package bootstrapkit

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// databaseScrape is the part of the collector's values that decides which
// series of a database instance reach the metric store.
type databaseScrape struct {
	Collector struct {
		Config struct {
			Receivers map[string]struct {
				Config struct {
					Jobs []struct {
						Discovery []struct {
							Role       string `yaml:"role"`
							Namespaces any    `yaml:"namespaces"`
							Selectors  []struct {
								Label string `yaml:"label"`
							} `yaml:"selectors"`
						} `yaml:"kubernetes_sd_configs"`
						Series []struct {
							Source []string `yaml:"source_labels"`
							Regex  string   `yaml:"regex"`
							Action string   `yaml:"action"`
						} `yaml:"metric_relabel_configs"`
					} `yaml:"scrape_configs"`
				} `yaml:"config"`
			} `yaml:"receivers"`
		} `yaml:"config"`
	} `yaml:"opentelemetry-collector"`
}

// checkDatabaseScrape tells why an alert of the rule file would stay silent for
// a database in the namespace given.
func checkDatabaseScrape(values, rules []byte, namespace string) error {
	var v databaseScrape
	if err := yaml.Unmarshal(values, &v); err != nil {
		return err
	}
	jobs := v.Collector.Config.Receivers["prometheus/cnpg"].Config.Jobs
	if len(jobs) != 1 || len(jobs[0].Discovery) != 1 || len(jobs[0].Discovery[0].Selectors) != 1 {
		return errors.New("the receiver prometheus/cnpg is not one job with one discovery")
	}
	job := jobs[0]
	if d := job.Discovery[0]; d.Role != "pod" || d.Namespaces != nil || d.Selectors[0].Label != "cnpg.io/podRole=instance" {
		return fmt.Errorf("the collector looks for %s %q in the namespaces %v, not for every database instance", d.Role, d.Selectors[0].Label, d.Namespaces)
	}
	// The file is JSON below its comment lines, which YAML reads as it is.
	var f struct {
		Spec struct {
			Groups []struct {
				Rules []struct {
					Alert string `yaml:"alert"`
					Expr  string `yaml:"expr"`
				} `yaml:"rules"`
			} `yaml:"groups"`
		} `yaml:"spec"`
	}
	if err := yaml.Unmarshal(rules, &f); err != nil {
		return err
	}
	if len(f.Spec.Groups) == 0 {
		return errors.New("the file holds no rules")
	}
	for _, g := range f.Spec.Groups {
		for _, r := range g.Rules {
			series := regexp.MustCompile(`\bcnpg_\w+`).FindAllString(r.Expr, -1)
			if len(series) == 0 {
				return fmt.Errorf("%s reads no series of a database", r.Alert)
			}
			if strings.Contains(r.Expr, "namespace=") || strings.Contains(r.Expr, "namespace!") {
				return fmt.Errorf("%s speaks for some namespaces only", r.Alert)
			}
			for _, name := range series {
				for _, keep := range job.Series {
					label := map[string]string{"namespace": namespace, "__name__": name}
					var joined []string
					for _, l := range keep.Source {
						joined = append(joined, label[l])
					}
					re, err := regexp.Compile("^(?:" + keep.Regex + ")$")
					if err != nil {
						return err
					}
					if keep.Action != "keep" || !re.MatchString(strings.Join(joined, ";")) {
						return fmt.Errorf("the collector does not forward %s of a database in %s, which %s reads", name, namespace, r.Alert)
					}
				}
			}
		}
	}
	return nil
}

// A database in the namespace of an Organization raises the alerts as one of
// the platform does: the collector finds it, and forwards each series an alert
// reads.
func TestDatabaseArchiveAlertsReadEveryDatabase(t *testing.T) {
	root := repoRoot(t)
	read := func(path string) []byte {
		data, err := os.ReadFile(filepath.Join(root, path)) //nolint:gosec // a file of this repository, named by the test
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	const folder = "clusters/_template/sovereign-region/observability/"
	values, archive := read("platform/opentelemetry/chart/values.yaml"), read(folder+"database-archive.yaml")
	for _, ns := range []string{"conformance", "shared-data"} {
		for file, rules := range map[string][]byte{"database-archive.yaml": archive, "event-outbox.yaml": read(folder + "event-outbox.yaml")} {
			if err := checkDatabaseScrape(values, rules, ns); err != nil {
				t.Errorf("%s, a database in %s: %v", file, ns, err)
			}
		}
	}
	for name, c := range map[string][2]string{
		"the archiver's series are dropped":   {"cnpg_pg_stat_archiver_.+|", ""},
		"the waiting segments are dropped":    {"cnpg_collector_pg_wal_archive_status|", ""},
		"the collector names its namespaces":  {"label: \"cnpg.io/podRole=instance\"", "label: \"cnpg.io/podRole=instance\"\n                  namespaces: {names: [shared-data]}"},
		"the collector reads the heads alone": {"label: \"cnpg.io/podRole=instance\"", "label: \"cnpg.io/podRole=instance,role=primary\""},
	} {
		t.Run(name, func(t *testing.T) {
			bad := strings.Replace(string(values), c[0], c[1], 1)
			if bad == string(values) {
				t.Fatal("the case changes nothing")
			}
			if checkDatabaseScrape([]byte(bad), archive, "conformance") == nil {
				t.Fatal("accepted")
			}
		})
	}
}
