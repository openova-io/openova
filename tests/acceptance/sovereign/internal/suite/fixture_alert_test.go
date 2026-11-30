package suite

import (
	"encoding/json"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"
)

var (
	alertT0  = time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC)
	alertPub = time.Date(2026, 11, 30, 10, 0, 9, 0, time.UTC)
)

const alertSource = "alert-relay/t1.omani.works/region-a"

func syntheticEvent(t *testing.T, d AlertData) []byte {
	t.Helper()
	b, err := SyntheticAlertEvent(d, "e1", alertSource, alertPub)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// mutate decodes an event, applies change to the envelope and its data, and encodes it again.
func mutate(t *testing.T, msg []byte, change func(env, data map[string]any)) []byte {
	t.Helper()
	var env map[string]any
	if err := json.Unmarshal(msg, &env); err != nil {
		t.Fatal(err)
	}
	data, _ := env["data"].(map[string]any)
	change(env, data)
	b, err := json.Marshal(env)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestFixtureAlertFieldsAreTheRequiredFieldsOfTheContract(t *testing.T) {
	raw, err := os.ReadFile("../../../../../docs/contracts/C3-alert-changed-v1.schema.json")
	if err != nil {
		t.Fatalf("the payload schema of contract C3 cannot be read: %v", err)
	}
	var schema struct {
		Required []string `json:"required"`
	}
	if err := json.Unmarshal(raw, &schema); err != nil {
		t.Fatal(err)
	}
	if len(schema.Required) != 12 || !reflect.DeepEqual(AlertFields, schema.Required) {
		t.Errorf("AlertFields = %v\nthe schema requires %v", AlertFields, schema.Required)
	}
}

func TestFixtureAlertSyntheticEventPassesTheCheck(t *testing.T) {
	platform := SyntheticAlert("GateRoundTrip", "region-a", "firing", alertT0)
	org := SyntheticAlert("GateRoundTrip", "region-b", "resolved", alertT0)
	org.Organization, org.Labels["organization"] = "gate-acme", "gate-acme"
	for _, c := range []struct {
		data    AlertData
		subject string
	}{{platform, ""}, {org, "gate-acme"}} {
		ev, err := CheckAlertEvent(syntheticEvent(t, c.data))
		if err != nil {
			t.Fatalf("the synthetic event of %s fails the check: %v", c.data.State, err)
		}
		if ev.ID != "e1" || ev.Source != alertSource || ev.Subject != c.subject || !ev.Time.Equal(alertPub) {
			t.Errorf("envelope = id %q, source %q, subject %q, time %v; want e1, %s, %q, %v",
				ev.ID, ev.Source, ev.Subject, ev.Time, alertSource, c.subject, alertPub)
		}
		if !reflect.DeepEqual(ev.Data, c.data) {
			t.Errorf("data = %+v\nwant %+v", ev.Data, c.data)
		}
	}
	want := AlertData{AlertID: "synthetic-GateRoundTrip", Cluster: "region-a", Name: "GateRoundTrip", State: "firing",
		Severity: "warning", StartsAt: "2026-11-30T10:00:00Z", Summary: "Synthetic alert GateRoundTrip of the acceptance suite",
		Labels: map[string]string{"alertname": "GateRoundTrip", "cluster": "region-a", "severity": "warning", "synthetic": "true"}}
	if !reflect.DeepEqual(platform, want) {
		t.Errorf("SyntheticAlert = %+v\nwant %+v", platform, want)
	}
	var env map[string]any
	if err := json.Unmarshal(syntheticEvent(t, platform), &env); err != nil {
		t.Fatal(err)
	}
	if _, ok := env["subject"]; ok {
		t.Errorf("the synthetic platform alert has the attribute subject %v; it must be absent", env["subject"])
	}
}

func TestFixtureAlertFailsForEachMissingField(t *testing.T) {
	good := syntheticEvent(t, SyntheticAlert("GateRoundTrip", "region-a", "firing", alertT0))
	if len(AlertFields) != 12 {
		t.Fatalf("AlertFields holds %d fields, want 12", len(AlertFields))
	}
	for _, f := range AlertFields {
		msg := mutate(t, good, func(_, data map[string]any) { delete(data, f) })
		if _, err := CheckAlertEvent(msg); err == nil || err.Error() != "data has no field "+f {
			t.Errorf("without the field %s: CheckAlertEvent = %v, want the error \"data has no field %s\"", f, err, f)
		}
	}
}

func TestFixtureAlertFailsForAWrongEnvelopeOrValue(t *testing.T) {
	good := syntheticEvent(t, SyntheticAlert("GateRoundTrip", "region-a", "firing", alertT0))
	for _, c := range []struct {
		name   string
		change func(env, data map[string]any)
		want   string
	}{
		{"specversion 0.3", func(e, _ map[string]any) { e["specversion"] = "0.3" }, "specversion"},
		{"no id", func(e, _ map[string]any) { delete(e, "id") }, "id is missing"},
		{"another type", func(e, _ map[string]any) { e["type"] = "io.openova.catalyst.audit.recorded.v1" }, "type"},
		{"no source", func(e, _ map[string]any) { delete(e, "source") }, "source is missing"},
		{"text data", func(e, _ map[string]any) { e["datacontenttype"] = "text/plain" }, "datacontenttype"},
		{"time not RFC 3339", func(e, _ map[string]any) { e["time"] = "yesterday" }, "time"},
		{"no data", func(e, _ map[string]any) { delete(e, "data") }, "data is missing"},
		{"alertId a number", func(_, d map[string]any) { d["alertId"] = 7 }, "data.alertId is not a string"},
		{"labels of numbers", func(_, d map[string]any) { d["labels"] = map[string]any{"a": 1} }, "data.labels"},
		{"labels null", func(_, d map[string]any) { d["labels"] = nil }, "data.labels"},
		{"empty alertId", func(_, d map[string]any) { d["alertId"] = "" }, "data.alertId is empty"},
		{"empty cluster", func(_, d map[string]any) { d["cluster"] = "" }, "data.cluster is empty"},
		{"empty name", func(_, d map[string]any) { d["name"] = "" }, "data.name is empty"},
		{"state pending", func(_, d map[string]any) { d["state"] = "pending" }, "data.state"},
		{"startsAt not RFC 3339", func(_, d map[string]any) { d["startsAt"] = "today" }, "data.startsAt"},
		{"organization not a slug", func(e, d map[string]any) { d["organization"], e["subject"] = "Acme Corp", "Acme Corp" }, "not an Organization slug"},
		{"subject of another Organization", func(e, d map[string]any) { d["organization"], e["subject"] = "acme", "other" }, "differs"},
		{"organization without subject", func(_, d map[string]any) { d["organization"] = "acme" }, "subject is absent"},
	} {
		_, err := CheckAlertEvent(mutate(t, good, c.change))
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: CheckAlertEvent = %v, want an error naming %q", c.name, err, c.want)
		}
	}
	if _, err := CheckAlertEvent([]byte("not json")); err == nil {
		t.Error("a message that is not JSON passes the check")
	}
}
