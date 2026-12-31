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
	// auditRecordRules is a file of the observability folder that is no
	// objective: the alert on an audit record that waits for the stream.
	auditRecordRules = "audit-record-waiting.yaml"

	auditRecordMetric = "catalyst_audit_records_waiting"
	// auditRecordSource is the file of the control-plane API that registers
	// the metric.
	auditRecordSource = "products/catalyst/bootstrap/api/internal/audit/outbox.go"
)

// checkAuditRecordRules tells what the rule file lacks.
func checkAuditRecordRules(data []byte) error {
	var f obsRuleFile
	dec := json.NewDecoder(obsStrip(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&f); err != nil {
		return err
	}
	if dec.More() {
		return errors.New("more than one object")
	}
	name := strings.TrimSuffix(auditRecordRules, ".yaml")
	if f.APIVersion != "monitoring.coreos.com/v1" || f.Kind != "PrometheusRule" || f.Metadata.Name != name {
		return fmt.Errorf("not the PrometheusRule %s", name)
	}
	if len(f.Spec.Groups) != 1 || len(f.Spec.Groups[0].Rules) != 1 {
		return errors.New("want one group of one rule")
	}
	r := f.Spec.Groups[0].Rules[0]
	expr := "max by (namespace) (" + auditRecordMetric + ") > 0"
	if r.Alert != "AuditRecordWaiting" || r.Expr != expr || r.For != "15m" {
		return fmt.Errorf("the rule is %s %q for %s, want AuditRecordWaiting %q for 15m", r.Alert, r.Expr, r.For, expr)
	}
	labels := map[string]string{
		"severity":    "warning",
		"namespace":   "{{ $labels.namespace }}",
		"entity_kind": "Deployment",
		"entity_name": "catalyst-api",
	}
	if !maps.Equal(r.Labels, labels) {
		return fmt.Errorf("the alert has the labels %v, want %v", r.Labels, labels)
	}
	if r.Annotations["summary"] == "" {
		return errors.New("the alert has no summary")
	}
	return nil
}

func readAuditRecordFile(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Clean(filepath.Join(obsRepo, path)))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// The alert reads the metric that the API registers.
func TestAuditRecordRules(t *testing.T) {
	if err := checkAuditRecordRules([]byte(readAuditRecordFile(t, obsObjectives+"/"+auditRecordRules))); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(readAuditRecordFile(t, auditRecordSource), `"`+auditRecordMetric+`"`) {
		t.Fatalf("%s registers no metric %s", auditRecordSource, auditRecordMetric)
	}
}

func TestAuditRecordRulesCheckFails(t *testing.T) {
	good := readAuditRecordFile(t, obsObjectives+"/"+auditRecordRules)
	for name, c := range map[string][2]string{
		"another metric":            {"(catalyst_audit_records_waiting)", "(catalyst_audit_records)"},
		"some records may wait":     {"> 0", "> 10"},
		"the alert is gone":         {`"alert": "AuditRecordWaiting"`, `"alert": "Other"`},
		"the wait is a day":         {`"for": "15m"`, `"for": "1d"`},
		"the alert names no entity": {`"entity_name": "catalyst-api"`, `"entity_name": ""`},
		"no summary":                {`"summary": "`, `"other": "`},
		"an unknown field":          {`"interval": "1m",`, `"interval": "1m", "limit": 1,`},
	} {
		t.Run(name, func(t *testing.T) {
			bad := strings.Replace(good, c[0], c[1], 1)
			if bad == good {
				t.Fatal("the case changes nothing")
			}
			if checkAuditRecordRules([]byte(bad)) == nil {
				t.Fatal("accepted")
			}
		})
	}
}
