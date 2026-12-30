package events

import (
	"testing"
	"time"
)

// waitedBefore is the time between the first delivery and delivery n.
func waitedBefore(n int) time.Duration {
	var d time.Duration
	delivery := uint64(1)
	for i := 1; i < n; i++ {
		d += nakDelay(delivery)
		delivery++
	}
	return d
}

// TestDeliveriesSpanning_LastDeliveryArrivesAfterTheWindow — the last of
// DeliveriesSpanning(d) deliveries arrives d or more after the first, and one
// delivery fewer would not.
func TestDeliveriesSpanning_LastDeliveryArrivesAfterTheWindow(t *testing.T) {
	for _, d := range []time.Duration{time.Second, 5 * time.Second, 20 * time.Minute, 6 * time.Hour} {
		n := DeliveriesSpanning(d)
		if got := waitedBefore(n); got < d {
			t.Errorf("%v: %d deliveries span %v, less than the window", d, n, got)
		}
		if got := waitedBefore(n - 1); got >= d {
			t.Errorf("%v: %d deliveries already span %v; %d is not the least", d, n-1, got, n)
		}
	}
	for _, d := range []time.Duration{0, -time.Hour} {
		if n := DeliveriesSpanning(d); n != 0 {
			t.Errorf("%v: %d deliveries, want 0", d, n)
		}
	}
}

// TestMultiSubscriber_RedeliverForRaisesTheCeiling — a subscriber asked to
// redeliver for six hours keeps offering the event for six hours, above the
// default ceiling; an operator's higher ceiling stays.
func TestMultiSubscriber_RedeliverForRaisesTheCeiling(t *testing.T) {
	build := func(for_ time.Duration) int {
		m, err := newMultiSubscriber(MultiSubscriberConfig{NATS: &NATSConn{}, Group: "g", EventTypes: []string{"tenant.created"}, RedeliverFor: for_})
		if err != nil {
			t.Fatal(err)
		}
		return m.maxDeliver
	}
	t.Setenv(maxDeliverEnv, "")
	if got := build(0); got != defaultNATSMaxDeliver {
		t.Errorf("no window: ceiling %d, want %d", got, defaultNATSMaxDeliver)
	}
	got := build(6 * time.Hour)
	if got <= defaultNATSMaxDeliver || waitedBefore(got) < 6*time.Hour {
		t.Errorf("six hours: ceiling %d spans %v, want at least six hours", got, waitedBefore(got))
	}
	t.Setenv(maxDeliverEnv, "500")
	if got := build(6 * time.Hour); got != 500 {
		t.Errorf("operator ceiling 500: got %d", got)
	}
}
