package bus

import (
	"context"
	"errors"
	"fmt"
	"net"
	"testing"
	"time"

	"github.com/nats-io/nats-server/v2/server"
	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
)

// testServer is a NATS server with JetStream inside the test process: the
// server of the platform's bus, the same code as its container, on a free
// port of 127.0.0.1 with its store in a folder of the test. stop and start
// keep its port and its store, so a stream and its messages outlive a stop.
type testServer struct {
	t    testing.TB
	dir  string
	port int
	srv  *server.Server
}

// startServer runs a server; the test's cleanup stops it.
func startServer(t testing.TB) *testServer {
	t.Helper()
	s := &testServer{t: t, dir: t.TempDir(), port: -1}
	s.start()
	t.Cleanup(s.stop)
	return s
}

// start runs the server again after stop, on the same port and store.
func (s *testServer) start() {
	s.t.Helper()
	if s.srv != nil {
		return
	}
	srv, err := server.NewServer(&server.Options{Host: "127.0.0.1", Port: s.port, JetStream: true, StoreDir: s.dir, NoLog: true, NoSigs: true})
	if err != nil {
		s.t.Fatalf("test server: %v", err)
	}
	go srv.Start()
	if !srv.ReadyForConnections(10 * time.Second) {
		srv.Shutdown()
		s.t.Fatal("test server: not ready after 10 s")
	}
	s.srv = srv
	s.port = srv.Addr().(*net.TCPAddr).Port
}

// stop shuts the server down and waits until it is gone.
func (s *testServer) stop() {
	if s.srv == nil {
		return
	}
	s.srv.Shutdown()
	s.srv.WaitForShutdown()
	s.srv = nil
}

func (s *testServer) url() string { return fmt.Sprintf("nats://127.0.0.1:%d", s.port) }

// addStream creates a stream of the given subjects, as the platform's chart
// declares one. The engine itself never creates a stream.
func (s *testServer) addStream(name string, subjects ...string) {
	s.t.Helper()
	nc, js := s.client()
	defer nc.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, err := js.CreateStream(ctx, jetstream.StreamConfig{Name: name, Subjects: subjects, Storage: jetstream.FileStorage}); err != nil {
		s.t.Fatalf("test server: create stream %s: %v", name, err)
	}
}

// streamMsg is one message a stream holds.
type streamMsg struct {
	Subject string
	MsgID   string // the header Nats-Msg-Id
	Data    []byte
}

// messages returns every message of a stream in the order the stream holds them.
func (s *testServer) messages(stream string) []streamMsg {
	s.t.Helper()
	nc, js := s.client()
	defer nc.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	st, err := js.Stream(ctx, stream)
	if err != nil {
		s.t.Fatalf("test server: stream %s: %v", stream, err)
	}
	info, err := st.Info(ctx)
	if err != nil {
		s.t.Fatalf("test server: stream %s info: %v", stream, err)
	}
	var out []streamMsg
	for seq := info.State.FirstSeq; seq > 0 && seq <= info.State.LastSeq; seq++ {
		m, err := st.GetMsg(ctx, seq)
		if errors.Is(err, jetstream.ErrMsgNotFound) {
			continue
		}
		if err != nil {
			s.t.Fatalf("test server: stream %s message %d: %v", stream, seq, err)
		}
		out = append(out, streamMsg{Subject: m.Subject, MsgID: m.Header.Get(jetstream.MsgIDHeader), Data: m.Data})
	}
	return out
}

// publishRaw sends one message that is no CloudEvent and waits for the
// stream's acknowledgement.
func (s *testServer) publishRaw(subject string, data []byte) {
	s.t.Helper()
	nc, js := s.client()
	defer nc.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, err := js.Publish(ctx, subject, data); err != nil {
		s.t.Fatalf("test server: publish on %s: %v", subject, err)
	}
}

func (s *testServer) client() (*nats.Conn, jetstream.JetStream) {
	s.t.Helper()
	nc, err := nats.Connect(s.url())
	if err != nil {
		s.t.Fatalf("test server: connect: %v", err)
	}
	js, err := jetstream.New(nc)
	if err != nil {
		nc.Close()
		s.t.Fatalf("test server: JetStream: %v", err)
	}
	return nc, js
}

// closedURL is a NATS URL on which nothing listens: the bus down for the
// whole run.
func closedURL(t testing.TB) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := l.Addr().(*net.TCPAddr).Port
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
	return fmt.Sprintf("nats://127.0.0.1:%d", port)
}
