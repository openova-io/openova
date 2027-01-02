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

// objectStorePlacesRules is one of the files of the observability folder that
// are no objective: the alert before the object store has no place for a bucket.
const objectStorePlacesRules = "object-store-places.yaml"

// checkObjectStorePlacesRules tells what the rule file lacks.
func checkObjectStorePlacesRules(data []byte) error {
	var f obsRuleFile
	dec := json.NewDecoder(obsStrip(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&f); err != nil {
		return err
	}
	if dec.More() {
		return errors.New("more than one object")
	}
	name := strings.TrimSuffix(objectStorePlacesRules, ".yaml")
	if f.APIVersion != "monitoring.coreos.com/v1" || f.Kind != "PrometheusRule" || f.Metadata.Name != name {
		return fmt.Errorf("not the PrometheusRule %s", name)
	}
	if len(f.Spec.Groups) != 1 || len(f.Spec.Groups[0].Rules) != 1 {
		return errors.New("want one group of one rule")
	}
	r := f.Spec.Groups[0].Rules[0]
	const expr = "sum by (namespace) (SeaweedFS_volumeServer_volumes{type='volume'}) / sum by (namespace) (SeaweedFS_volumeServer_max_volumes) > 0.8"
	if r.Alert != "ObjectStorePlacesLow" || r.Expr != expr || r.For != "15m" {
		return fmt.Errorf("the rule is %s %q for %s", r.Alert, r.Expr, r.For)
	}
	labels := map[string]string{
		"severity":    "warning",
		"namespace":   "{{ $labels.namespace }}",
		"entity_kind": "StatefulSet",
		"entity_name": "seaweedfs-volume",
	}
	if !maps.Equal(r.Labels, labels) {
		return fmt.Errorf("the alert has the labels %v, want %v", r.Labels, labels)
	}
	if !strings.Contains(r.Annotations["summary"], "{{ $value | humanizePercentage }}") {
		return errors.New("the summary does not say how many places are taken")
	}
	return nil
}

func readObjectStorePlacesRules(t *testing.T) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(obsRepo, obsObjectives, objectStorePlacesRules))
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestObjectStorePlacesRules(t *testing.T) {
	if err := checkObjectStorePlacesRules(readObjectStorePlacesRules(t)); err != nil {
		t.Fatal(err)
	}
	runbook, err := os.ReadFile(filepath.Join(obsRepo, "docs", "RUNBOOKS.md"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"The object store runs out of places\n", "`ObjectStorePlacesLow`", "`SEAWEEDFS_VOLUMES_PER_SERVER`"} {
		if !strings.Contains(string(runbook), want) {
			t.Errorf("the runbook does not hold %q", want)
		}
	}
}

func TestObjectStorePlacesRulesCheckFails(t *testing.T) {
	good := string(readObjectStorePlacesRules(t))
	for name, c := range map[string][2]string{
		"the alert comes when the store is full": {"> 0.8", "> 0.99"},
		"the places are not read":                {"SeaweedFS_volumeServer_max_volumes", "vector(300)"},
		"the wait is a day":                      {`"for": "15m"`, `"for": "1d"`},
		"the alert names no entity":              {`"entity_name": "seaweedfs-volume"`, `"entity_name": ""`},
		"an unknown field":                       {`"interval": "1m",`, `"interval": "1m", "limit": 1,`},
	} {
		t.Run(name, func(t *testing.T) {
			bad := strings.Replace(good, c[0], c[1], 1)
			if bad == good {
				t.Fatal("the case changes nothing")
			}
			if checkObjectStorePlacesRules([]byte(bad)) == nil {
				t.Fatal("accepted")
			}
		})
	}
}
