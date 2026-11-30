// Package relay turns the webhook notifications of the metric store's Alertmanager into alert
// events on the bus (ADR-0035 O6 to O8).
//
// The Alertmanager of a region sends every state change of an alert to the webhook of this
// relay, with send_resolved on and grouped by every label, so a notification normally carries
// one alert. For each alert of a notification the relay publishes one CloudEvent 1.0 in
// structured JSON mode on the subject catalyst.alert.changed.v1 (contract C3,
// docs/contracts/C3-event-subjects.yaml). Its attributes are specversion "1.0", an id unique for
// each event, type "io.openova.catalyst.alert.changed.v1", source
// "alert-relay/<sovereign-fqdn>/<region-id>", subject the Organization's slug (absent for a
// platform alert), time when it is published (RFC 3339, UTC) and datacontenttype
// "application/json". The data holds the twelve fields of
// docs/contracts/C3-alert-changed-v1.schema.json, taken from the alert:
//
//	alertId       the alert's fingerprint, the same when it fires and when it is resolved
//	organization  the label organization; the empty string for a platform alert
//	cluster       the label cluster, or the region of the relay when the rule sets none
//	namespace     the label namespace
//	entityKind    the label entity_kind
//	entityName    the label entity_name
//	name          the label alertname
//	state         the alert's status: firing or resolved
//	severity      the label severity
//	startsAt      the alert's startsAt, RFC 3339
//	summary       the annotation summary
//	labels        every label of the alert
//
// An absent label or annotation gives the empty string. The handler answers 200 only after the
// bus has acknowledged every event of the notification. When one publish fails it answers 503,
// and the Alertmanager sends the notification again: delivery is at least once. A notification
// that can never be published (not JSON, no alert, an alert without fingerprint, alertname,
// startsAt or a status of firing or resolved) gets 400, and none of its alerts is published.
package relay

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"time"
)

// Subject is the bus subject of the alert events.
const Subject = "catalyst.alert.changed.v1"

// EventType is the CloudEvents type of an alert event: "io.openova." and the subject.
const EventType = "io.openova." + Subject

// WebhookPath is the path of the webhook that the Alertmanager posts its notifications to.
const WebhookPath = "/webhook"

// maxBody is the largest notification body read, in bytes.
const maxBody = 4 << 20

// Alert states.
const (
	StateFiring   = "firing"
	StateResolved = "resolved"
)

// Notification is the body of a webhook notification of the Alertmanager (version 4). Only
// the alerts are read.
type Notification struct {
	Version string  `json:"version"`
	Status  string  `json:"status"`
	Alerts  []Alert `json:"alerts"`
}

// Alert is one alert of a notification.
type Alert struct {
	Status      string            `json:"status"`
	Labels      map[string]string `json:"labels"`
	Annotations map[string]string `json:"annotations"`
	StartsAt    time.Time         `json:"startsAt"`
	Fingerprint string            `json:"fingerprint"`
}

// Data is the data of an alert event: the twelve fields of the contract, none omitted.
type Data struct {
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

// envelope is a CloudEvent 1.0 in structured JSON mode.
type envelope struct {
	SpecVersion     string `json:"specversion"`
	ID              string `json:"id"`
	Type            string `json:"type"`
	Source          string `json:"source"`
	Subject         string `json:"subject,omitempty"`
	Time            string `json:"time"`
	DataContentType string `json:"datacontenttype"`
	Data            Data   `json:"data"`
}

// Event is one encoded alert event and its id, which is also its JetStream message id.
type Event struct {
	ID   string
	Body []byte
}

// Bus publishes one message on a JetStream subject with a message id. It returns nil only after
// the stream has acknowledged the message.
type Bus interface {
	Publish(ctx context.Context, subject, msgID string, body []byte) error
}

// ErrInvalid is wrapped by every error about a notification that can never be published.
var ErrInvalid = errors.New("relay: invalid notification")

// Relay publishes the alerts of a notification.
type Relay struct {
	Bus            Bus
	Source         string        // alert-relay/<sovereign-fqdn>/<region-id>
	Region         string        // the cluster of an alert whose rule sets no label cluster
	PublishTimeout time.Duration // the longest wait for the acknowledgement of one event
	Now            func() time.Time
	NewID          func() (string, error)
}

// Events encodes one event per alert of the notification. It returns an error wrapping
// ErrInvalid, and no event, when one alert lacks what an event needs.
func (r *Relay) Events(n Notification) ([]Event, error) {
	if len(n.Alerts) == 0 {
		return nil, fmt.Errorf("%w: the notification holds no alert", ErrInvalid)
	}
	now := time.Now
	if r.Now != nil {
		now = r.Now
	}
	newID := NewUUID
	if r.NewID != nil {
		newID = r.NewID
	}
	out := make([]Event, 0, len(n.Alerts))
	for i, a := range n.Alerts {
		switch {
		case a.Fingerprint == "":
			return nil, fmt.Errorf("%w: alert %d has no fingerprint", ErrInvalid, i)
		case a.Labels["alertname"] == "":
			return nil, fmt.Errorf("%w: alert %d has no label alertname", ErrInvalid, i)
		case a.Status != StateFiring && a.Status != StateResolved:
			return nil, fmt.Errorf("%w: alert %d has status %q, want firing or resolved", ErrInvalid, i, a.Status)
		case a.StartsAt.IsZero():
			return nil, fmt.Errorf("%w: alert %d has no startsAt", ErrInvalid, i)
		}
		id, err := newID()
		if err != nil {
			return nil, fmt.Errorf("relay: event id: %w", err)
		}
		d := r.data(a)
		body, err := json.Marshal(envelope{
			SpecVersion: "1.0", ID: id, Type: EventType, Source: r.Source, Subject: d.Organization,
			Time: now().UTC().Format(time.RFC3339Nano), DataContentType: "application/json", Data: d,
		})
		if err != nil {
			return nil, fmt.Errorf("relay: encode alert %d: %w", i, err)
		}
		out = append(out, Event{ID: id, Body: body})
	}
	return out, nil
}

// data maps one alert to the twelve fields.
func (r *Relay) data(a Alert) Data {
	labels := make(map[string]string, len(a.Labels))
	for k, v := range a.Labels {
		labels[k] = v
	}
	cluster := labels["cluster"]
	if cluster == "" {
		cluster = r.Region
	}
	return Data{
		AlertID:      a.Fingerprint,
		Organization: labels["organization"],
		Cluster:      cluster,
		Namespace:    labels["namespace"],
		EntityKind:   labels["entity_kind"],
		EntityName:   labels["entity_name"],
		Name:         labels["alertname"],
		State:        a.Status,
		Severity:     labels["severity"],
		StartsAt:     a.StartsAt.UTC().Format(time.RFC3339Nano),
		Summary:      a.Annotations["summary"],
		Labels:       labels,
	}
}

// Publish publishes the events in order and stops at the first one the bus does not
// acknowledge within PublishTimeout. It returns how many were acknowledged.
func (r *Relay) Publish(ctx context.Context, events []Event) (int, error) {
	for i, ev := range events {
		pubCtx, cancel := context.WithTimeout(ctx, r.PublishTimeout)
		err := r.Bus.Publish(pubCtx, Subject, ev.ID, ev.Body)
		cancel()
		if err != nil {
			return i, fmt.Errorf("relay: publish event %s: %w", ev.ID, err)
		}
	}
	return len(events), nil
}

// ServeHTTP is the webhook: POST a notification, 200 when every alert of it is on the bus.
func (r *Relay) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	if req.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "use POST", http.StatusMethodNotAllowed)
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, req.Body, maxBody))
	if err != nil {
		slog.Error("the notification cannot be read", "error", err)
		http.Error(w, "the notification cannot be read", http.StatusBadRequest)
		return
	}
	var n Notification
	if err := json.Unmarshal(body, &n); err != nil {
		slog.Error("the notification is not JSON and is refused", "error", err)
		http.Error(w, "the notification is not JSON", http.StatusBadRequest)
		return
	}
	events, err := r.Events(n)
	if err != nil {
		slog.Error("the notification is refused, none of its alerts is published", "error", err)
		code := http.StatusInternalServerError
		if errors.Is(err, ErrInvalid) {
			code = http.StatusBadRequest
		}
		http.Error(w, err.Error(), code)
		return
	}
	done, err := r.Publish(req.Context(), events)
	if err != nil {
		slog.Error("not every alert of the notification is on the bus; the Alertmanager sends it again",
			"published", done, "alerts", len(events), "error", err)
		http.Error(w, "the bus did not acknowledge every event", http.StatusServiceUnavailable)
		return
	}
	slog.Info("alerts published", "events", done)
	w.Header().Set("Content-Type", "application/json")
	_, _ = fmt.Fprintf(w, "{\"published\":%d}\n", done)
}

// NewMux serves the webhook at WebhookPath, /healthz (the process answers) and /readyz (ready
// reports the bus connected).
func NewMux(r *Relay, ready func() bool) http.Handler {
	mux := http.NewServeMux()
	mux.Handle(WebhookPath, r)
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "ok\n")
	})
	mux.HandleFunc("/readyz", func(w http.ResponseWriter, _ *http.Request) {
		if !ready() {
			http.Error(w, "the bus is not connected", http.StatusServiceUnavailable)
			return
		}
		_, _ = io.WriteString(w, "ready\n")
	})
	return mux
}

// NewUUID returns a random UUID of version 4.
func NewUUID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16]), nil
}
