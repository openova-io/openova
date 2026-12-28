package suite

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// databaseArchiveRules is, with regionLossRules, a file of the observability
// folder that is no objective: the alerts on the WAL archive of every database
// cluster.
const databaseArchiveRules = "database-archive.yaml"

// databaseArchiveAlert is what this test declares for one alert.
type databaseArchiveAlert struct {
	name, expr, wait, severity string
}

// databaseArchiveWant are the two states that end without a usable archive: an
// archiver that fails, and one that does not keep up.
var databaseArchiveWant = []databaseArchiveAlert{
	{
		"DatabaseArchiveFailing",
		"max by (namespace, cluster) (cnpg_pg_stat_archiver_last_failed_time) > max by (namespace, cluster) (cnpg_pg_stat_archiver_last_archived_time)",
		"15m", "critical",
	},
	{
		"DatabaseArchiveWaiting",
		"max by (namespace, cluster) (cnpg_collector_pg_wal_archive_status{value='ready'}) > 10",
		"15m", "warning",
	},
}

// checkDatabaseArchiveRules tells what the rule file lacks.
func checkDatabaseArchiveRules(data []byte) error {
	var f obsRuleFile
	dec := json.NewDecoder(obsStrip(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&f); err != nil {
		return err
	}
	if dec.More() {
		return errors.New("more than one object")
	}
	name := strings.TrimSuffix(databaseArchiveRules, ".yaml")
	if f.APIVersion != "monitoring.coreos.com/v1" || f.Kind != "PrometheusRule" || f.Metadata.Name != name {
		return fmt.Errorf("not the PrometheusRule %s", name)
	}
	if len(f.Spec.Groups) != 1 || len(f.Spec.Groups[0].Rules) != len(databaseArchiveWant) {
		return fmt.Errorf("want one group of %d rules", len(databaseArchiveWant))
	}
	for i, w := range databaseArchiveWant {
		r := f.Spec.Groups[0].Rules[i]
		if r.Alert != w.name || r.Expr != w.expr || r.For != w.wait {
			return fmt.Errorf("rule %d is %s %q for %s, want %s %q for %s", i, r.Alert, r.Expr, r.For, w.name, w.expr, w.wait)
		}
		labels := map[string]string{
			"severity":    w.severity,
			"namespace":   "{{ $labels.namespace }}",
			"entity_kind": "Cluster",
			"entity_name": "{{ $labels.cluster }}",
		}
		if !maps.Equal(r.Labels, labels) {
			return fmt.Errorf("%s has the labels %v, want %v", w.name, r.Labels, labels)
		}
		if !strings.Contains(r.Annotations["summary"], "{{ $labels.namespace }}/{{ $labels.cluster }}") {
			return fmt.Errorf("the summary of %s does not name the database", w.name)
		}
	}
	return nil
}

func readDatabaseArchiveRules(t *testing.T) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(obsRepo, obsObjectives, databaseArchiveRules))
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestDatabaseArchiveRules(t *testing.T) {
	if err := checkDatabaseArchiveRules(readDatabaseArchiveRules(t)); err != nil {
		t.Fatal(err)
	}
}

func TestDatabaseArchiveRulesCheckFails(t *testing.T) {
	good := string(readDatabaseArchiveRules(t))
	for name, c := range map[string][2]string{
		"the failing alert compares nothing":  {" > max by (namespace, cluster) (cnpg_pg_stat_archiver_last_archived_time)", " > 0"},
		"the failing alert is only a warning": {`"severity": "critical"`, `"severity": "warning"`},
		"the waiting alert is gone":           {`"alert": "DatabaseArchiveWaiting"`, `"alert": "Other"`},
		"the wait is a day":                   {`"for": "15m"`, `"for": "1d"`},
		"the alert names no database":         {`"entity_name": "{{ $labels.cluster }}"`, `"entity_name": "database"`},
		"an unknown field":                    {`"interval": "1m",`, `"interval": "1m", "limit": 1,`},
	} {
		t.Run(name, func(t *testing.T) {
			bad := strings.Replace(good, c[0], c[1], 1)
			if bad == good {
				t.Fatal("the case changes nothing")
			}
			if checkDatabaseArchiveRules([]byte(bad)) == nil {
				t.Fatal("accepted")
			}
		})
	}
}
