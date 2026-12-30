package natstest

import (
	"net"
	"strings"
	"testing"

	"github.com/nats-io/nats.go"
)

// A server that cannot start says why in the test's own failure.
func TestAStartThatFailsShowsTheServersOutput(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0") // another program has the port
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	s := &Server{bin: Binary(t), hold: -1}
	t.Cleanup(s.end)
	err = s.start(l.Addr().(*net.TCPAddr).Port)
	if err == nil || !strings.Contains(err.Error(), "address already in use") {
		t.Fatalf("the start on a taken port gives %v; want the server's own words", err)
	}
	t.Log(err)
}

// While no server runs its port refuses connections and is not free for
// others; the next server gets it.
func TestAServerKeepsItsPortOverARestart(t *testing.T) {
	s := Start(t, "")
	url := s.URL
	for _, end := range []func(){s.Kill, s.Stop} {
		end()
		if s.hold < 0 {
			t.Fatal("the port is not kept")
		}
		if nc, err := nats.Connect(url); err == nil {
			nc.Close()
			t.Fatal("the port accepts a connection without a server")
		}
		s.Restart(t)
		nc, err := nats.Connect(url)
		if err != nil || s.URL != url {
			t.Fatalf("after the restart on %s, want %s: %v", s.URL, url, err)
		}
		nc.Close()
	}
}
