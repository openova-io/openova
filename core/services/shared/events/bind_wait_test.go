package events

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/nats-io/nats.go/jetstream"
)

// offlineUntil answers the Stream lookup the way JetStream does while
// CATALYST_ORG has no leader after a node restart: "stream is offline"
// (err_code 10118, the hw307 log of 29 Nov 2026) until the fake clock
// reaches back, then the declared Stream.
type offlineUntil struct {
	jetstream.JetStream
	clock   *time.Duration
	back    time.Duration
	lookups int
}

func (o *offlineUntil) Stream(context.Context, string) (jetstream.Stream, error) {
	o.lookups++
	if *o.clock < o.back {
		return nil, &jetstream.APIError{Code: 500, ErrorCode: 10118, Description: "stream is offline"}
	}
	return boundStream{subjects: []string{"catalyst.>"}}, nil
}

func waitOnFakeClock(clock *time.Duration) BindWait {
	w := DefaultBindWait
	w.Sleep = func(_ context.Context, d time.Duration) error {
		*clock += d
		return nil
	}
	return w
}

func organizationsSubscriber(js jetstream.JetStream) MultiSubscriberConfig {
	return MultiSubscriberConfig{NATS: &NATSConn{js: js}, Group: "tenant-service", EventTypes: []string{"provision.completed"}}
}

// The Stream is away for the first 3 minutes of the Pod. NewMultiSubscriber,
// the only constructor on main, fails at once, so the service exited and was
// restarted. The waiting constructor binds when the Stream is back, on the
// back-off 1 2 4 8 16 30 30 30 30 30 s, and returns no error.
func TestNewMultiSubscriberWaitingOutlastsAStreamAwayThreeMinutes(t *testing.T) {
	var clock time.Duration
	js := &offlineUntil{clock: &clock, back: 3 * time.Minute}
	if _, err := NewMultiSubscriber(organizationsSubscriber(js)); err == nil || !strings.Contains(err.Error(), "stream is offline") {
		t.Fatalf("NewMultiSubscriber with the Stream offline: got %v, want the offline error at once", err)
	}
	js.lookups = 0

	m, err := NewMultiSubscriberWaiting(context.Background(), organizationsSubscriber(js), waitOnFakeClock(&clock))
	if err != nil || m == nil {
		t.Fatalf("NewMultiSubscriberWaiting with the Stream back after 3m: got %v, want a bound subscriber", err)
	}
	if clock != 181*time.Second || js.lookups != 11 {
		t.Fatalf("bound at %s after %d lookups, want 3m1s after 11", clock, js.lookups)
	}
}

// A Stream that never comes back fails the start at the bound, loudly, and
// the error still carries what JetStream answered.
func TestNewMultiSubscriberWaitingFailsAtItsBound(t *testing.T) {
	var clock time.Duration
	js := &offlineUntil{clock: &clock, back: time.Hour}
	_, err := NewMultiSubscriberWaiting(context.Background(), organizationsSubscriber(js), waitOnFakeClock(&clock))
	var api *jetstream.APIError
	if !errors.As(err, &api) || api.ErrorCode != 10118 || !strings.Contains(err.Error(), "not bound after") {
		t.Fatalf("Stream never back: got %v, want the bound error wrapping err_code 10118", err)
	}
	if clock != DefaultBindWait.Budget {
		t.Fatalf("gave up after waiting %s, want exactly the budget %s", clock, DefaultBindWait.Budget)
	}
}

// A configuration error is not waited on: it fails before any lookup.
func TestNewMultiSubscriberWaitingDoesNotWaitOnAConfigurationError(t *testing.T) {
	var clock time.Duration
	js := &offlineUntil{clock: &clock, back: time.Hour}
	cfg := organizationsSubscriber(js)
	cfg.Group = ""
	if _, err := NewMultiSubscriberWaiting(context.Background(), cfg, waitOnFakeClock(&clock)); err == nil || js.lookups != 0 || clock != 0 {
		t.Fatalf("no Group: got %v after %d lookups and %s, want an error at once", err, js.lookups, clock)
	}
}

// A Stream that answers but does not carry the declared subject is a
// configuration error: it fails after one lookup, without waiting.
func TestNewMultiSubscriberWaitingDoesNotWaitOnAStreamWithoutTheSubject(t *testing.T) {
	var clock time.Duration
	js := &boundJetStream{stream: boundStream{subjects: []string{"other.>"}}}
	_, err := NewMultiSubscriberWaiting(context.Background(), organizationsSubscriber(js), waitOnFakeClock(&clock))
	if !errors.Is(err, errStreamLacksSubject) || !strings.Contains(err.Error(), "does not carry subject catalyst.>") || len(js.looked) != 1 || clock != 0 {
		t.Fatalf("Stream without catalyst.>: got %v after %d lookups and %s, want the subject error at once", err, len(js.looked), clock)
	}
}

// The doubling is capped at Longest, so a Budget of a day is a day: an
// uncapped wait overflows at attempt 35 and gave up after about 901 s.
func TestNewMultiSubscriberWaitingHonoursALongBudget(t *testing.T) {
	var clock time.Duration
	js := &offlineUntil{clock: &clock, back: 2 * time.Hour}
	w := waitOnFakeClock(&clock)
	w.Budget = 24 * time.Hour
	if _, err := NewMultiSubscriberWaiting(context.Background(), organizationsSubscriber(js), w); err != nil {
		t.Fatalf("Stream back after 2h with a 24h budget: got %v, want a bound subscriber", err)
	}
	if clock < 2*time.Hour || clock >= 2*time.Hour+w.Longest {
		t.Fatalf("bound at %s, want within %s of 2h", clock, w.Longest)
	}
}
