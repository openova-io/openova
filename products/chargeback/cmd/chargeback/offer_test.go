package main

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/openova-io/openova/products/chargeback/internal/bus"
	"github.com/openova-io/openova/products/chargeback/internal/config"
	"github.com/openova-io/openova/products/chargeback/internal/offer"
	"github.com/openova-io/openova/products/chargeback/internal/offerpub"
	"github.com/openova-io/openova/products/chargeback/internal/testdb"
)

// TestStartOffer_PublishesAtStartOnlyWithTheBus: of the four combinations of
// the adapter and NATS_URL only "on and set" starts the publication; its
// start-up call publishes the default book as version 1, and the relay puts
// the event on the bus with the document.
func TestStartOffer_PublishesAtStartOnlyWithTheBus(t *testing.T) {
	st := testdb.Open(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	o, err := offer.Default()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.EnsureDefaultOffer(ctx, o, "test"); err != nil {
		t.Fatal(err)
	}
	srv := busServer(t)
	for _, c := range []struct {
		adapter bool
		url     string
	}{{false, ""}, {false, srv.ClientURL()}, {true, ""}} {
		if p := startOffer(ctx, config.Config{NATSURL: c.url, EventSource: "chargeback/t01.omani.works"}, c.adapter, st); p != nil {
			t.Fatalf("adapter %v, NATS_URL %q: the publication started", c.adapter, c.url)
		}
	}
	cfg := config.Config{NATSURL: srv.ClientURL(), EventSource: "chargeback/t01.omani.works"}
	if p := startOffer(ctx, cfg, true, st); p == nil {
		t.Fatal("the adapter on and NATS_URL set: the publication did not start")
	}
	defer startBus(ctx, cfg, true, st)()
	nc, err := nats.Connect(srv.ClientURL())
	if err != nil {
		t.Fatal(err)
	}
	defer nc.Close()
	js, _ := jetstream.New(nc)
	cons, err := js.OrderedConsumer(ctx, "CATALYST_TEST", jetstream.OrderedConsumerConfig{FilterSubjects: []string{offerpub.Subject}})
	if err != nil {
		t.Fatal(err)
	}
	msg, err := cons.Next(jetstream.FetchMaxWait(20 * time.Second))
	if err != nil {
		t.Fatalf("no event %s on the bus: %v", offerpub.Subject, err)
	}
	ce, err := bus.Decode(msg.Data())
	var ev offerpub.Event
	if err != nil || json.Unmarshal(ce.Data, &ev) != nil || ev.Version != 1 || ce.Source != "chargeback/t01.omani.works" {
		t.Fatalf("the event %s (%v) carries %+v", msg.Data(), err, ev)
	}
	var doc offerpub.Document
	if err := json.Unmarshal(ev.Document, &doc); err != nil || doc.Seller != "t01.omani.works" || doc.ContentHash != ev.ContentHash || len(doc.Packages) != 4 {
		t.Fatalf("the document of version 1: %+v (%v)", doc, err)
	}
}

// ticks counts the publications runOffer makes.
type ticks chan struct{}

func (c ticks) PublishIfChanged(context.Context) (offerpub.Result, error) {
	c <- struct{}{}
	return offerpub.Result{}, nil
}

// TestRunOffer_AtStartAndAtTheTick: runOffer publishes at once, again at the
// next 00:05 UTC, and stops with its context.
func TestRunOffer_AtStartAndAtTheTick(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	c := make(ticks, 4)
	start := time.Now()
	tick := time.Date(2026, 12, 5, 0, 5, 0, 0, time.UTC)
	now := func() time.Time { return tick.Add(-200 * time.Millisecond).Add(time.Since(start)) } // 200 ms before the tick
	done := make(chan struct{})
	go func() { runOffer(ctx, c, now); close(done) }()
	for i := 0; i < 2; i++ {
		select {
		case <-c:
		case <-time.After(5 * time.Second):
			t.Fatalf("publication %d did not come", i+1)
		}
	}
	if since := time.Since(start); since < 150*time.Millisecond {
		t.Fatalf("the second publication came after %s, before the tick", since)
	}
	cancel()
	<-done
	for _, tc := range []struct{ at, want string }{
		{"2026-12-05T00:04:59Z", "2026-12-05T00:05:00Z"}, {"2026-12-05T00:05:00Z", "2026-12-06T00:05:00Z"},
		{"2026-12-31T23:59:00Z", "2027-01-01T00:05:00Z"}, {"2026-12-05T03:00:00+04:00", "2026-12-05T00:05:00Z"},
	} {
		at, _ := time.Parse(time.RFC3339, tc.at)
		if got := nextOfferTick(at).Format(time.RFC3339); got != tc.want {
			t.Errorf("nextOfferTick(%s) = %s, want %s", tc.at, got, tc.want)
		}
	}
}
