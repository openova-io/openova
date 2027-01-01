package store

import (
	"context"
	"io"
	"net"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/event"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

func TestWhenBack_OneNoticeForEachReturn(t *testing.T) {
	servers := func(kinds ...string) (d event.TopologyDescription) {
		for _, k := range kinds {
			d.Servers = append(d.Servers, event.ServerDescription{Kind: k})
		}
		return d
	}
	for _, c := range []struct {
		name        string
		before, now event.TopologyDescription
		want        int
	}{
		{"the first connection", servers(), servers("Standalone"), 1},
		{"back after a loss", servers("Unknown"), servers("Standalone"), 1},
		{"lost", servers("Standalone"), servers("Unknown"), 0},
		{"still away", servers("Unknown"), servers("Unknown"), 0},
		{"a second server", servers("RSPrimary", "Unknown"), servers("RSPrimary", "RSSecondary"), 0},
	} {
		n := 0
		WhenBack(func() { n++ }).TopologyDescriptionChanged(&event.TopologyDescriptionChangedEvent{PreviousDescription: c.before, NewDescription: c.now})
		if n != c.want {
			t.Errorf("%s: %d notices, want %d", c.name, n, c.want)
		}
	}
}

// door passes connections on to a store, or closes them.
type door struct {
	net.Listener
	to    string
	mu    sync.Mutex
	shut  bool
	conns []net.Conn
}

func (d *door) serve() {
	for {
		in, err := d.Accept()
		if err != nil {
			return
		}
		out, err := net.Dial("tcp", d.to)
		d.mu.Lock()
		if d.shut || err != nil {
			_ = in.Close()
			if err == nil {
				_ = out.Close()
			}
			d.mu.Unlock()
			continue
		}
		d.conns = append(d.conns, in, out)
		d.mu.Unlock()
		go func() { _, _ = io.Copy(in, out); _ = in.Close() }()
		go func() { _, _ = io.Copy(out, in); _ = out.Close() }()
	}
}

func (d *door) set(shut bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.shut = shut
	if shut {
		for _, c := range d.conns {
			_ = c.Close()
		}
		d.conns = nil
	}
}

// The driver gives the notice by itself when a real store is away and comes back.
func TestWhenBack_OnADocumentStore(t *testing.T) {
	uri := os.Getenv("PROVISIONING_TEST_MONGO_URI")
	if uri == "" {
		t.Skip("PROVISIONING_TEST_MONGO_URI names no document store")
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	d := &door{Listener: l, to: strings.Trim(strings.TrimPrefix(uri, "mongodb://"), "/")}
	go d.serve()
	t.Cleanup(func() { _ = l.Close(); d.set(true) })
	notices := make(chan struct{}, 10)
	client, err := mongo.Connect(options.Client().ApplyURI("mongodb://" + l.Addr().String()).
		SetServerSelectionTimeout(time.Second).SetServerMonitor(WhenBack(func() { notices <- struct{}{} })))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Disconnect(context.Background()) })
	noticed := func(when string) {
		t.Helper()
		select {
		case <-notices:
		case <-time.After(30 * time.Second):
			t.Fatalf("no notice %s", when)
		}
	}
	noticed("at the first connection")
	d.set(true)
	if err := client.Ping(context.Background(), nil); err == nil {
		t.Fatal("the store answers behind a shut door")
	}
	d.set(false)
	noticed("when the store is back")
}
