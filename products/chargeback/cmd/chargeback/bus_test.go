package main

import (
	"context"
	"encoding/json"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/openova-io/openova/products/chargeback/internal/config"
	"github.com/openova-io/openova/products/chargeback/internal/store"
)

// busServer runs a NATS server with JetStream inside the test process, with
// the stream the platform's chart declares for the catalyst subjects (the
// engine itself never creates one); the test's cleanup stops it.
func busServer(t *testing.T) *server.Server {
	t.Helper()
	srv, err := server.NewServer(&server.Options{Host: "127.0.0.1", Port: -1, JetStream: true, StoreDir: t.TempDir(), NoLog: true, NoSigs: true})
	if err != nil {
		t.Fatal(err)
	}
	go srv.Start()
	if !srv.ReadyForConnections(10 * time.Second) {
		t.Fatal("the test server is not ready after 10 s")
	}
	t.Cleanup(func() { srv.Shutdown(); srv.WaitForShutdown() })
	nc, err := nats.Connect(srv.ClientURL())
	if err != nil {
		t.Fatal(err)
	}
	defer nc.Close()
	js, err := jetstream.New(nc)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, err := js.CreateStream(ctx, jetstream.StreamConfig{Name: "CATALYST_TEST", Subjects: []string{"catalyst.>"}}); err != nil {
		t.Fatal(err)
	}
	return srv
}

// oneEvent is an outbox with one waiting event.
type oneEvent struct {
	mu        sync.Mutex
	published bool
}

func (o *oneEvent) DueEvents(context.Context, int) ([]store.OutboxEvent, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.published {
		return nil, nil
	}
	return []store.OutboxEvent{{ID: "01JCE0R6N0000000000000000A", Subject: "catalyst.entitlement.decision.v1", Payload: json.RawMessage(`{}`), CreatedAt: time.Now()}}, nil
}

func (o *oneEvent) MarkPublished(context.Context, string) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.published = true
	return nil
}

func (o *oneEvent) MarkEventFailed(context.Context, string, string) error { return nil }

func (o *oneEvent) done() bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.published
}

// busGoroutines counts the goroutines that run the engine's relay or the
// NATS client (the test's own server is the package nats-server, which this
// does not count).
func busGoroutines() int {
	buf := make([]byte, 1<<20)
	buf = buf[:runtime.Stack(buf, true)]
	n := 0
	for _, g := range strings.Split(string(buf), "\n\n") {
		if strings.Contains(g, "/products/chargeback/internal/bus.") || strings.Contains(g, "github.com/nats-io/nats.go") {
			n++
		}
	}
	return n
}

// TestStartBus_OnlyWithTheAdapterAndAURL: of the four combinations of the
// adapter and NATS_URL only "on and set" opens a connection, starts the
// relay and publishes the waiting event; the other three open no connection
// and leave no goroutine of the bus waiting.
func TestStartBus_OnlyWithTheAdapterAndAURL(t *testing.T) {
	srv := busServer(t)
	// The client busServer used is closed; its goroutines end shortly after.
	settle := time.Now().Add(5 * time.Second)
	for busGoroutines() != 0 && time.Now().Before(settle) {
		time.Sleep(20 * time.Millisecond)
	}
	for _, c := range []struct {
		adapter, url, connects bool
	}{
		{adapter: false, url: false, connects: false},
		{adapter: false, url: true, connects: false},
		{adapter: true, url: false, connects: false},
		{adapter: true, url: true, connects: true},
	} {
		cfg := config.Config{EventSource: "chargeback/t99.omani.works"}
		if c.url {
			cfg.NATSURL = srv.ClientURL()
		}
		before := busGoroutines()
		out := &oneEvent{}
		stop := startBus(context.Background(), cfg, c.adapter, out)
		if c.connects {
			deadline := time.Now().Add(10 * time.Second)
			for !out.done() && time.Now().Before(deadline) {
				time.Sleep(20 * time.Millisecond)
			}
			if srv.NumClients() != 1 || !out.done() || busGoroutines() <= before {
				t.Errorf("adapter %v, URL %v: %d connections, event published %v, bus goroutines %d (before %d); want a connection, the relay and the event published",
					c.adapter, c.url, srv.NumClients(), out.done(), busGoroutines(), before)
			}
		} else {
			time.Sleep(300 * time.Millisecond)
			if srv.NumClients() != 0 || out.done() || busGoroutines() != before {
				t.Errorf("adapter %v, URL %v: %d connections, event published %v, bus goroutines %d (before %d); want no connection and no goroutine",
					c.adapter, c.url, srv.NumClients(), out.done(), busGoroutines(), before)
			}
		}
		stop()
		deadline := time.Now().Add(5 * time.Second)
		for (srv.NumClients() != 0 || busGoroutines() != before) && time.Now().Before(deadline) {
			time.Sleep(20 * time.Millisecond)
		}
		if srv.NumClients() != 0 || busGoroutines() != before {
			t.Errorf("adapter %v, URL %v: after stop %d connections and %d bus goroutines (before %d)", c.adapter, c.url, srv.NumClients(), busGoroutines(), before)
		}
	}
}
