package suite

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"strings"
	"testing"
)

// provisioningOutboxRules holds the alerts on an answer of the provisioning
// service that does not leave. That the service reports the series, and that an
// event held back passes the threshold, is held by
// core/services/provisioning/handlers/outbox_age_test.go.
const provisioningOutboxRules = "provisioning-outbox.yaml"

// checkProvisioningOutboxRules tells what the rule file lacks.
func checkProvisioningOutboxRules(data []byte) error {
	var f obsRuleFile
	dec := json.NewDecoder(obsStrip(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&f); err != nil {
		return err
	}
	if dec.More() {
		return errors.New("more than one object")
	}
	if f.APIVersion != "monitoring.coreos.com/v1" || f.Kind != "PrometheusRule" || f.Metadata.Name != "provisioning-outbox" {
		return errors.New("not the PrometheusRule provisioning-outbox")
	}
	const series = "provisioning_outbox_oldest_waiting_age_seconds"
	want := []struct{ alert, expr, wait, says string }{
		{"ProvisioningAnswerStandsStill", "max by (namespace) (" + series + ") > 300", "", "{{ $value | humanizeDuration }}"},
		{"ProvisioningAnswersUnwatched", "max by (namespace) (last_over_time(" + series + "[1d])) unless max by (namespace) (" + series + ")", "5m", "does not run or does not answer"},
	}
	if len(f.Spec.Groups) != 1 || len(f.Spec.Groups[0].Rules) != len(want) {
		return fmt.Errorf("want one group of %d rules", len(want))
	}
	labels := map[string]string{
		"severity":    "critical",
		"namespace":   "{{ $labels.namespace }}",
		"entity_kind": "Deployment",
		"entity_name": "provisioning",
	}
	for i, w := range want {
		r := f.Spec.Groups[0].Rules[i]
		if r.Alert != w.alert || r.Expr != w.expr || r.For != w.wait {
			return fmt.Errorf("rule %d is %s %q for %q, want %s %q for %q", i, r.Alert, r.Expr, r.For, w.alert, w.expr, w.wait)
		}
		if !maps.Equal(r.Labels, labels) {
			return fmt.Errorf("the labels of %s are %v, want %v", r.Alert, r.Labels, labels)
		}
		if !strings.Contains(r.Annotations["summary"], w.says) {
			return fmt.Errorf("the summary of %s lacks %q", r.Alert, w.says)
		}
	}
	return nil
}

func TestProvisioningOutboxRules(t *testing.T) {
	if err := checkProvisioningOutboxRules(readEventOutboxFile(t, obsObjectives, provisioningOutboxRules)); err != nil {
		t.Fatal(err)
	}
}

func TestProvisioningOutboxRulesCheckFails(t *testing.T) {
	good := string(readEventOutboxFile(t, obsObjectives, provisioningOutboxRules))
	for name, c := range map[string][2]string{
		"the alert waits a day":                {" > 300", " > 86400"},
		"the alert is only a warning":          {`"severity": "critical"`, `"severity": "warning"`},
		"the alert names no service":           {`"entity_name": "provisioning"`, `"entity_name": "service"`},
		"the alert gives no age":               {"{{ $value | humanizeDuration }}", "long"},
		"a service that is gone raises none":   {"ProvisioningAnswersUnwatched", "ProvisioningAnswersUnseen"},
		"a service that starts raises one":     {`"for": "5m"`, `"for": "0m"`},
		"a service that is there raises one":   {"unless", "or"},
		"a service that never was there is it": {"last_over_time(provisioning_outbox_oldest_waiting_age_seconds[1d])", "up"},
	} {
		t.Run(name, func(t *testing.T) {
			bad := strings.ReplaceAll(good, c[0], c[1])
			if bad == good {
				t.Fatal("the case changes nothing")
			}
			if checkProvisioningOutboxRules([]byte(bad)) == nil {
				t.Fatal("accepted")
			}
		})
	}
}
