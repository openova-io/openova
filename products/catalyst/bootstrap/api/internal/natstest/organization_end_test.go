package natstest

import (
	"context"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/openova-io/openova/core/controllers/pkg/natsbus"
	"github.com/openova-io/openova/core/controllers/pkg/orgend"
)

const end = "acme.uid-1"

func cluster(t *testing.T) client.Client {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	scheme.AddKnownTypeWithName(schema.GroupVersionKind{Group: "orgs.openova.io", Version: "v1", Kind: "Organization"}, &metav1.PartialObjectMetadata{})
	return fake.NewClientBuilder().WithScheme(scheme).WithObjects(
		&corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: "ctl", Name: orgend.ConfigMapName}},
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "acme", UID: "ns-1"}},
	).Build()
}

// controller is one start of the organization-controller: a connection of its
// own, and nothing but the outbox in the cluster from the one before.
func controller(t *testing.T, s *Server, c client.Client) *orgend.Relay {
	t.Helper()
	pub, err := natsbus.NewWaitingPublisher(s.URL)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pub.Close)
	return &orgend.Relay{Outbox: &orgend.Outbox{Writer: c, Reader: c, Namespace: "ctl"}, Publisher: pub}
}

func sendUntilTaken(t *testing.T, r *orgend.Relay) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 40*time.Second)
	defer cancel()
	for {
		err := r.Send(ctx, end)
		if err == nil {
			return
		}
		if ctx.Err() != nil {
			t.Fatalf("the bus is back and the end is not sent: %v", err)
		}
	}
}

// The bus is away for the whole removal, and the controller starts again
// meanwhile. Afterwards the end arrives, once.
func TestTheEndOfAnOrganizationArrivesWhenTheBusWasAwayForTheWholeRemoval(t *testing.T) {
	s := Start(t, t.TempDir())
	if _, err := s.JetStream(t).CreateStream(t.Context(), CatalystOrg); err != nil {
		t.Fatal(err)
	}
	s.Stop()

	c := cluster(t)
	first := controller(t, s, c)
	if err := first.Record(t.Context(), "acme", "record-1", "uid-1"); err != nil {
		t.Fatalf("the bus is away: %v; want the end recorded", err)
	}
	if err := first.Send(t.Context(), end); err == nil {
		t.Fatal("sent while the bus is away")
	}
	if err := c.Delete(t.Context(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "acme"}}); err != nil {
		t.Fatal(err)
	}
	second := controller(t, s, c)
	s.Restart(t)
	sendUntilTaken(t, second)

	// A service whose first start is now reads what the stream keeps.
	sub, err := natsbus.Connect(s.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer sub.Close()
	got := make(chan *natsbus.Event, 4)
	if err := sub.Subscribe(t.Context(), natsbus.SubjectTenantDeleted, "a-service", func(_ context.Context, ev *natsbus.Event) error {
		got <- ev
		return nil
	}, natsbus.SubscribeOptions{}); err != nil {
		t.Fatal(err)
	}
	select {
	case ev := <-got:
		if ev.ID != "uid-1-end" || ev.TenantID != "acme" {
			t.Errorf("got %+v, want the end of acme", ev)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("the end did not arrive")
	}
	var cm corev1.ConfigMap
	if err := c.Get(t.Context(), client.ObjectKey{Namespace: "ctl", Name: orgend.ConfigMapName}, &cm); err != nil {
		t.Fatal(err)
	}
	if len(cm.Data) != 0 {
		t.Errorf("the outbox still holds %v", cm.Data)
	}
}

// A controller that died after the bus took the event and before it noted so
// sends again: the broker keeps one message.
func TestAnEndThatIsSentAgainIsOneMessage(t *testing.T) {
	s := Start(t, t.TempDir())
	stream, err := s.JetStream(t).CreateStream(t.Context(), CatalystOrg)
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		r := controller(t, s, cluster(t)) // each time the outbox from before the note
		if err := r.Record(t.Context(), "acme", "record-1", "uid-1"); err != nil {
			t.Fatal(err)
		}
		sendUntilTaken(t, r)
	}
	info, err := stream.Info(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if info.State.Msgs != 1 {
		t.Errorf("the stream holds %d messages, want 1", info.State.Msgs)
	}
}

// A program whose bus comes later starts its reading then, and a new reader of
// new events takes none of the older ones.
func TestAWaitingSubscriberReadsOnceTheBusIsThereAndStartsWithNewEvents(t *testing.T) {
	s := Start(t, t.TempDir())
	if _, err := s.JetStream(t).CreateStream(t.Context(), CatalystOrg); err != nil {
		t.Fatal(err)
	}
	pub, err := natsbus.NewWaitingPublisher(s.URL)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pub.Close)
	if err := pub.Publish(t.Context(), natsbus.SubjectTenantCreated, event(t, "weeks-ago")); err != nil {
		t.Fatal(err)
	}
	s.Stop()

	sub, err := natsbus.NewWaitingSubscriber(s.URL)
	if err != nil {
		t.Fatalf("the bus is away: %v; want a subscriber that waits", err)
	}
	t.Cleanup(sub.Close)
	got := make(chan string, 16)
	ctx, stop := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() {
		defer close(done)
		handler := func(_ context.Context, ev *natsbus.Event) error {
			got <- ev.TenantID
			return nil
		}
		sub.Run(ctx,
			natsbus.Subscription{Subject: natsbus.SubjectTenantCreated, Durable: "created", Handler: handler, Options: natsbus.SubscribeOptions{NewOnly: true}},
			natsbus.Subscription{Subject: natsbus.SubjectOrderPlaced, Durable: "placed", Handler: handler, Options: natsbus.SubscribeOptions{NewOnly: true}})
	}()
	s.Restart(t)
	js := s.JetStream(t)
	deadline := time.Now().Add(90 * time.Second)
	for _, durable := range []string{"created", "placed"} {
		for {
			if _, err := js.Consumer(t.Context(), CatalystOrg.Name, durable); err == nil {
				break
			} else if time.Now().After(deadline) {
				t.Fatalf("the bus is back and nobody reads as %s: %v", durable, err)
			}
			time.Sleep(100 * time.Millisecond)
		}
	}
	for subject, slug := range map[string]string{natsbus.SubjectTenantCreated: "today", natsbus.SubjectOrderPlaced: "order"} {
		one, cancel := context.WithTimeout(t.Context(), 20*time.Second)
		err := pub.Publish(one, subject, event(t, slug))
		cancel()
		if err != nil {
			t.Fatal(err)
		}
		select {
		case have := <-got:
			if have != slug {
				t.Fatalf("got the event of %q, want %q", have, slug)
			}
		case <-time.After(20 * time.Second):
			t.Fatalf("the event of %q did not arrive", slug)
		}
	}
	stop()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the subscriber outlives its context")
	}
}

// The bus is there and its stream is not yet: the reading starts once it is.
func TestAWaitingSubscriberTriesAgainUntilTheStreamIsThere(t *testing.T) {
	s := Start(t, t.TempDir())
	sub, err := natsbus.NewWaitingSubscriber(s.URL)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(sub.Close)
	go sub.Run(t.Context(), natsbus.Subscription{Subject: natsbus.SubjectTenantCreated, Durable: "created",
		Handler: func(context.Context, *natsbus.Event) error { return nil }})
	time.Sleep(500 * time.Millisecond) // the first try ends without the stream
	js := s.JetStream(t)
	if _, err := js.CreateStream(t.Context(), CatalystOrg); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(100 * time.Millisecond) {
		if _, err := js.Consumer(t.Context(), CatalystOrg.Name, "created"); err == nil {
			return
		} else if time.Now().After(deadline) {
			t.Fatalf("the stream is there and nobody reads it: %v", err)
		}
	}
}
