package suite

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// eventOutboxRules is the other file of the observability folder that is no
// objective: the alert on an event that does not leave its outbox.
const eventOutboxRules = "event-outbox.yaml"

// checkEventOutboxRules tells what the rule file lacks.
func checkEventOutboxRules(data []byte) error {
	var f obsRuleFile
	dec := json.NewDecoder(obsStrip(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&f); err != nil {
		return err
	}
	if dec.More() {
		return errors.New("more than one object")
	}
	if f.APIVersion != "monitoring.coreos.com/v1" || f.Kind != "PrometheusRule" || f.Metadata.Name != "event-outbox" {
		return errors.New("not the PrometheusRule event-outbox")
	}
	if len(f.Spec.Groups) != 1 || len(f.Spec.Groups[0].Rules) != 1 {
		return errors.New("want one group of one rule")
	}
	r := f.Spec.Groups[0].Rules[0]
	expr := "max by (namespace, cluster, datname, subject) (cnpg_outbox_oldest_unsent_age_seconds) > 300"
	if r.Alert != "EventOutboxStandsStill" || r.Expr != expr || r.For != "" {
		return fmt.Errorf("the rule is %s %q for %q, want EventOutboxStandsStill %q without a wait", r.Alert, r.Expr, r.For, expr)
	}
	labels := map[string]string{
		"severity":    "critical",
		"namespace":   "{{ $labels.namespace }}",
		"entity_kind": "Cluster",
		"entity_name": "{{ $labels.cluster }}",
	}
	if !maps.Equal(r.Labels, labels) {
		return fmt.Errorf("the labels are %v, want %v", r.Labels, labels)
	}
	for _, part := range []string{"{{ $labels.subject }}", "{{ $value | humanizeDuration }}", "{{ $labels.namespace }}/{{ $labels.cluster }}", "{{ $labels.datname }}"} {
		if !strings.Contains(r.Annotations["summary"], part) {
			return fmt.Errorf("the summary lacks %s", part)
		}
	}
	return nil
}

func readEventOutboxFile(t *testing.T, parts ...string) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(append([]string{obsRepo}, parts...)...))
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func TestEventOutboxRules(t *testing.T) {
	if err := checkEventOutboxRules(readEventOutboxFile(t, obsObjectives, eventOutboxRules)); err != nil {
		t.Fatal(err)
	}
}

func TestEventOutboxRulesCheckFails(t *testing.T) {
	good := string(readEventOutboxFile(t, obsObjectives, eventOutboxRules))
	for name, c := range map[string][2]string{
		"the alert waits a day":        {" > 300", " > 86400"},
		"the alert names no subject":   {"The event {{ $labels.subject }}", "An event"},
		"the alert gives no age":       {"{{ $value | humanizeDuration }}", "long"},
		"the alert is only a warning":  {`"severity": "critical"`, `"severity": "warning"`},
		"the alert names no database":  {`"entity_name": "{{ $labels.cluster }}"`, `"entity_name": "database"`},
		"a new subject restarts it":    {`"expr":`, `"for": "5m", "expr":`},
		"a series that nobody reports": {"cnpg_outbox_oldest_unsent_age_seconds", "outbox_age_seconds"},
	} {
		t.Run(name, func(t *testing.T) {
			bad := strings.Replace(good, c[0], c[1], 1)
			if bad == good {
				t.Fatal("the case changes nothing")
			}
			if checkEventOutboxRules([]byte(bad)) == nil {
				t.Fatal("accepted")
			}
		})
	}
}

// TestEventOutboxQueries: the database of the services lies in the bundled
// Cluster of the one chart or in the shared one of the other, and both report
// the series of the alert by the same query.
func TestEventOutboxQueries(t *testing.T) {
	file := []string{"chart", "files", "event-outbox-queries.yaml"}
	postgres := readEventOutboxFile(t, append([]string{"platform", "postgres"}, file...)...)
	catalyst := readEventOutboxFile(t, append([]string{"products", "catalyst"}, file...)...)
	if !bytes.Equal(postgres, catalyst) {
		t.Error("the two charts hold different queries")
	}
	for _, part := range []string{"\noutbox_oldest_unsent:\n", "\n  primary: true\n", "    - age_seconds:\n        usage: \"GAUGE\"\n", "    - subject:\n        usage: \"LABEL\"\n", "    - datname:\n        usage: \"LABEL\"\n"} {
		if !bytes.Contains(postgres, []byte(part)) {
			t.Errorf("the query lacks %q", part)
		}
	}
}
