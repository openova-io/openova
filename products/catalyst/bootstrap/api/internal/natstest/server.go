package natstest

import (
	"bytes"
	"context"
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

// StartServer starts a server on a free local port with a store of its own.
// With stream set it creates CATALYST_ORG as the chart declares it. The server
// stops with the test.
func StartServer(t testing.TB, stream bool) *Server {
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
	if stream {
		s.createStream(t)
	}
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
	for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		nc, err := nats.Connect(s.URL, nats.Timeout(time.Second))
		if err == nil {
			nc.Close()
			return
		}
		if time.Now().After(deadline) {
			s.Stop() // ends the writes to logs
			t.Fatalf("the NATS server did not accept a connection: %v\n%s", err, logs.String())
		}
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

func (s *Server) createStream(t testing.TB) {
	t.Helper()
	nc, err := nats.Connect(s.URL)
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
	if _, err := js.CreateStream(ctx, jetstream.StreamConfig{
		Name:      natsbus.StreamCatalystOrg,
		Subjects:  []string{"catalyst.>"},
		Storage:   jetstream.FileStorage,
		Retention: jetstream.LimitsPolicy,
		MaxAge:    336 * time.Hour,
		Replicas:  1,
		Discard:   jetstream.DiscardOld,
	}); err != nil {
		t.Fatalf("create stream: %v", err)
	}
}
