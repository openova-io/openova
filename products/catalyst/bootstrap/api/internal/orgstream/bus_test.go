package orgstream

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nats-io/nats.go"
)

// natsServer runs the server of the chart (nats-server v2.10.16, built once
// with go install) and returns its URL and the functions that kill it and
// start it again on the same port. A start returns once the server logged
// "Server is ready", which it does after its client port listens.
func natsServer(t *testing.T) (string, func(), func()) {
	t.Helper()
	bin := filepath.Join(os.TempDir(), "offer-consumer-nats-server-2.10.16", "nats-server")
	if _, err := os.Stat(bin); err != nil {
		cmd := exec.Command("go", "install", "github.com/nats-io/nats-server/v2@v2.10.16")
		cmd.Dir, cmd.Env = os.TempDir(), append(os.Environ(), "GOBIN="+filepath.Dir(bin), "GOFLAGS=", "GOWORK=off")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("go install nats-server: %v\n%s", err, out)
		}
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	url, port := "nats://"+l.Addr().String(), fmt.Sprint(l.Addr().(*net.TCPAddr).Port)
	_ = l.Close()
	var srv *exec.Cmd
	start := func() {
		srv = &exec.Cmd{Path: bin, Args: []string{bin, "-a", "127.0.0.1", "-p", port}}
		logs, err := srv.StderrPipe()
		if err != nil || srv.Start() != nil {
			t.Fatal("cannot start nats-server")
		}
		ready := make(chan struct{})
		go func() {
			for s := bufio.NewScanner(logs); s.Scan(); {
				if strings.HasSuffix(s.Text(), "Server is ready") {
					close(ready)
				}
			}
		}()
		select {
		case <-ready:
		case <-time.After(10 * time.Second):
			t.Fatal("nats-server did not listen within 10 s")
		}
	}
	kill := func() { _ = srv.Process.Kill(); _ = srv.Wait() }
	start()
	t.Cleanup(func() { kill() })
	return url, kill, start
}

// frames reads the frames of a stream into a channel; EOF ends it.
func frames(r *bufio.Reader) <-chan string {
	out := make(chan string, 16)
	go func() {
		defer close(out)
		for {
			if f := frameOf(r); f != "" {
				out <- f
			} else {
				return
			}
		}
	}()
	return out
}

func frameOf(r *bufio.Reader) string {
	line := ""
	for {
		l, err := r.ReadString('\n')
		if err != nil {
			return ""
		}
		if l == "\n" {
			return line
		}
		line = strings.TrimSuffix(l, "\n")
	}
}

func next(t *testing.T, ch <-chan string, within time.Duration) (string, bool) {
	t.Helper()
	select {
	case f, ok := <-ch:
		return f, ok
	case <-time.After(within):
		return "", true
	}
}

// TestBusEventsReachTheStreamOfTheirOrganization: an event of each subject
// family that names an Organization gives its open stream one frame of kind
// provision and the stream of another Organization none. Losing the subscription ends the open streams
// and the next request is refused with 503; once the server is back, the
// Bus is live again.
func TestBusEventsReachTheStreamOfTheirOrganization(t *testing.T) {
	url, kill, restart := natsServer(t)
	bus := NewBus()
	t.Cleanup(bus.Start(slog.New(slog.NewTextHandler(io.Discard, nil)), url))
	until(t, "the bus is live", func() bool { _, _, leave, ok := bus.Join("probe"); leave(); return ok })
	pub, err := nats.Connect(url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pub.Close)
	publish := func(subject, org string) {
		b, _ := json.Marshal(map[string]any{"id": "e", "type": strings.TrimPrefix(subject, "catalyst."), "source": "provisioning", "tenant_id": org})
		if err := pub.Publish(subject, b); err != nil {
			t.Fatal(err)
		}
	}

	rt, h := route(reviewer(GatewayServiceAccount), newFakeCache(), bus, nil)
	rt.ping, rt.now = time.Hour, func() time.Time { return time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC) }
	srv := httptest.NewServer(h)
	defer srv.Close()
	ra, closeA := open(t, srv, "/acme/stream?organization=t-1")
	defer closeA()
	rb, closeB := open(t, srv, "/beta/stream?organization=t-2")
	defer closeB()
	a, b := frames(ra), frames(rb)
	for _, ch := range []<-chan string{a, a, b, b} {
		next(t, ch, 5*time.Second) // connected, ready
	}

	want := `data: {"cluster":"` + cluster + `","kind":"provision","type":"MODIFIED","object":null,"at":"2026-12-06T10:00:00Z"}`
	for _, subject := range []string{"catalyst.provision.failed", "catalyst.provision.step", "catalyst.tenant.app_install_requested", "catalyst.tenant.app_uninstall_requested"} {
		publish(subject, "t-1")
		if got, _ := next(t, a, 5*time.Second); got != want {
			t.Fatalf("%s: the stream of t-1 got %q, want %q", subject, got, want)
		}
		if got, _ := next(t, a, 300*time.Millisecond); got != "" {
			t.Fatalf("%s: the stream of t-1 got a second frame %q", subject, got)
		}
		if got, _ := next(t, b, 300*time.Millisecond); got != "" {
			t.Fatalf("%s naming t-1: the stream of t-2 got %q", subject, got)
		}
		publish(subject, "t-2")
		if got, _ := next(t, b, 5*time.Second); got != want {
			t.Fatalf("%s: the stream of t-2 got %q, want %q", subject, got, want)
		}
	}

	kill()
	for name, ch := range map[string]<-chan string{"t-1": a, "t-2": b} {
		if got, open := next(t, ch, 5*time.Second); open {
			t.Fatalf("the stream of %s stayed open after the bus was lost (got %q)", name, got)
		}
	}
	req := httptest.NewRequest(http.MethodGet, "/api/v1/internal/organizations/acme/stream?organization=t-1", nil)
	req.Header.Set("Authorization", "Bearer t")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), `"bus-not-live"`) {
		t.Fatalf("with the bus lost got %d %s, want 503 bus-not-live", rec.Code, rec.Body.String())
	}
	restart()
	until(t, "the bus is live again", func() bool { _, _, leave, ok := bus.Join("probe"); leave(); return ok })
}

// TestBusGoesLiveAtOnceWhenTheServerIsAlreadyUp: with the server listening,
// the first attempt connects and the start confirms the round trip itself.
// The connect handler is made a no-op, as when nats.go runs it on its own
// goroutine before the subscriptions: then only the start makes it live.
func TestBusGoesLiveAtOnceWhenTheServerIsAlreadyUp(t *testing.T) {
	url, _, _ := natsServer(t)
	bus := NewBus()
	bus.opts = []nats.Option{nats.ConnectHandler(func(*nats.Conn) {})}
	began := time.Now()
	t.Cleanup(bus.Start(slog.New(slog.DiscardHandler), url))
	until(t, "the bus is live", func() bool { _, _, leave, ok := bus.Join("probe"); leave(); return ok })
	if took, n := time.Since(began), bus.nc.Stats().Reconnects; took > 2*time.Second || n != 0 {
		t.Fatalf("live after %v and %d retries; want at once, at the first attempt", took, n)
	}
}

// TestBusGoesLiveWhenTheServerComesUpAfterTheFirstAttempt: with no server at
// the start the Bus is not live; a retry once it is up connects, sends the
// subscriptions again and the connect handler confirms.
func TestBusGoesLiveWhenTheServerComesUpAfterTheFirstAttempt(t *testing.T) {
	url, kill, start := natsServer(t)
	kill()
	bus := NewBus()
	t.Cleanup(bus.Start(slog.New(slog.DiscardHandler), url))
	live := func() bool { _, _, leave, ok := bus.Join("probe"); leave(); return ok }
	if live() {
		t.Fatal("live with no server")
	}
	start()
	until(t, "the bus is live after a retry", live)
	if n := bus.nc.Stats().Reconnects; n == 0 {
		t.Fatal("live with no retry; want the first attempt failed")
	}
}

// TestBusDeclaresASilentServerLostWithin30s: the connection pings every
// 10 s and gives up at 2 unanswered pings, so a server that stops answering
// is declared lost, and the open streams end, within 30 s.
func TestBusDeclaresASilentServerLostWithin30s(t *testing.T) {
	bus := NewBus()
	t.Cleanup(bus.Start(slog.New(slog.DiscardHandler), "nats://127.0.0.1:1"))
	if o := bus.nc.Opts; o.PingInterval != 10*time.Second || o.MaxPingsOut != 2 || busStaleBound != 30*time.Second {
		t.Fatalf("ping every %v, %d unanswered at most, bound %v; want 10s, 2, 30s", o.PingInterval, o.MaxPingsOut, busStaleBound)
	}
}

// TestBusSlowConsumerEndsTheOpenStreams: events the client drops end every
// open stream; the subscription is made again and the Bus is live again.
func TestBusSlowConsumerEndsTheOpenStreams(t *testing.T) {
	url, _, _ := natsServer(t)
	bus := NewBus()
	t.Cleanup(bus.Start(slog.New(slog.DiscardHandler), url))
	until(t, "the bus is live", func() bool { _, _, leave, ok := bus.Join("probe"); leave(); return ok })
	_, lost, leave, _ := bus.Join("t-1")
	defer leave()
	pub, err := nats.Connect(url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pub.Close)
	sub := func() *nats.Subscription {
		bus.mu.Lock() // holds the delivery, so a queue of one event overflows
		defer bus.mu.Unlock()
		sub := bus.subs["catalyst.provision.*"]
		_ = sub.SetPendingLimits(1, -1)
		for range 5 {
			_ = pub.Publish("catalyst.provision.step", []byte(`{"tenant_id":"t-1"}`))
		}
		until(t, "an event is dropped", func() bool { n, err := sub.Dropped(); return n > 0 || err != nil })
		return sub
	}()
	select {
	case <-lost:
	case <-time.After(5 * time.Second):
		t.Fatal("the open stream stayed open after the client dropped an event")
	}
	until(t, "the bus is live again", func() bool { _, _, leave, ok := bus.Join("probe"); leave(); return ok })
	if bus.mu.Lock(); bus.subs["catalyst.provision.*"] == sub {
		t.Error("the slow subscription was kept; want it made again")
	}
	bus.mu.Unlock()
}

// TestBusAdmitsNoStreamWhileNotLive (run with -race): a loss that runs while
// a stream is being admitted ends it, and a confirmation asked before a
// loss neither raises the Bus after it nor lowers it.
func TestBusAdmitsNoStreamWhileNotLive(t *testing.T) {
	bus := NewBus()
	stale := bus.generation()
	bus.up(stale)
	done := make(chan struct{})
	bus.admitting = func() {
		if bus.mu.TryLock() {
			bus.mu.Unlock()
			t.Error("a stream is admitted outside the lock that marks the Bus not live")
		}
		go func() { bus.down("a loss", nil); close(done) }()
	}
	_, lost, _, ok := bus.Join("t-1")
	<-done
	select {
	case <-lost:
	default:
		t.Fatalf("admitted %v, and the stream is still open after the loss", ok)
	}
	if bus.up(stale); func() bool { _, _, _, ok := bus.Join("t-2"); return ok }() {
		t.Fatal("a confirmation asked before the loss made the Bus live")
	}
	bus.admitting = nil
	bus.up(bus.generation())
	if bus.up(stale); func() bool { _, _, _, ok := bus.Join("t-3"); return !ok }() {
		t.Fatal("a stale confirmation made the live Bus not live")
	}
}

// TestBusCountsAnEventThatNamesNoOrganization: such an event is counted and
// logged once a minute per subject at most, never with its payload; an
// event read by its tenant_id alone still signals its stream.
func TestBusCountsAnEventThatNamesNoOrganization(t *testing.T) {
	var buf strings.Builder
	bus := NewBus()
	bus.log, bus.live = slog.New(slog.NewTextHandler(&buf, nil)), true
	sig, _, _, _ := bus.Join("t-1")
	for _, p := range []string{`secret, not json`, `{"tenant_id":""}`} {
		bus.deliver("catalyst.provision.step", []byte(p))
	}
	bus.deliver("catalyst.provision.failed", []byte(`{"tenant_id":"t-1","timestamp":"not a time"}`))
	if n := strings.Count(buf.String(), "names no Organization"); n != 1 || bus.unread["catalyst.provision.step"] != 2 || strings.Contains(buf.String(), "secret") {
		t.Fatalf("2 unreadable events: %d lines, counted %d; want 1 line, 2, no payload:\n%s", n, bus.unread["catalyst.provision.step"], buf.String())
	}
	if len(sig) != 1 {
		t.Fatal("an event with tenant_id t-1 and an unreadable timestamp did not signal its stream")
	}
}

func until(t *testing.T, what string, fn func() bool) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); !fn(); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("not within 10 s: %s", what)
		}
	}
}
