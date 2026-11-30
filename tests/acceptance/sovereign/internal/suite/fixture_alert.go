package suite

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"time"
)

// The synthetic alert event (FND-204, ADR-0035 O7). An alert of a region leaves the metric
// store's Alertmanager through the alert relay (core/services/alert-relay) as one CloudEvent on
// the subject catalyst.alert.changed.v1 of contract C3. A consumer of that subject is checked
// with SyntheticAlertEvent until real alerts arrive, and a check that receives an event from the
// bus judges it with CheckAlertEvent.
//
// The envelope: specversion "1.0", a non-empty id, type "io.openova.catalyst.alert.changed.v1",
// a non-empty source (the relay writes alert-relay/<sovereign-fqdn>/<region-id>), subject the
// Organization's slug or absent for a platform alert, time in RFC 3339 and datacontenttype
// "application/json". The data holds the twelve fields of
// docs/contracts/C3-alert-changed-v1.schema.json, every one present, each a string except
// labels, an object of strings; state is firing or resolved and startsAt is RFC 3339.

// AlertSubject is the bus subject of the alert events.
const AlertSubject = "catalyst.alert.changed.v1"

// AlertEventType is the CloudEvents type of an alert event.
const AlertEventType = "io.openova." + AlertSubject

// AlertFields are the twelve fields of the data of an alert event, in the order of the schema.
var AlertFields = []string{"alertId", "organization", "cluster", "namespace", "entityKind", "entityName",
	"name", "state", "severity", "startsAt", "summary", "labels"}

// AlertData is the data of an alert event.
type AlertData struct {
	AlertID      string            `json:"alertId"`
	Organization string            `json:"organization"`
	Cluster      string            `json:"cluster"`
	Namespace    string            `json:"namespace"`
	EntityKind   string            `json:"entityKind"`
	EntityName   string            `json:"entityName"`
	Name         string            `json:"name"`
	State        string            `json:"state"`
	Severity     string            `json:"severity"`
	StartsAt     string            `json:"startsAt"`
	Summary      string            `json:"summary"`
	Labels       map[string]string `json:"labels"`
}

// AlertEvent is a checked alert event.
type AlertEvent struct {
	ID, Source, Subject string
	Time                time.Time
	Data                AlertData
}

// alertEnvelope is the envelope as it is written and read.
type alertEnvelope struct {
	SpecVersion     string          `json:"specversion"`
	ID              string          `json:"id"`
	Type            string          `json:"type"`
	Source          string          `json:"source"`
	Subject         *string         `json:"subject,omitempty"`
	Time            string          `json:"time"`
	DataContentType string          `json:"datacontenttype"`
	Data            json.RawMessage `json:"data"`
}

// alertSlugRE is the form of an Organization slug, as the consumer of the subject reads it.
var alertSlugRE = regexp.MustCompile(`^[a-z][a-z0-9-]{2,31}$`)

// SyntheticAlert returns the data of a synthetic platform alert named name, in state (firing or
// resolved), about cluster, that started at startsAt. Its alertId is "synthetic-" and the name,
// so the firing and the resolved event of one name share it, and it carries the label
// synthetic="true" beside the labels the rule of a real alert would set.
func SyntheticAlert(name, cluster, state string, startsAt time.Time) AlertData {
	return AlertData{
		AlertID: "synthetic-" + name, Cluster: cluster, Name: name, State: state, Severity: "warning",
		StartsAt: startsAt.UTC().Format(time.RFC3339Nano), Summary: "Synthetic alert " + name + " of the acceptance suite",
		Labels: map[string]string{"alertname": name, "cluster": cluster, "severity": "warning", "synthetic": "true"},
	}
}

// SyntheticAlertEvent returns data as one alert event in structured JSON mode, with id and
// source, published at at. The subject is the data's organization, absent when it is empty.
func SyntheticAlertEvent(data AlertData, id, source string, at time.Time) ([]byte, error) {
	raw, err := json.Marshal(data)
	if err != nil {
		return nil, err
	}
	env := alertEnvelope{SpecVersion: "1.0", ID: id, Type: AlertEventType, Source: source,
		Time: at.UTC().Format(time.RFC3339Nano), DataContentType: "application/json", Data: raw}
	if data.Organization != "" {
		org := data.Organization
		env.Subject = &org
	}
	return json.Marshal(env)
}

// CheckAlertEvent judges one received message against the envelope and the field list. The
// error names the first attribute or field that is missing or wrong.
func CheckAlertEvent(msg []byte) (AlertEvent, error) {
	var env alertEnvelope
	if err := json.Unmarshal(msg, &env); err != nil {
		return AlertEvent{}, fmt.Errorf("the alert event is not a JSON object of the envelope: %v", err)
	}
	switch {
	case env.SpecVersion != "1.0":
		return AlertEvent{}, fmt.Errorf("specversion %q, want 1.0", env.SpecVersion)
	case env.ID == "":
		return AlertEvent{}, errors.New("id is missing or empty")
	case env.Type != AlertEventType:
		return AlertEvent{}, fmt.Errorf("type %q, want %s", env.Type, AlertEventType)
	case env.Source == "":
		return AlertEvent{}, errors.New("source is missing or empty")
	case env.DataContentType != "application/json":
		return AlertEvent{}, fmt.Errorf("datacontenttype %q, want application/json", env.DataContentType)
	}
	at, err := time.Parse(time.RFC3339Nano, env.Time)
	if err != nil {
		return AlertEvent{}, fmt.Errorf("time %q is not RFC 3339", env.Time)
	}
	raw := bytes.TrimSpace(env.Data)
	var fields map[string]json.RawMessage
	if len(raw) == 0 || raw[0] != '{' || json.Unmarshal(raw, &fields) != nil {
		return AlertEvent{}, errors.New("data is missing or not a JSON object")
	}
	for _, f := range AlertFields {
		v, ok := fields[f]
		if !ok {
			return AlertEvent{}, fmt.Errorf("data has no field %s", f)
		}
		var s string
		var m map[string]string
		if f == "labels" && (json.Unmarshal(v, &m) != nil || m == nil) {
			return AlertEvent{}, errors.New("data.labels is not an object of strings")
		}
		if f != "labels" && json.Unmarshal(v, &s) != nil {
			return AlertEvent{}, fmt.Errorf("data.%s is not a string", f)
		}
	}
	var d AlertData
	if err := json.Unmarshal(raw, &d); err != nil {
		return AlertEvent{}, fmt.Errorf("data: %v", err)
	}
	subject := ""
	if env.Subject != nil {
		subject = *env.Subject
	}
	switch {
	case d.AlertID == "":
		return AlertEvent{}, errors.New("data.alertId is empty")
	case d.Cluster == "":
		return AlertEvent{}, errors.New("data.cluster is empty")
	case d.Name == "":
		return AlertEvent{}, errors.New("data.name is empty")
	case d.State != "firing" && d.State != "resolved":
		return AlertEvent{}, fmt.Errorf("data.state %q, want firing or resolved", d.State)
	case d.Organization != "" && !alertSlugRE.MatchString(d.Organization):
		return AlertEvent{}, fmt.Errorf("data.organization %q is not an Organization slug", d.Organization)
	case env.Subject != nil && subject != d.Organization:
		return AlertEvent{}, fmt.Errorf("subject %q differs from data.organization %q", subject, d.Organization)
	case d.Organization != "" && env.Subject == nil:
		return AlertEvent{}, fmt.Errorf("subject is absent although data.organization is %q", d.Organization)
	}
	if _, err := time.Parse(time.RFC3339Nano, d.StartsAt); err != nil {
		return AlertEvent{}, fmt.Errorf("data.startsAt %q is not RFC 3339", d.StartsAt)
	}
	return AlertEvent{ID: env.ID, Source: env.Source, Subject: subject, Time: at.UTC(), Data: d}, nil
}
