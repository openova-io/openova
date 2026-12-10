package handlers

// CTL-207: the tenant.app_*_requested event is a day-2 change's durable
// carrier (provisioning retries it while catalyst-api is unavailable). A
// failure to publish it is an error returned to the caller, never a Debug line
// under a "queued" answer: nothing is queued, the HTTP fast path is not taken,
// and the caller is answered 503 with Retry-After.

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/openova-io/openova/core/services/shared/events"
)

type failingProducer struct{}

func (failingProducer) Publish(context.Context, string, *events.Event) error {
	return errors.New("nats: no responders available for request")
}
func (failingProducer) Close() {}

func TestQueueDayTwo_ThePublishFailureIsReturnedAndNothingIsQueued(t *testing.T) {
	var calls atomic.Int32
	prov := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusAccepted)
	}))
	t.Cleanup(prov.Close)
	payload := map[string]any{"tenant_id": "org-a", "app_slug": "wordpress", "idempotency_key": "k"}

	for _, c := range []struct {
		name     string
		producer events.BrokerPublisher
		wantErr  bool
		calls    int32
		events   int
	}{
		{"the bus refuses the event", failingProducer{}, true, 0, 0},
		{"the bus takes the event", &recordingProducer{}, false, 1, 1},
	} {
		calls.Store(0)
		h := &Handler{Producer: c.producer, ProvisioningURL: prov.URL}
		installEvent := func() (*events.Event, error) {
			return events.NewEvent("tenant.app_install_requested", "tenant-service", "org-a", payload)
		}
		err := h.queueDayTwo(context.Background(), installEvent, "/provisioning/apps/install", "Bearer t", "org-a", payload)
		if (err != nil) != c.wantErr {
			t.Errorf("%s: queueDayTwo returned %v, want an error: %v", c.name, err, c.wantErr)
		}
		if err != nil && !strings.Contains(err.Error(), "no responders") {
			t.Errorf("%s: the error %q does not carry the bus's own words", c.name, err)
		}
		if got := calls.Load(); got != c.calls {
			t.Errorf("%s: %d calls to provisioning, want %d", c.name, got, c.calls)
		}
		if rec, ok := c.producer.(*recordingProducer); ok && len(rec.published) != c.events {
			t.Errorf("%s: %d events published, want %d", c.name, len(rec.published), c.events)
		}
	}
}

func TestNotQueued_Answers503WithRetryAfter(t *testing.T) {
	rec := httptest.NewRecorder()
	notQueued(rec)
	if rec.Code != http.StatusServiceUnavailable || rec.Header().Get("Retry-After") == "" || !strings.Contains(rec.Body.String(), "not queued") {
		t.Fatalf("answered %d, Retry-After %q, %s; want 503 with Retry-After and 'not queued'", rec.Code, rec.Header().Get("Retry-After"), rec.Body.String())
	}
}
