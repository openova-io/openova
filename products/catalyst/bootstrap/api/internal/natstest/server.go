package natstest

import (
	"bytes"
	"fmt"
	"net"
	"os/exec"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/openova-io/openova/core/controllers/pkg/natsbus"
)

// Server is a server with JetStream on a local port. Stop and Start restart
// it on the same port with the same store.
type Server struct {
	URL string

	port, store string
	cmd         *exec.Cmd // nil while it is stopped
}

// CatalystOrg is the stream CATALYST_ORG as the chart declares it. A test that
// needs it creates it: the server starts without a stream.
var CatalystOrg = jetstream.StreamConfig{
	Name:      natsbus.StreamCatalystOrg,
	Subjects:  []string{"catalyst.>"},
	Storage:   jetstream.FileStorage,
	Retention: jetstream.LimitsPolicy,
	MaxAge:    336 * time.Hour,
	Replicas:  1,
	Discard:   jetstream.DiscardOld,
}

// StartServer starts a server on a free local port with a store of its own.
// The server stops with the test.
func StartServer(t testing.TB) *Server {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := fmt.Sprint(l.Addr().(*net.TCPAddr).Port)
	_ = l.Close()
	s := &Server{URL: "nats://127.0.0.1:" + port, port: port, store: t.TempDir()}
	t.Cleanup(s.Stop)
	s.Start(t)
	return s
}

// Start runs the server and returns when it accepts connections.
func (s *Server) Start(t testing.TB) {
	t.Helper()
	bin := Binary(t)
	var logs bytes.Buffer
	s.cmd = &exec.Cmd{Path: bin, Args: []string{bin, "-js", "-a", "127.0.0.1", "-p", s.port, "-sd", s.store},
		Stdout: &logs, Stderr: &logs}
	if err := s.cmd.Start(); err != nil {
		s.cmd = nil
		t.Fatalf("start %s: %v", bin, err)
	}
	connected := make(chan struct{})
	nc, err := nats.Connect(s.URL, nats.RetryOnFailedConnect(true), nats.MaxReconnects(-1),
		nats.ReconnectWait(50*time.Millisecond), nats.ConnectHandler(func(*nats.Conn) { close(connected) }))
	if err != nil {
		t.Fatal(err)
	}
	defer nc.Close()
	select {
	case <-connected:
	case <-time.After(20 * time.Second):
		s.Stop() // ends the writes to logs
		t.Fatalf("the NATS server did not accept a connection: %v\n%s", nc.LastError(), logs.String())
	}
}

// Stop kills the server; its store stays. A second call does nothing.
func (s *Server) Stop() {
	if s.cmd == nil {
		return
	}
	_ = s.cmd.Process.Kill()
	_ = s.cmd.Wait()
	s.cmd = nil
}

// JetStream returns a JetStream client of the server. It closes with the test.
func (s *Server) JetStream(t testing.TB) jetstream.JetStream {
	t.Helper()
	nc, err := nats.Connect(s.URL)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(nc.Close)
	js, err := jetstream.New(nc)
	if err != nil {
		t.Fatal(err)
	}
	return js
}
