package main

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/openova-io/openova/core/cmd/access-session-agent/internal/handshake"
	"github.com/openova-io/openova/core/cmd/access-session-agent/internal/shipper"
)

const uid = "5b0f6f0e-6f1e-4c58-9d0c-0d6b1f1f3a11"

// args are the parameter names the fake guacd asks for, in its order.
var args = []string{"VERSION_1_5_0", "hostname", "port", "namespace", "pod", "container", "exec-command", "use-ssl",
	"client-cert", "client-key", "ca-cert", "recording-path", "recording-name", "create-recording-path", "recording-include-keys",
	"typescript-path", "typescript-name", "create-typescript-path", "disable-copy", "disable-paste", "read-only"}

// recordedFiles is what the fake guacd writes into the recording folder.
var recordedFiles = map[string]string{
	"screen-1":            strings.Repeat("4.sync,13.1763647391000;", 9),
	"typescript-1":        strings.Repeat("$ ls -la\r\ntotal 0\r\n", 4),
	"typescript-1.timing": "0.104 9\n0.051 9\n0.230 9\n0.012 9\n",
}

type world struct {
	dir, rec, creds, certPEM string
	connects                 chan []string
	keys                     chan string
	mu                       sync.Mutex
	grew                     *sync.Cond // on mu, at each call to the ingest
	calls                    []call
	ingest                   *httptest.Server
	guacd                    net.Listener
	clock                    *testClock
}

type call struct{ method, path, sum, body string }

// testClock is the agent's clock in the tests: each wait the agent starts is
// sent on waits, in the order it starts them, and ends only when the test
// fires it.
type testClock struct{ waits chan testWait }

type testWait struct {
	d time.Duration
	c chan time.Time
}

func (k *testClock) after(d time.Duration) <-chan time.Time {
	w := testWait{d, make(chan time.Time, 1)}
	k.waits <- w
	return w.c
}

// next returns the next wait the agent starts, which lasts d.
func (k *testClock) next(t *testing.T, d time.Duration) testWait {
	t.Helper()
	if w := <-k.waits; w.d == d {
		return w
	} else {
		t.Fatalf("the agent waits %s, want %s", w.d, d)
	}
	return testWait{}
}

func (w testWait) fire() { w.c <- time.Time{} }

// newWorld starts a fake guacd that answers the handshake, writes the
// recording files, takes one instruction and ends the connection; and a fake
// ingest that takes every request.
func newWorld(t *testing.T, chunkBytes int) *world {
	t.Helper()
	w := &world{dir: t.TempDir(), connects: make(chan []string, 1), keys: make(chan string, 1), clock: &testClock{waits: make(chan testWait, 1024)}}
	w.grew = sync.NewCond(&w.mu)
	w.rec, w.creds = filepath.Join(w.dir, "rec"), filepath.Join(w.dir, "creds")
	for _, d := range []string{w.rec, w.creds} {
		if err := os.Mkdir(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tpl := &x509.Certificate{SerialNumber: big.NewInt(0x0a0b), Subject: pkix.Name{CommonName: "session-" + uid},
		NotBefore: time.Now().Add(-time.Minute), NotAfter: time.Now().Add(5 * time.Minute)}
	der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	w.certPEM = string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
	for name, text := range map[string]string{"exec-cert": w.certPEM, "exec-key": "KEY\n", "exec-ca": "CA\n"} {
		w.write(t, filepath.Join(w.creds, name), text)
	}
	w.ingest = httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		w.mu.Lock()
		w.calls = append(w.calls, call{r.Method, r.URL.Path, r.Header.Get("X-Chunk-SHA256"), string(b)})
		w.grew.Broadcast()
		w.mu.Unlock()
		rw.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(w.ingest.Close)
	if w.guacd, err = net.Listen("tcp", "127.0.0.1:0"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = w.guacd.Close() })
	go func() {
		for {
			c, err := w.guacd.Accept()
			if err != nil {
				return
			}
			go w.serve(t, c)
		}
	}()
	cfg := map[string]any{"schema": "openova.io/access-session-config/v1", "sessionUID": uid, "kind": "pod",
		"subject": "jane.roe@example.org", "protocol": "kubernetes",
		"params": map[string]string{"hostname": "k8s-ws-proxy.catalyst-system.svc.cluster.local", "port": "8443", "use-ssl": "true",
			"namespace": "acme", "pod": "web-0", "container": "main", "exec-command": "/bin/sh"},
		"paramFiles": map[string]string{"client-cert": "exec-cert", "client-key": "exec-key", "ca-cert": "exec-ca"},
		"controls":   map[string]bool{"keystrokes": false, "clipboardCopy": false, "clipboardPaste": true},
		"terminal":   true, "ingest": w.ingest.URL, "chunkBytes": chunkBytes, "chunkSeconds": map[bool]int{true: 1, false: 0}[chunkBytes > 0]}
	b, _ := json.Marshal(cfg)
	w.write(t, filepath.Join(w.dir, "config.json"), string(b))
	return w
}

func (w *world) write(t *testing.T, path, text string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}

// serve plays guacd on one connection. A connection that sends nothing (the
// agent's check that guacd listens) is closed.
func (w *world) serve(t *testing.T, c net.Conn) {
	defer func() { _ = c.Close() }()
	r := handshake.NewReader(c)
	for {
		_, el, err := r.Next(true)
		if err != nil {
			return
		}
		switch el[0] {
		case "select":
			_, _ = io.WriteString(c, handshake.Encode(append([]string{"args"}, args...)...))
		case "connect":
			w.connects <- el[1:]
			for name, text := range recordedFiles { // guacd creates the files at connect, as spike ACC-020 item (e) saw
				w.write(t, filepath.Join(w.rec, name), text[:len(text)/2])
			}
			_, _ = io.WriteString(c, "5.ready,4.$abc;4.sync,1.1;")
		case "key":
			w.keys <- handshake.Encode(el...)
			for name, text := range recordedFiles {
				f, err := os.OpenFile(filepath.Clean(filepath.Join(w.rec, name)), os.O_APPEND|os.O_WRONLY, 0o600)
				if err == nil {
					_, _ = f.WriteString(text[len(text)/2:])
					_ = f.Close()
				}
			}
			return // guacd ends the connection: the shell exited
		}
	}
}

func (w *world) seen() []call {
	w.mu.Lock()
	defer w.mu.Unlock()
	return slices.Clone(w.calls)
}

func (w *world) run(t *testing.T) (net.Listener, <-chan int) {
	t.Helper()
	return w.runWith(t, context.Background(), func(*options) {})
}

// runWith runs the agent until ctx ends, with the options more changes.
func (w *world) runWith(t *testing.T, ctx context.Context, more func(*options)) (net.Listener, <-chan int) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	o := options{config: filepath.Join(w.dir, "config.json"), guacd: w.guacd.Addr().String(),
		rec: w.rec, creds: w.creds, listeners: []net.Listener{ln}, pause: 10 * time.Millisecond, giveUp: 2 * time.Second, settle: 100 * time.Millisecond,
		after: w.clock.after, used: func() (float64, error) { return 0.1, nil }, log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	more(&o)
	code := make(chan int, 1)
	go func() { code <- run(ctx, o) }()
	return ln, code
}

// session opens the tunnel, wants guacd's first instruction after ready,
// types one key and reads until guacd's end closes the socket.
func (w *world) session(t *testing.T, ln net.Listener) {
	t.Helper()
	w.waitFor(t, 1)
	ws, _, err := websocket.DefaultDialer.Dial("ws://"+ln.Addr().String()+"/tunnel?width=1024&height=768&dpi=96&timezone=UTC",
		http.Header{"X-Access-Session-UID": {uid}})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ws.Close() }()
	if _, msg, err := ws.ReadMessage(); err != nil || string(msg) != "4.sync,1.1;" {
		t.Fatalf("the first message is %q (%v), want guacd's first instruction after ready", msg, err)
	}
	if err := ws.WriteMessage(websocket.TextMessage, []byte("3.key,5.65293,1.1;")); err != nil {
		t.Fatal(err)
	}
	if got := <-w.keys; got != "3.key,5.65293,1.1;" {
		t.Fatalf("guacd got %q", got)
	}
	for {
		if _, _, err := ws.ReadMessage(); err != nil {
			return
		}
	}
}

// exitCode is the agent's exit code; the test binary's timeout bounds the
// wait.
func exitCode(t *testing.T, code <-chan int) int {
	t.Helper()
	return <-code
}

// TestChain runs handshake, relay and shipper against the fake guacd and the
// fake ingest: ready first, then the chunks whose bytes are the files guacd
// wrote, in order and with their digests (the chain's inputs), then closed
// with reason user and the number, the bytes and the chain of each stream.
func TestChain(t *testing.T) {
	w := newWorld(t, 64)
	ln, code := w.run(t)
	w.session(t, ln)
	if c := exitCode(t, code); c != 0 {
		t.Fatalf("exit code %d", c)
	}
	want := []string{"VERSION_1_5_0", "k8s-ws-proxy.catalyst-system.svc.cluster.local", "8443", "acme", "web-0", "main", "/bin/sh", "true",
		strings.TrimSuffix(w.certPEM, "\n"), "KEY", "CA", "/rec", "screen-1", "true", "false", "/rec", "typescript-1", "true", "true", "false", ""}
	if got := <-w.connects; !slices.Equal(got, want) {
		t.Fatalf("connect sent\n%q\nwant\n%q", got, want)
	}
	calls, base := w.seen(), "/internal/v1/sessions/"+uid
	if first := calls[0]; first != (call{"POST", base + "/ready", "", `{"credentialID":"0a:0b"}`}) {
		t.Fatalf("the first call is %+v, want ready with the certificate's serial", first)
	}
	var closed struct {
		Reason  string
		Streams []shipper.Stream
	}
	if last := calls[len(calls)-1]; last.path != base+"/closed" || json.Unmarshal([]byte(last.body), &closed) != nil || closed.Reason != "user" || len(closed.Streams) != 3 {
		t.Fatalf("the last call is %+v, want closed with reason user and three streams", last)
	}
	streams := map[string]string{"screen-1": "screen-1", "typescript-1": "typescript-1", "typescript-timing-1": "typescript-1.timing"}
	for stream, file := range streams {
		var joined strings.Builder
		n := 0
		chain := sha256.Sum256([]byte("openova-access-recording-v1\n" + uid + "\n" + stream))
		for _, c := range calls[1 : len(calls)-1] {
			seq, ok := strings.CutPrefix(c.path, base+"/streams/"+stream+"/chunks/")
			if !ok {
				continue
			}
			n++
			sum := sha256.Sum256([]byte(c.body))
			if c.method != "PUT" || seq != strconv.Itoa(n) || c.sum != hex.EncodeToString(sum[:]) || len(c.body) > 64 || len(c.body) == 0 {
				t.Fatalf("chunk %d of %s: %s %s, digest %s, %d bytes", n, stream, c.method, c.path, c.sum, len(c.body))
			}
			joined.WriteString(c.body)
			chain = sha256.Sum256(append(chain[:], sum[:]...))
		}
		if want := (shipper.Stream{Name: stream, Chunks: int64(n), Bytes: int64(joined.Len()), Chain: hex.EncodeToString(chain[:])}); !slices.Contains(closed.Streams, want) {
			t.Fatalf("closed states %+v, want %+v among them", closed.Streams, want)
		}
		if joined.String() != recordedFiles[file] {
			t.Fatalf("stream %s shipped %q, want the file %s, %q", stream, joined.String(), file, recordedFiles[file])
		}
	}
}

// TestRecordingOff: with chunkBytes 0 the handshake sends no recording or
// typescript parameter and nothing is shipped.
func TestRecordingOff(t *testing.T) {
	w := newWorld(t, 0)
	ln, code := w.run(t)
	w.session(t, ln)
	if c := exitCode(t, code); c != 0 {
		t.Fatalf("exit code %d", c)
	}
	got := <-w.connects
	if want := []string{"", "", "", "", "", "", "", "true", "false", ""}; !slices.Equal(got[11:], want) {
		t.Fatalf("the recording parameters are %q, want %q", got[11:], want)
	}
	calls := w.seen()
	if len(calls) != 2 || !strings.HasSuffix(calls[0].path, "/ready") || calls[1].body != `{"reason":"user"}` {
		t.Fatalf("the calls are %+v, want ready and closed only", calls)
	}
}

// dbUser is the database user the binder issued, the credential identifier
// of a session of kind database.
const dbUser, dbAccessor = "v-session-ro-abc", "Xy7.ab-3"

// newDatabaseWorld is newWorld for a session of kind database, recording off.
func newDatabaseWorld(t *testing.T) *world {
	t.Helper()
	w := newKindWorld(t, "database")
	w.write(t, filepath.Join(w.creds, "db-username"), dbUser+"\n")
	w.write(t, filepath.Join(w.creds, "db-accessor"), dbAccessor+"\n")
	return w
}

// newKindWorld is newWorld for a session of the given kind, recording off.
func newKindWorld(t *testing.T, kind string) *world {
	t.Helper()
	w := newWorld(t, 0)
	path := filepath.Join(w.dir, "config.json")
	b, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		t.Fatal(err)
	}
	var cfg map[string]any
	if err := json.Unmarshal(b, &cfg); err != nil {
		t.Fatal(err)
	}
	cfg["kind"] = kind
	if b, err = json.Marshal(cfg); err != nil {
		t.Fatal(err)
	}
	w.write(t, path, string(b))
	return w
}

// screen plays Xvnc on the loopback: every connection it accepts gets say
// (none: it is closed at once), and a connection greeted with the RFB
// protocol's greeting is held and sent on held.
type screen struct {
	ln   net.Listener
	say  atomic.Value
	held chan net.Conn
}

// bound is the start's bound in the tests; the test fires it.
const bound = 30 * time.Second

const rfb = "RFB 003.008\n"

func newScreen(t *testing.T, say string) *screen {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s := &screen{ln: ln, held: make(chan net.Conn, 64)}
	s.say.Store(say)
	var mu sync.Mutex
	var all []net.Conn
	t.Cleanup(func() {
		_ = ln.Close()
		mu.Lock()
		defer mu.Unlock()
		for _, c := range all {
			_ = c.Close()
		}
	})
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			all = append(all, c)
			mu.Unlock()
			say, _ := s.say.Load().(string)
			if say == "" {
				_ = c.Close()
				continue
			}
			if _, err := c.Write([]byte(say)); err == nil && say == rfb {
				select {
				case s.held <- c:
				default:
				}
			}
		}
	}()
	return s
}

// heldConn returns the next connection the agent holds to the screen.
func (s *screen) heldConn(t *testing.T) net.Conn {
	t.Helper()
	return <-s.held
}

// TestWebNotReadyUntilTheDisplayAnswers: guacd accepts from the start, but a
// session of kind web posts nothing while the display closes every connection
// or greets with something other than the RFB protocol, and posts ready with
// the session's uid once the display greets with it.
func TestWebNotReadyUntilTheDisplayAnswers(t *testing.T) {
	for _, n := range []struct{ name, say string }{{"silent", ""}, {"not-rfb", "SSH-2.0-Go\r\n"}} {
		t.Run(n.name, func(t *testing.T) {
			w := newKindWorld(t, "web")
			s := newScreen(t, n.say)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			_, code := w.runWith(t, ctx, func(o *options) { o.display, o.start = s.ln.Addr().String(), bound })
			k := w.clock
			k.next(t, bound)
			for range 3 {
				k.next(t, greetingWait) // the display's answer comes first
				k.next(t, retryWait).fire()
			}
			k.next(t, greetingWait)
			again := k.next(t, retryWait)
			if calls := w.seen(); len(calls) != 0 {
				t.Fatalf("with the display not answering the agent called %+v; want nothing", calls)
			}
			s.say.Store(rfb)
			again.fire()
			k.next(t, greetingWait)
			if first := w.waitFor(t, 1)[0]; first != (call{"POST", "/internal/v1/sessions/" + uid + "/ready", "", `{"credentialID":"` + uid + `"}`}) {
				t.Fatalf("the first call is %+v, want ready with the session's uid", first)
			}
			cancel()
			if c := exitCode(t, code); c != 0 {
				t.Fatalf("exit code %d", c)
			}
			if calls := w.seen(); len(calls) != 2 || calls[1].body != `{"reason":"operator"}` {
				t.Fatalf("the calls are %+v, want ready and closed with reason operator", calls)
			}
		})
	}
}

// TestWebStartFailsWhenTheDisplayNeverAnswers: a display that refuses, or
// accepts and does not greet within greetingWait, is asked again retryWait
// later, and the end of the start's bound ends the session with start-failed,
// never ready.
func TestWebStartFailsWhenTheDisplayNeverAnswers(t *testing.T) {
	for _, n := range []string{"refused", "mute"} {
		t.Run(n, func(t *testing.T) {
			w := newKindWorld(t, "web")
			addr := freeAddr(t)
			if n == "mute" {
				addr = listen(t, "127.0.0.1:0").ln.Addr().String()
			}
			_, code := w.runWith(t, context.Background(), func(o *options) { o.display, o.start = addr, bound })
			k := w.clock
			start := k.next(t, bound)
			if n == "mute" {
				k.next(t, greetingWait).fire()
				k.next(t, retryWait).fire()
				k.next(t, greetingWait)
			} else {
				k.next(t, retryWait)
			}
			start.fire()
			if c := exitCode(t, code); c != 0 {
				t.Fatalf("exit code %d", c)
			}
			if calls := w.seen(); len(calls) != 1 || calls[0].body != `{"reason":"start-failed"}` {
				t.Fatalf("the calls are %+v, want closed with reason start-failed only", calls)
			}
		})
	}
}

// TestWebBrowserEndEndsSession: when the browser ends, xinit stops the
// display: the connection the agent holds closes, the display no longer
// answers, and the session ends with browser-ended.
func TestWebBrowserEndEndsSession(t *testing.T) {
	w := newKindWorld(t, "web")
	s := newScreen(t, rfb)
	_, code := w.runWith(t, context.Background(), func(o *options) { o.display, o.start = s.ln.Addr().String(), bound })
	k := w.clock
	k.next(t, bound)
	k.next(t, greetingWait)
	if first := w.waitFor(t, 1)[0]; !strings.HasSuffix(first.path, "/ready") {
		t.Fatalf("the first call is %+v, want ready", first)
	}
	_ = s.ln.Close()
	_ = s.heldConn(t).Close()
	k.next(t, 100*time.Millisecond).fire() // the settle time
	if c := exitCode(t, code); c != 0 {
		t.Fatalf("exit code %d", c)
	}
	if calls := w.seen(); len(calls) != 2 || calls[1].body != `{"reason":"browser-ended"}` {
		t.Fatalf("the calls are %+v, want ready and closed with reason browser-ended", calls)
	}
}

// TestWebDisplayClosingItsClientIsHeldAgain: a display that closes the
// agent's connection while it still answers (Xvnc letting a new client in)
// is held again, and the session goes on until the controller ends it.
func TestWebDisplayClosingItsClientIsHeldAgain(t *testing.T) {
	w := newKindWorld(t, "web")
	s := newScreen(t, rfb)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	_, code := w.runWith(t, ctx, func(o *options) { o.display, o.start = s.ln.Addr().String(), bound })
	k := w.clock
	k.next(t, bound)
	k.next(t, greetingWait)
	if first := w.waitFor(t, 1)[0]; !strings.HasSuffix(first.path, "/ready") {
		t.Fatalf("the first call is %+v, want ready", first)
	}
	_ = s.heldConn(t).Close()
	k.next(t, 100*time.Millisecond).fire() // the settle time
	k.next(t, greetingWait)
	// the agent holds the new connection: its close is watched in turn
	_ = s.heldConn(t).Close()
	k.next(t, 100*time.Millisecond)
	if calls := w.seen(); len(calls) != 1 {
		t.Fatalf("the calls are %+v, want ready alone while the display answers", calls)
	}
	cancel()
	if c := exitCode(t, code); c != 0 {
		t.Fatalf("exit code %d", c)
	}
	if calls := w.seen(); len(calls) != 2 || calls[1].body != `{"reason":"operator"}` {
		t.Fatalf("the calls are %+v, want ready and closed with reason operator", calls)
	}
}

// endpoint plays PgBouncer or the tool's process: it accepts every
// connection and holds it until the test closes it.
type endpoint struct {
	ln    net.Listener
	conns chan net.Conn
}

func listen(t *testing.T, addr string) *endpoint {
	t.Helper()
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	e := &endpoint{ln: ln, conns: make(chan net.Conn, 8)}
	t.Cleanup(func() {
		_ = ln.Close()
		for {
			select {
			case c := <-e.conns:
				_ = c.Close()
			default:
				return
			}
		}
	})
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			e.conns <- c
		}
	}()
	return e
}

// held returns the connection the agent holds to e.
func (e *endpoint) held(t *testing.T) net.Conn {
	t.Helper()
	return <-e.conns
}

// freeAddr is a loopback address on which nothing listens.
func freeAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	return addr
}

// waitFor waits for n calls to the ingest; the test binary's timeout bounds
// the wait.
func (w *world) waitFor(t *testing.T, n int) []call {
	t.Helper()
	w.mu.Lock()
	defer w.mu.Unlock()
	for len(w.calls) < n {
		w.grew.Wait()
	}
	return slices.Clone(w.calls)
}

// TestWebWaitsByValue: the tests above step the injected clock by greetingWait
// and retryWait themselves, so they hold whatever the constants are; this one
// holds their values, the display's 2 seconds to greet and the 200
// milliseconds before it is asked again.
func TestWebWaitsByValue(t *testing.T) {
	if greetingWait != 2*time.Second || retryWait != 200*time.Millisecond {
		t.Fatalf("greetingWait %v and retryWait %v, want 2s and 200ms", greetingWait, retryWait)
	}
}

func TestBoundedCancelsWithDeadlineExceeded(t *testing.T) {
	ch := make(chan time.Time)
	ctx, cancel := bounded(context.Background(), func(time.Duration) <-chan time.Time { return ch }, time.Second)
	defer cancel()
	close(ch)
	<-ctx.Done()
	if !errors.Is(context.Cause(ctx), context.DeadlineExceeded) {
		t.Fatalf("cause is %v, want context.DeadlineExceeded", context.Cause(ctx))
	}
}

// TestDatabaseNotReadyWhilePoolerOrToolRefuses: guacd accepts from the start,
// but a session of kind database posts nothing while PgBouncer (or the tool)
// does not accept, and posts ready with the database user once it does.
func TestDatabaseNotReadyWhilePoolerOrToolRefuses(t *testing.T) {
	for _, late := range []string{"pooler", "tool"} {
		t.Run(late, func(t *testing.T) {
			w := newDatabaseWorld(t)
			addr := map[string]string{"pooler": freeAddr(t), "tool": freeAddr(t)}
			for n, a := range addr {
				if n != late {
					listen(t, a)
				}
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			_, code := w.runWith(t, ctx, func(o *options) { o.pooler, o.tool, o.start = addr["pooler"], addr["tool"], bound })
			k := w.clock
			k.next(t, bound)
			for range 3 {
				k.next(t, retryWait).fire()
			}
			again := k.next(t, retryWait)
			if calls := w.seen(); len(calls) != 0 {
				t.Fatalf("with the %s not accepting the agent called %+v; want nothing", late, calls)
			}
			listen(t, addr[late])
			again.fire()
			base := "/internal/v1/sessions/" + uid
			if first := w.waitFor(t, 1)[0]; first != (call{"POST", base + "/ready", "", `{"credentialID":"` + dbUser + `","tokenAccessor":"` + dbAccessor + `"}`}) {
				t.Fatalf("the first call is %+v, want ready with the database user", first)
			}
			cancel()
			if c := exitCode(t, code); c != 0 {
				t.Fatalf("exit code %d", c)
			}
			if calls := w.seen(); len(calls) != 2 || calls[1].body != `{"reason":"operator","tokenAccessor":"`+dbAccessor+`"}` {
				t.Fatalf("the calls are %+v, want ready and closed with reason operator", calls)
			}
		})
	}
}

// TestDatabaseStartFailsWhenPoolerNeverAccepts: a start that does not
// complete within its bound ends the session with start-failed, never ready.
func TestDatabaseStartFailsWhenPoolerNeverAccepts(t *testing.T) {
	w := newDatabaseWorld(t)
	tool := listen(t, "127.0.0.1:0")
	_, code := w.runWith(t, context.Background(), func(o *options) {
		o.pooler, o.tool, o.start = freeAddr(t), tool.ln.Addr().String(), bound
	})
	start := w.clock.next(t, bound)
	w.clock.next(t, retryWait)
	start.fire()
	if c := exitCode(t, code); c != 0 {
		t.Fatalf("exit code %d", c)
	}
	if calls := w.seen(); len(calls) != 1 || calls[0].body != `{"reason":"start-failed","tokenAccessor":"`+dbAccessor+`"}` {
		t.Fatalf("the calls are %+v, want closed with reason start-failed only", calls)
	}
}

// TestDatabaseReadyWhenPoolerAndToolAccept: with both up the session is
// ready, and a pod stopped as a whole (SIGTERM while PgBouncer's connection
// closes) ends with the controller's reason, operator.
func TestDatabaseReadyWhenPoolerAndToolAccept(t *testing.T) {
	w := newDatabaseWorld(t)
	pooler, tool := listen(t, "127.0.0.1:0"), listen(t, "127.0.0.1:0")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	_, code := w.runWith(t, ctx, func(o *options) {
		o.pooler, o.tool, o.start = pooler.ln.Addr().String(), tool.ln.Addr().String(), bound
	})
	w.clock.next(t, bound)
	if first := w.waitFor(t, 1)[0]; first.path != "/internal/v1/sessions/"+uid+"/ready" || first.body != `{"credentialID":"`+dbUser+`","tokenAccessor":"`+dbAccessor+`"}` {
		t.Fatalf("the first call is %+v, want ready with the database user", first)
	}
	_ = pooler.held(t).Close()
	w.clock.next(t, 100*time.Millisecond) // the settle time, which the SIGTERM ends first
	cancel()
	if c := exitCode(t, code); c != 0 {
		t.Fatalf("exit code %d", c)
	}
	if calls := w.seen(); len(calls) != 2 || calls[1].body != `{"reason":"operator","tokenAccessor":"`+dbAccessor+`"}` {
		t.Fatalf("the calls are %+v, want ready and closed with reason operator", calls)
	}
}

// TestDatabaseEndOfPoolerOrToolEndsSession: when db-proxy's PgBouncer or the
// tool's process ends, the connection the agent holds closes and the session
// ends with pooler-ended or tool-ended.
func TestDatabaseEndOfPoolerOrToolEndsSession(t *testing.T) {
	for _, n := range []struct{ name, reason string }{{"pooler", "pooler-ended"}, {"tool", "tool-ended"}} {
		t.Run(n.name, func(t *testing.T) {
			w := newDatabaseWorld(t)
			ep := map[string]*endpoint{"pooler": listen(t, "127.0.0.1:0"), "tool": listen(t, "127.0.0.1:0")}
			_, code := w.runWith(t, context.Background(), func(o *options) {
				o.pooler, o.tool, o.start = ep["pooler"].ln.Addr().String(), ep["tool"].ln.Addr().String(), bound
			})
			w.clock.next(t, bound)
			if first := w.waitFor(t, 1)[0]; !strings.HasSuffix(first.path, "/ready") {
				t.Fatalf("the first call is %+v, want ready", first)
			}
			_ = ep[n.name].held(t).Close()
			w.clock.next(t, 100*time.Millisecond).fire() // the settle time
			if c := exitCode(t, code); c != 0 {
				t.Fatalf("exit code %d", c)
			}
			if calls := w.seen(); len(calls) != 2 || calls[1].body != `{"reason":"`+n.reason+`","tokenAccessor":"`+dbAccessor+`"}` {
				t.Fatalf("the calls are %+v, want ready and closed with reason %s", calls, n.reason)
			}
		})
	}
}

func TestBadConfigurationExits78(t *testing.T) {
	w := newWorld(t, 0)
	w.write(t, filepath.Join(w.dir, "config.json"), `{"schema": "openova.io/access-session-config/v1"}`)
	_, code := w.run(t)
	if c := exitCode(t, code); c != exitConfig {
		t.Fatalf("exit code %d, want %d", c, exitConfig)
	}
	if calls := w.seen(); len(calls) != 0 {
		t.Fatalf("an agent without a configuration called %+v", calls)
	}
}
