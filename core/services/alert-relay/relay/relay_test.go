package relay

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"regexp"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"
)

// schemaPath is the payload schema of the subject in contract C3, from this package's folder.
const schemaPath = "../../../../docs/contracts/C3-alert-changed-v1.schema.json"

var (
	t0  = time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC)
	pub = time.Date(2026, 11, 30, 10, 0, 7, 0, time.UTC)
)

// fakeBus records every publish. The publish numbered failAt (from 1) fails; with block set
// every publish waits until its context ends.
type fakeBus struct {
	mu     sync.Mutex
	failAt int
	block  bool
	calls  int
	acked  []published
}

type published struct {
	subject, msgID string
	body           []byte
}

func (b *fakeBus) Publish(ctx context.Context, subject, msgID string, body []byte) error {
	b.mu.Lock()
	b.calls++
	n := b.calls
	b.mu.Unlock()
	if b.block {
		<-ctx.Done()
		return ctx.Err()
	}
	if n == b.failAt {
		return errors.New("no responders available for request")
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.acked = append(b.acked, published{subject, msgID, append([]byte(nil), body...)})
	return nil
}

func newRelay(bus Bus) *Relay {
	n := 0
	return &Relay{
		Bus: bus, Source: "alert-relay/t1.omani.works/region-a", Region: "region-a",
		PublishTimeout: time.Second, Now: func() time.Time { return pub },
		NewID: func() (string, error) { n++; return "event-" + string(rune('0'+n)), nil },
	}
}

func orgAlert() Alert {
	return Alert{
		Status: StateFiring, Fingerprint: "6a1b2c3d4e5f6789", StartsAt: t0,
		Labels: map[string]string{"alertname": "AppDown", "organization": "acme", "cluster": "region-b",
			"namespace": "acme", "entity_kind": "Deployment", "entity_name": "wordpress", "severity": "critical", "team": "web"},
		Annotations: map[string]string{"summary": "WordPress of acme answers no request", "description": "long text"},
	}
}

func platformAlert(fp string) Alert {
	return Alert{Status: StateResolved, Fingerprint: fp, StartsAt: t0.Add(-time.Hour),
		Labels: map[string]string{"alertname": "IngesterRingUnhealthy"}}
}

func decode(t *testing.T, body []byte) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(body, &m); err != nil {
		t.Fatalf("the event is not a JSON object: %v: %s", err, body)
	}
	return m
}

func TestEventsMapsTheTwelveFieldsOfAnOrganizationAlert(t *testing.T) {
	evs, err := newRelay(&fakeBus{}).Events(Notification{Version: "4", Status: "firing", Alerts: []Alert{orgAlert()}})
	if err != nil || len(evs) != 1 {
		t.Fatalf("Events = %d events, %v; want 1 event", len(evs), err)
	}
	m := decode(t, evs[0].Body)
	wantEnv := map[string]any{"specversion": "1.0", "id": "event-1", "type": "io.openova.catalyst.alert.changed.v1",
		"source": "alert-relay/t1.omani.works/region-a", "subject": "acme", "time": "2026-11-30T10:00:07Z",
		"datacontenttype": "application/json"}
	for k, want := range wantEnv {
		if m[k] != want {
			t.Errorf("attribute %s = %v, want %v", k, m[k], want)
		}
	}
	if evs[0].ID != "event-1" {
		t.Errorf("the message id is %q, want the event id event-1", evs[0].ID)
	}
	data, _ := m["data"].(map[string]any)
	wantData := map[string]any{"alertId": "6a1b2c3d4e5f6789", "organization": "acme", "cluster": "region-b",
		"namespace": "acme", "entityKind": "Deployment", "entityName": "wordpress", "name": "AppDown",
		"state": "firing", "severity": "critical", "startsAt": "2026-11-30T10:00:00Z",
		"summary": "WordPress of acme answers no request"}
	for k, want := range wantData {
		if data[k] != want {
			t.Errorf("data.%s = %v, want %v", k, data[k], want)
		}
	}
	wantLabels := map[string]any{"alertname": "AppDown", "organization": "acme", "cluster": "region-b",
		"namespace": "acme", "entity_kind": "Deployment", "entity_name": "wordpress", "severity": "critical", "team": "web"}
	if !reflect.DeepEqual(data["labels"], wantLabels) {
		t.Errorf("data.labels = %v, want every label of the alert %v", data["labels"], wantLabels)
	}
}

func TestEventsOfAPlatformAlertTakeTheRegionAndHaveNoSubject(t *testing.T) {
	evs, err := newRelay(&fakeBus{}).Events(Notification{Alerts: []Alert{platformAlert("ff00")}})
	if err != nil || len(evs) != 1 {
		t.Fatalf("Events = %d events, %v; want 1 event", len(evs), err)
	}
	m := decode(t, evs[0].Body)
	if _, ok := m["subject"]; ok {
		t.Errorf("a platform alert has the attribute subject %v; it must be absent", m["subject"])
	}
	data, _ := m["data"].(map[string]any)
	want := map[string]any{"alertId": "ff00", "organization": "", "cluster": "region-a", "namespace": "",
		"entityKind": "", "entityName": "", "name": "IngesterRingUnhealthy", "state": "resolved", "severity": "",
		"startsAt": "2026-11-30T09:00:00Z", "summary": "", "labels": map[string]any{"alertname": "IngesterRingUnhealthy"}}
	if !reflect.DeepEqual(data, want) {
		t.Errorf("data = %v\nwant %v", data, want)
	}
}

func TestEventsDataHoldsExactlyTheFieldsTheContractRequires(t *testing.T) {
	raw, err := os.ReadFile(schemaPath)
	if err != nil {
		t.Fatalf("the payload schema of contract C3 cannot be read: %v", err)
	}
	var schema struct {
		Required []string `json:"required"`
	}
	if err := json.Unmarshal(raw, &schema); err != nil || len(schema.Required) != 12 {
		t.Fatalf("the schema %s has %d required fields (%v), want 12", schemaPath, len(schema.Required), err)
	}
	for _, a := range []Alert{orgAlert(), platformAlert("ab")} {
		evs, err := newRelay(&fakeBus{}).Events(Notification{Alerts: []Alert{a}})
		if err != nil {
			t.Fatal(err)
		}
		data, _ := decode(t, evs[0].Body)["data"].(map[string]any)
		var got []string
		for k := range data {
			got = append(got, k)
		}
		sort.Strings(got)
		want := append([]string(nil), schema.Required...)
		sort.Strings(want)
		if !reflect.DeepEqual(got, want) {
			t.Errorf("the data of alert %s holds %v, want the required fields %v", a.Fingerprint, got, want)
		}
	}
}

func TestEventsRefuseANotificationThatCanNeverBePublished(t *testing.T) {
	noName := orgAlert()
	delete(noName.Labels, "alertname")
	noFP, badState, noStart := orgAlert(), orgAlert(), orgAlert()
	noFP.Fingerprint, badState.Status, noStart.StartsAt = "", "suppressed", time.Time{}
	for name, alerts := range map[string][]Alert{
		"no alert":                     nil,
		"no fingerprint":               {noFP},
		"no alertname":                 {noName},
		"status suppressed":            {badState},
		"no startsAt":                  {noStart},
		"a good alert and a wrong one": {orgAlert(), noFP},
	} {
		evs, err := newRelay(&fakeBus{}).Events(Notification{Alerts: alerts})
		if !errors.Is(err, ErrInvalid) || evs != nil {
			t.Errorf("%s: Events = %d events, %v; want no event and ErrInvalid", name, len(evs), err)
		}
	}
}

func post(t *testing.T, r *Relay, body string) *httptest.ResponseRecorder {
	t.Helper()
	w := httptest.NewRecorder()
	NewMux(r, func() bool { return true }).ServeHTTP(w, httptest.NewRequest(http.MethodPost, WebhookPath, strings.NewReader(body)))
	return w
}

func notification(t *testing.T, alerts ...Alert) string {
	t.Helper()
	b, err := json.Marshal(Notification{Version: "4", Status: "firing", Alerts: alerts})
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestWebhookAnswers200OnlyAfterEveryEventIsAcknowledged(t *testing.T) {
	bus := &fakeBus{}
	w := post(t, newRelay(bus), notification(t, orgAlert(), platformAlert("ff00")))
	if w.Code != http.StatusOK || strings.TrimSpace(w.Body.String()) != `{"published":2}` {
		t.Fatalf("POST = %d %q, want 200 {\"published\":2}", w.Code, w.Body.String())
	}
	if len(bus.acked) != 2 {
		t.Fatalf("the bus acknowledged %d events, want 2", len(bus.acked))
	}
	for i, want := range []struct{ id, alertID string }{{"event-1", "6a1b2c3d4e5f6789"}, {"event-2", "ff00"}} {
		p := bus.acked[i]
		data, _ := decode(t, p.body)["data"].(map[string]any)
		if p.subject != "catalyst.alert.changed.v1" || p.msgID != want.id || data["alertId"] != want.alertID {
			t.Errorf("publish %d = subject %q, message id %q, alertId %v; want catalyst.alert.changed.v1, %s, %s",
				i+1, p.subject, p.msgID, data["alertId"], want.id, want.alertID)
		}
	}
}

func TestWebhookAnswers503WhenTheBusDoesNotAcknowledge(t *testing.T) {
	for _, c := range []struct {
		name         string
		bus          *fakeBus
		calls, acked int
	}{
		{"the first publish fails", &fakeBus{failAt: 1}, 1, 0},
		{"the second publish fails", &fakeBus{failAt: 2}, 2, 1},
		{"no acknowledgement within the time-out", &fakeBus{block: true}, 1, 0},
	} {
		r := newRelay(c.bus)
		r.PublishTimeout = 20 * time.Millisecond
		w := post(t, r, notification(t, orgAlert(), platformAlert("ff00")))
		if w.Code != http.StatusServiceUnavailable || c.bus.calls != c.calls || len(c.bus.acked) != c.acked {
			t.Errorf("%s: POST = %d after %d publishes, %d acknowledged; want 503 after %d, %d acknowledged",
				c.name, w.Code, c.bus.calls, len(c.bus.acked), c.calls, c.acked)
		}
	}
}

func TestWebhookRefusesWithoutPublishing(t *testing.T) {
	noFP := orgAlert()
	noFP.Fingerprint = ""
	for _, c := range []struct {
		name, method, body string
		want               int
	}{
		{"not JSON", http.MethodPost, "{not json", http.StatusBadRequest},
		{"no alert", http.MethodPost, `{"version":"4","alerts":[]}`, http.StatusBadRequest},
		{"an alert without fingerprint", http.MethodPost, notification(t, orgAlert(), noFP), http.StatusBadRequest},
		{"GET", http.MethodGet, "", http.StatusMethodNotAllowed},
	} {
		bus := &fakeBus{}
		w := httptest.NewRecorder()
		NewMux(newRelay(bus), func() bool { return true }).ServeHTTP(w, httptest.NewRequest(c.method, WebhookPath, strings.NewReader(c.body)))
		if w.Code != c.want || bus.calls != 0 {
			t.Errorf("%s: answer %d after %d publishes, want %d after none", c.name, w.Code, bus.calls, c.want)
		}
	}
}

func TestMuxHealthAndReadiness(t *testing.T) {
	connected := false
	mux := NewMux(newRelay(&fakeBus{}), func() bool { return connected })
	get := func(path string) int {
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
		return w.Code
	}
	if h, r := get("/healthz"), get("/readyz"); h != http.StatusOK || r != http.StatusServiceUnavailable {
		t.Errorf("bus not connected: /healthz %d, /readyz %d; want 200, 503", h, r)
	}
	connected = true
	if r := get("/readyz"); r != http.StatusOK {
		t.Errorf("bus connected: /readyz %d, want 200", r)
	}
}

func TestNewUUIDIsAVersion4UUIDAndDiffersEachTime(t *testing.T) {
	re := regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)
	a, errA := NewUUID()
	b, errB := NewUUID()
	if errA != nil || errB != nil || !re.MatchString(a) || !re.MatchString(b) || a == b {
		t.Errorf("NewUUID = %q, %q (%v, %v); want two different version 4 UUIDs", a, b, errA, errB)
	}
}

func TestEventsWithoutInjectedClockAndIDUseRandomIDs(t *testing.T) {
	r := &Relay{Bus: &fakeBus{}, Source: "alert-relay/x/y", Region: "y", PublishTimeout: time.Second}
	evs, err := r.Events(Notification{Alerts: []Alert{orgAlert(), orgAlert()}})
	if err != nil || len(evs) != 2 || evs[0].ID == evs[1].ID {
		t.Fatalf("Events = %d events, %v; want 2 events with different ids", len(evs), err)
	}
	at, err := time.Parse(time.RFC3339Nano, decode(t, evs[0].Body)["time"].(string))
	if err != nil || at.Location() != time.UTC || time.Since(at) > time.Minute {
		t.Errorf("time = %v (%v); want the publish time in UTC", at, err)
	}
}
