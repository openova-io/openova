package main

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/openova-io/openova/core/services/shared/boot"
	"github.com/openova-io/openova/core/services/shared/events"
	"github.com/openova-io/openova/core/services/tenant/handlers"
)

// started is the service on a fake JetStream that is there.
func started(t *testing.T, js *fakeJetStream) (s *startup, healthz string) {
	t.Helper()
	nc, err := events.ConnectNATS("nats://" + js.ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(nc.Close)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		for js.bound.Load() < 2 {
			js.back.Store(true) // each lets one lookup through
			time.Sleep(time.Millisecond)
		}
	}()
	gate := &boot.Gate{}
	srv := &http.Server{Handler: gate, ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	var ready atomic.Bool
	s, err = start(gate, routes(&handlers.Handler{}, nil, nil, "*", &ready), &ready, nc,
		events.BindWait{First: time.Millisecond, Longest: time.Millisecond, Budget: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	return s, "http://" + ln.Addr().String() + "/healthz"
}

// The rehearsal of the move begins after the service is ready, and one that
// never ends does not hold it back.
func TestTheServiceIsReadyBesideARehearsalThatNeverEnds(t *testing.T) {
	s, healthz := started(t, newFakeJetStream(t))
	began, end := make(chan struct{}), make(chan struct{})
	defer close(end)
	s.beside(func(context.Context) { close(began); <-end })
	<-began
	resp, err := (&http.Client{Timeout: 2 * time.Second}).Get(healthz)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("/healthz answered %d beside the rehearsal, want 200", resp.StatusCode)
	}
}

// An event that this service refuses is offered for 72 hours (docs/adr/0049):
// an image older than the move can stand that long after a roll-back.
func TestARefusedEventIsOfferedForThreeDays(t *testing.T) {
	js := newFakeJetStream(t)
	js.orders = make(chan string, 64)
	s, _ := started(t, js)
	for name, subscriber := range map[string]*events.MultiSubscriber{"provision events": s.prov, "members cleanup": s.members} {
		ctx, cancel := context.WithCancel(t.Context())
		go func() { _ = subscriber.Subscribe(ctx, func(*events.Event) error { return nil }) }()
		var order struct {
			Config struct {
				MaxDeliver int `json:"max_deliver"`
			} `json:"config"`
		}
		select {
		case said := <-js.orders:
			_, body, _ := strings.Cut(said, "{")
			if err := json.Unmarshal([]byte("{"+strings.TrimSpace(body)), &order); err != nil {
				t.Errorf("%s: %q: %v", name, said, err)
			}
		case <-time.After(10 * time.Second):
			t.Errorf("%s: no consumer was asked for", name)
		}
		cancel()
		if want := events.DeliveriesSpanning(72 * time.Hour); order.Config.MaxDeliver < want {
			t.Errorf("%s: an event is offered %d times, want %d: 72 hours", name, order.Config.MaxDeliver, want)
		}
	}
}

// The chart gives the service either all of the database or nothing. A part is a
// fault and not nothing: the service does not start on it (store.ChooseStore).
func TestTheDatabaseOfTheMoveComesFromTheEnvironment(t *testing.T) {
	dir := t.TempDir()
	for name, content := range map[string]string{"username": "someone\n", "password": "a:b/c?d\n"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	all := map[string]string{"ORGANIZATIONS_DB_HOST": "db", "ORGANIZATIONS_DB_NAME": "organizations", "ORGANIZATIONS_DB_CREDENTIAL_DIR": dir}
	for missing := range all {
		for name, value := range all {
			t.Setenv(name, value)
		}
		t.Setenv(missing, "")
		open := organizationsDatabase()
		if open == nil {
			t.Fatalf("without %s the service takes the installation for one without a database", missing)
		}
		if _, err := open(); err == nil {
			t.Errorf("without %s there is still a database", missing)
		}
	}
	for name := range all {
		t.Setenv(name, "")
	}
	if organizationsDatabase() != nil {
		t.Error("a database without a word of it in the environment")
	}
	for name, value := range all {
		t.Setenv(name, value)
	}
	open := organizationsDatabase()
	if open == nil {
		t.Fatal("no database with all of them")
	}
	db, err := open()
	if err != nil {
		t.Fatal(err)
	}
	_ = db.Close()
}
