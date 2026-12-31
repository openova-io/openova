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

// regionLossRules is the alert on a database that would lose writes with its
// region. The series is the gauge of the continuum controller.
const regionLossRules = "region-loss.yaml"

// checkRegionLossRules tells what the rule file lacks.
func checkRegionLossRules(data []byte) error {
	var f obsRuleFile
	dec := json.NewDecoder(obsStrip(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&f); err != nil {
		return err
	}
	if dec.More() {
		return errors.New("more than one object")
	}
	if f.APIVersion != "monitoring.coreos.com/v1" || f.Kind != "PrometheusRule" || f.Metadata.Name != "region-loss" {
		return errors.New("not the PrometheusRule region-loss")
	}
	if len(f.Spec.Groups) != 1 || len(f.Spec.Groups[0].Rules) != 1 {
		return errors.New("want one group of one rule")
	}
	r := f.Spec.Groups[0].Rules[0]
	if r.Alert != "RegionLossNotCovered" || r.For != "15m" ||
		r.Expr != "max by (database_namespace, database) (continuum_region_loss_uncovered) == 1" {
		return fmt.Errorf("the rule is %s %q for %s", r.Alert, r.Expr, r.For)
	}
	labels := map[string]string{
		"severity":    "critical",
		"namespace":   "{{ $labels.database_namespace }}",
		"entity_kind": "Application",
		"entity_name": "{{ $labels.database }}",
	}
	if !maps.Equal(r.Labels, labels) {
		return fmt.Errorf("the alert has the labels %v, want %v", r.Labels, labels)
	}
	if !strings.Contains(r.Annotations["summary"], "{{ $labels.database_namespace }}/{{ $labels.database }}") {
		return errors.New("the summary does not name the database")
	}
	return nil
}

func readRegionLossRules(t *testing.T) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(obsRepo, obsObjectives, regionLossRules))
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestRegionLossRules(t *testing.T) {
	if err := checkRegionLossRules(readRegionLossRules(t)); err != nil {
		t.Fatal(err)
	}
	// The series the alert reads is the one the controller registers.
	src, err := os.ReadFile(filepath.Join(obsRepo, "core/controllers/continuum/internal/controller/regionloss.go"))
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{`"continuum_region_loss_uncovered"`, `"database_namespace"`, `"database"`} {
		if !strings.Contains(string(src), name) {
			t.Fatalf("the controller does not report %s", name)
		}
	}
}

func TestRegionLossRulesCheckFails(t *testing.T) {
	good := string(readRegionLossRules(t))
	for name, c := range map[string][2]string{
		"a covered database raises it": {") == 1", ") == 0"},
		"the wait is a day":            {`"for": "15m"`, `"for": "1d"`},
		"it is only a warning":         {`"severity": "critical"`, `"severity": "warning"`},
		"the alert names no database":  {`"entity_name": "{{ $labels.database }}"`, `"entity_name": "database"`},
		"an unknown field":             {`"interval": "1m",`, `"interval": "1m", "limit": 1,`},
	} {
		t.Run(name, func(t *testing.T) {
			bad := strings.Replace(good, c[0], c[1], 1)
			if bad == good {
				t.Fatal("the case changes nothing")
			}
			if checkRegionLossRules([]byte(bad)) == nil {
				t.Fatal("accepted")
			}
		})
	}
}
