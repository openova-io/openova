package handlers

// outbox_broker_test.go: the outbox on a real broker that goes away and comes
// back. PROVISIONING_TEST_NATS_SERVER names the program nats-server; without it
// these tests are skipped.

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sync"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"

	"github.com/openova-io/openova/core/services/shared/events"
)

// natsServer is one nats-server on its own port and folder.
type natsServer struct {
	t          *testing.T
	port, data string
	cmd        *exec.Cmd
}

type natsLog struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *natsLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

func (l *natsLog) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.String()
}

var (
	natsPort  = regexp.MustCompile(`Listening for client connections on 127\.0\.0\.1:(\d+)`)
	natsReady = regexp.MustCompile(`Server is ready`)
)

func (s *natsServer) start() {
	s.t.Helper()
	log := &natsLog{}
	s.cmd = exec.Command(os.Getenv("PROVISIONING_TEST_NATS_SERVER"), "-a", "127.0.0.1", "-p", s.port, "-js", "-sd", s.data) // #nosec G204 -- the program the test was given
	s.cmd.Stdout, s.cmd.Stderr = log, log
	if err := s.cmd.Start(); err != nil {
		s.t.Fatal(err)
	}
	eventually(s.t, "the broker is ready", func() bool { return natsReady.MatchString(log.String()) })
	s.port = natsPort.FindStringSubmatch(log.String())[1]
}

func (s *natsServer) kill() {
	_ = s.cmd.Process.Kill()
	_ = s.cmd.Wait()
}

// realBroker starts a broker with the stream of a Sovereign and connects the
// outbox of h to it as main.go does.
func realBroker(t *testing.T, h *Handler) (*natsServer, *events.NATSConn, jetstream.Stream) {
	t.Helper()
	s := &natsServer{t: t, port: "-1", data: t.TempDir()}
	s.start()
	t.Cleanup(func() { s.kill() })
	url := "nats://127.0.0.1:" + s.port
	watch, err := nats.Connect(url, nats.MaxReconnects(-1), nats.ReconnectWait(100*time.Millisecond))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(watch.Close)
	js, err := jetstream.New(watch)
	if err != nil {
		t.Fatal(err)
	}
	stream, err := js.CreateStream(context.Background(), jetstream.StreamConfig{Name: events.StreamCatalystOrg, Subjects: []string{"catalyst.>"}})
	if err != nil {
		t.Fatal(err)
	}
	conn, err := events.ConnectNATS(url)
	if err != nil {
		t.Fatal(err)
	}
	publisher, err := events.NewMultiPublisher(conn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(publisher.Close)
	h.Producer = publisher
	runOutbox(t, h)
	conn.OnReconnect(h.Wake.Notice)
	return s, conn, stream
}

// held is how many events of one type the stream holds.
func held(t *testing.T, stream jetstream.Stream, eventType string) int {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	info, err := stream.Info(ctx)
	if err != nil {
		t.Fatalf("the stream does not answer: %v", err)
	}
	n := 0
	for seq := uint64(1); seq <= info.State.LastSeq; seq++ {
		msg, err := stream.GetMsg(ctx, seq)
		if err != nil {
			t.Fatalf("message %d of the stream: %v", seq, err)
		}
		if msg.Subject == events.CanonicalSubject(eventType) {
			n++
		}
	}
	return n
}

func needsBroker(t *testing.T) {
	t.Helper()
	if os.Getenv("PROVISIONING_TEST_NATS_SERVER") == "" {
		t.Skip("PROVISIONING_TEST_NATS_SERVER names no broker")
	}
}

// The end of an install is kept while the broker is away. Nothing received comes
// again for it: the client's own notice of the new connection sends it.
func TestOutbox_OnABroker_TheReturnOfTheConnectionSendsWhatWaits(t *testing.T) {
	needsBroker(t)
	eachStore(t, func(t *testing.T, process func(events.BrokerPublisher) *Handler) {
		h := process(nil)
		server, _, stream := realBroker(t, h)
		job := openJobRow(t, h, "org-a", "k")
		server.kill()
		if err := endInstall(h, job); err != nil {
			t.Fatal(err)
		}
		if noneWaits(t, h) {
			t.Fatal("the event was sent to a broker that is away")
		}
		server.start()
		eventually(t, "the event is marked as sent", func() bool { return noneWaits(t, h) })
		if n := held(t, stream, "provision.app_ready"); n != 1 {
			t.Errorf("the stream holds %d ends of the install, want 1", n)
		}
	})
}

// The broker goes away while an Organization is removed. The received event is
// not acknowledged and comes again, the Organization is deleted once, and the
// stream holds its removal once.
func TestOutbox_OnABroker_ARemovalIsAcknowledgedAfterItsAnswer(t *testing.T) {
	needsBroker(t)
	eachStore(t, func(t *testing.T, process func(events.BrokerPublisher) *Handler) {
		h := process(nil)
		server, conn, stream := realBroker(t, h)
		var mu sync.Mutex
		deletions, killed := 0, make(chan struct{})
		api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			mu.Lock()
			defer mu.Unlock()
			if deletions++; deletions == 1 {
				server.kill()
				close(killed)
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"status":"removed"}`))
		}))
		t.Cleanup(api.Close)
		token := filepath.Join(t.TempDir(), "token")
		if err := os.WriteFile(token, []byte("test\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		h.OrganizationAPI = &OrganizationAPI{URL: api.URL, TokenFile: token}

		subscriber, err := events.NewMultiSubscriber(events.MultiSubscriberConfig{NATS: conn, Group: "provisioning", EventTypes: []string{"tenant.deleted"}})
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		stopped := make(chan struct{})
		go func() { _ = h.StartConsumer(ctx, subscriber); close(stopped) }()
		t.Cleanup(func() { cancel(); <-stopped })
		removal := tenantDeletedEvent(t, time.Now())
		if err := h.Producer.Publish(context.Background(), "", removal); err != nil {
			t.Fatal(err)
		}
		select {
		case <-killed:
		case <-time.After(20 * time.Second):
			t.Fatal("the removal did not reach the deletion")
		}
		eventually(t, "the answer is kept", func() bool { return !noneWaits(t, h) })
		time.Sleep(2*publishTimeout + time.Second) // both tries of this delivery have given up
		server.start()

		delivered := uint64(0)
		for end := time.Now().Add(90 * time.Second); ; time.Sleep(200 * time.Millisecond) {
			acknowledged := false
			listCtx, done := context.WithTimeout(context.Background(), 2*time.Second)
			for c := range stream.ListConsumers(listCtx).Info() {
				delivered = c.Delivered.Consumer
				acknowledged = c.AckFloor.Stream > 0 && c.NumAckPending == 0
			}
			done()
			if acknowledged {
				break
			}
			if time.Now().After(end) {
				t.Fatalf("the removal was delivered %d times and never acknowledged", delivered)
			}
		}
		if delivered < 2 {
			t.Errorf("the removal was delivered %d times, want it again after the broker was away", delivered)
		}
		if n := held(t, stream, "provision.tenant_removed"); n != 1 || !noneWaits(t, h) {
			t.Errorf("the stream holds %d removals and none waits is %v, want 1 and true", n, noneWaits(t, h))
		}
		mu.Lock()
		defer mu.Unlock()
		if deletions != 1 {
			t.Errorf("the Organization was deleted %d times, want 1", deletions)
		}
	})
}
