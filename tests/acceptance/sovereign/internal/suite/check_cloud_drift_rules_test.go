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

const (
	// cloudDriftRules is a file of the observability folder that is no
	// objective: the alerts on a cloud that differs, or of which nobody knows.
	cloudDriftRules = "cloud-drift.yaml"

	cloudDriftMetric = "catalyst_cloud_watch"
	// cloudDriftSource is the file of the control-plane API that registers the
	// metric.
	cloudDriftSource = "products/catalyst/bootstrap/api/internal/cloudwatch/cloudwatch.go"
)

// checkCloudDriftRules tells what the rule file lacks.
func checkCloudDriftRules(data []byte) error {
	var f obsRuleFile
	dec := json.NewDecoder(obsStrip(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&f); err != nil {
		return err
	}
	if dec.More() {
		return errors.New("more than one object")
	}
	if f.APIVersion != "monitoring.coreos.com/v1" || f.Kind != "PrometheusRule" || f.Metadata.Name != "cloud-drift" {
		return errors.New("not the PrometheusRule cloud-drift")
	}
	if len(f.Spec.Groups) != 1 || len(f.Spec.Groups[0].Rules) != 2 {
		return errors.New("want one group of two rules")
	}
	for i, want := range []struct{ alert, by, result, wait string }{
		{"CloudDiffers", "namespace, cloud, provider", watchDifference, ""},
		{"CloudNotKnown", "namespace, cloud", watchNotKnown, "4h"},
	} {
		r := f.Spec.Groups[0].Rules[i]
		expr := fmt.Sprintf("max by (%s) (max_over_time(%s{result=%q}[10m])) > 0", want.by, cloudDriftMetric, want.result)
		if r.Alert != want.alert || r.Expr != expr || r.For != want.wait {
			return fmt.Errorf("the rule is %s %q for %q, want %s %q for %q", r.Alert, r.Expr, r.For, want.alert, expr, want.wait)
		}
		labels := map[string]string{
			"severity":    "warning",
			"namespace":   "{{ $labels.namespace }}",
			"entity_kind": "Cloud",
			"entity_name": "{{ $labels.cloud }}",
		}
		if !maps.Equal(r.Labels, labels) {
			return fmt.Errorf("%s has the labels %v, want %v", r.Alert, r.Labels, labels)
		}
		if !strings.Contains(r.Annotations["summary"], "{{ $labels.cloud }}") {
			return fmt.Errorf("the summary of %s does not name the cloud", r.Alert)
		}
	}
	return nil
}

func readCloudDriftFile(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Clean(filepath.Join(obsRepo, path)))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// The alerts read the metric that the API registers, and the record the gate
// reads is the one the platform writes.
func TestCloudDriftRules(t *testing.T) {
	if err := checkCloudDriftRules([]byte(readCloudDriftFile(t, obsObjectives+"/"+cloudDriftRules))); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(readCloudDriftFile(t, cloudDriftSource), `"`+cloudDriftMetric+`"`) {
		t.Fatalf("%s registers no metric %s", cloudDriftSource, cloudDriftMetric)
	}
	// This module has no dependency, so it holds the words of the record itself.
	source := strings.Join(strings.Fields(readCloudDriftFile(t, "core/controllers/pkg/cloudwatch/cloudwatch.go")), " ")
	for _, want := range []string{
		`Name = "` + watchRecordName + `"`, `Namespace = "` + ownershipStatusNS + `"`, `First = "` + watchFirst + `"`,
		`NoChange Result = "` + watchNoChange + `"`, `Difference Result = "` + watchDifference + `"`, `NotKnown Result = "` + watchNotKnown + `"`,
		`Every = 3 * time.Hour`, `TooOld = 3 * Every`,
	} {
		if !strings.Contains(source, want) {
			t.Errorf("the record of the platform does not say %s", want)
		}
	}
	if watchTooOld.Hours() != 9 {
		t.Errorf("the gate calls a plan too old after %s, the platform after 9h", watchTooOld)
	}
}

func TestCloudDriftRulesCheckFails(t *testing.T) {
	good := readCloudDriftFile(t, obsObjectives+"/"+cloudDriftRules)
	for name, c := range map[string][2]string{
		"another metric":             {"catalyst_cloud_watch{", "catalyst_cloud{"},
		"another result":             {`result=\"difference\"`, `result=\"no-change\"`},
		"a difference waits a day":   {`"alert": "CloudDiffers",`, `"alert": "CloudDiffers", "for": "1d",`},
		"not known never fires":      {`"for": "4h"`, `"for": "400h"`},
		"the alert names no cloud":   {`"entity_name": "{{ $labels.cloud }}"`, `"entity_name": "clouds"`},
		"the summary names no cloud": {"The cloud {{ $labels.cloud }}", "A cloud"},
		"an unknown field":           {`"interval": "1m",`, `"interval": "1m", "limit": 1,`},
	} {
		t.Run(name, func(t *testing.T) {
			bad := strings.Replace(good, c[0], c[1], 1)
			if bad == good {
				t.Fatal("the case changes nothing")
			}
			if checkCloudDriftRules([]byte(bad)) == nil {
				t.Fatal("accepted")
			}
		})
	}
}
