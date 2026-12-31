package natstest

import (
	"context"
	"testing"
	"time"

	"github.com/openova-io/openova/core/controllers/pkg/natsbus"
)

func event(t *testing.T, slug string) *natsbus.Event {
	t.Helper()
	ev, err := natsbus.NewEvent("tenant.test", "test", slug, map[string]string{"slug": slug})
	if err != nil {
		t.Fatal(err)
	}
	return ev
}

// A controller that gets the bus on an installation that has run for weeks
// starts at the messages from then on; what comes while it is away reaches it
// when it is back.
func TestANewOnlyConsumerTakesNoBacklogAndLosesNothingAfterItsFirstStart(t *testing.T) {
	s := Start(t, t.TempDir())
	if _, err := s.JetStream(t).CreateStream(t.Context(), CatalystOrg); err != nil {
		t.Fatal(err)
	}
	pub, err := natsbus.NewPublisher(s.URL)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pub.Close)
	publish := func(slug string) {
		t.Helper()
		if err := pub.Publish(t.Context(), natsbus.SubjectTenantCreated, event(t, slug)); err != nil {
			t.Fatal(err)
		}
	}
	got := make(chan string, 16)
	start := func() (stop func()) {
		t.Helper()
		sub, err := natsbus.Connect(s.URL)
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(t.Context())
		if err := sub.Subscribe(ctx, natsbus.SubjectTenantCreated, "a-controller", func(_ context.Context, ev *natsbus.Event) error {
			got <- ev.TenantID
			return nil
		}, natsbus.SubscribeOptions{NewOnly: true}); err != nil {
			t.Fatal(err)
		}
		return func() { cancel(); sub.Close() }
	}
	next := func(want string) {
		t.Helper()
		select {
		case slug := <-got:
			if slug != want {
				t.Fatalf("the consumer got the event of %q, want %q", slug, want)
			}
		case <-time.After(20 * time.Second):
			t.Fatalf("the event of %q did not arrive", want)
		}
	}

	publish("weeks-ago")
	stop := start()
	publish("today")
	next("today")
	stop()
	publish("while-away")
	defer start()()
	next("while-away")
}

// A controller that starts before the bus publishes once the bus is there.
func TestAWaitingPublisherOutlivesABusThatStartsLater(t *testing.T) {
	s := Start(t, t.TempDir())
	js := s.JetStream(t)
	if _, err := js.CreateStream(t.Context(), CatalystOrg); err != nil {
		t.Fatal(err)
	}
	s.Stop()
	if pub, err := natsbus.NewPublisher(s.URL); err == nil {
		pub.Close()
		t.Fatal("NewPublisher connects to a bus that is away")
	}
	pub, err := natsbus.NewWaitingPublisher(s.URL)
	if err != nil {
		t.Fatalf("the bus is away: %v; want a publisher that waits", err)
	}
	t.Cleanup(pub.Close)
	short, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	if err := pub.Publish(short, natsbus.SubjectTenantDeleted, event(t, "early")); err == nil {
		t.Fatal("published while the bus is away")
	}
	s.Restart(t)
	long, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	for {
		one, cancel := context.WithTimeout(long, 5*time.Second)
		err := pub.Publish(one, natsbus.SubjectTenantDeleted, event(t, "late"))
		cancel()
		if err == nil {
			return
		}
		if long.Err() != nil {
			t.Fatalf("the bus is back and nothing is published: %v", err)
		}
	}
}
