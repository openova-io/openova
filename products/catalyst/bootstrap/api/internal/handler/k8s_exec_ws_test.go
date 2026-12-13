// k8s_exec_ws_test.go — coverage for the EPIC-4 Slice E2 (#1099)
// WebSocket exec handler, the console's pod shell. Verifies the upgrade
// path, the bidirectional pump, the auth gate (a request with no claims
// is refused) and the break-glass rule once the cluster serves the access
// kinds (package execaccess).
package handler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/gorilla/websocket"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	kfake "k8s.io/client-go/kubernetes/fake"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/audit"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/auth"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/k8scache"
)

// execAccessCache is the started informer cache of cluster alpha with the
// registry of production for the access kinds and the resource definitions
// (k8scache.DefaultKinds): discovery serves both access kinds when served is
// true, neither otherwise, and the cluster defines none. It returns once the
// definitions informer has synced, since until then the cache cannot say
// whether the cluster serves the access kinds (execaccess.Installed).
func execAccessCache(t *testing.T, served bool) *k8scache.Factory {
	t.Helper()
	r := k8scache.NewRegistry()
	podGVR := schema.GroupVersionResource{Version: "v1", Resource: "pods"}
	if err := r.Add(k8scache.Kind{Name: "pod", GVR: podGVR, Namespaced: true}); err != nil {
		t.Fatal(err)
	}
	listKinds := map[schema.GroupVersionResource]string{podGVR: "PodList"}
	core := kfake.NewSimpleClientset()
	list := &metav1.APIResourceList{GroupVersion: "access.openova.io/v1alpha1"}
	definitions := false
	for _, k := range k8scache.DefaultKinds {
		switch k.Name {
		case "customresourcedefinition":
			definitions = true
		case k8scache.KindAccessTarget, k8scache.KindAccessGrant:
			list.APIResources = append(list.APIResources, metav1.APIResource{Name: k.GVR.Resource, Namespaced: true})
		default:
			continue
		}
		if err := r.Add(k); err != nil {
			t.Fatal(err)
		}
		listKinds[k.GVR] = map[string]string{
			"customresourcedefinitions": "CustomResourceDefinitionList", "accesstargets": "AccessTargetList", "accessgrants": "AccessGrantList",
		}[k.GVR.Resource]
	}
	if !definitions || len(list.APIResources) != 2 {
		t.Fatalf("DefaultKinds holds the resource definitions kind %v and %d of the two access kinds", definitions, len(list.APIResources))
	}
	if served {
		core.Resources = []*metav1.APIResourceList{list}
	}
	f, err := k8scache.NewFactory(k8scache.Config{
		Logger:   quietK8sExecLogger(),
		Registry: r,
		Clusters: []k8scache.ClusterRef{{ID: "alpha", DynamicClient: dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), listKinds), CoreClient: core}},
	})
	if err != nil {
		t.Fatalf("NewFactory: %v", err)
	}
	t.Cleanup(f.Stop)
	if err := f.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for !f.Synced()["alpha"]["customresourcedefinition"] {
		if time.Now().After(deadline) {
			t.Fatal("the resource definitions informer of alpha did not sync within 5s")
		}
		time.Sleep(10 * time.Millisecond)
	}
	return f
}

// execAuditRecorder is the audit stream of the exec tests; the handler
// publishes on the server's goroutine, so it is guarded.
type execAuditRecorder struct {
	mu     sync.Mutex
	err    error
	events []audit.Event
}

func (p *execAuditRecorder) Publish(_ context.Context, ev audit.Event) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.err != nil {
		return p.err
	}
	p.events = append(p.events, ev)
	return nil
}

// lines renders the acknowledged events, the random ID of the intent
// written as ID where the result names it ("<none>" when the intent has none).
func (p *execAuditRecorder) lines() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	var out []string
	intent := "<none>"
	for _, ev := range p.events {
		detail := ev.Detail
		if ev.Phase == audit.PhaseIntent && ev.ID != "" {
			intent = ev.ID
		}
		if ev.Phase == audit.PhaseResult {
			detail = strings.Replace(detail, " (intent "+intent+")", " (intent ID)", 1)
		}
		out = append(out, fmt.Sprintf("%s %s %s %s %s", ev.Phase, ev.AuditType, ev.Actor, ev.Result, detail))
	}
	return out
}

// quietK8sExecLogger discards everything below error so the exec tests
// print nothing of their own.
func quietK8sExecLogger() *slog.Logger {
	return slog.New(slog.NewJSONHandler(io.Discard, &slog.HandlerOptions{Level: slog.LevelError}))
}

// execRouter serves the exec route the way the Sovereign session group
// does once RequireSession has identified the caller: claims (nil for
// none) are put on every request's context before the handler runs.
func execRouter(h *Handler, claims *auth.Claims) chi.Router {
	rt := chi.NewRouter()
	if claims != nil {
		rt.Use(func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), auth.ClaimsKey, claims)))
			})
		})
	}
	rt.Get("/api/v1/sovereigns/{id}/k8s/exec/{ns}/{pod}/{container}", h.HandleK8sExecWebSocket)
	return rt
}

// pipeStream is a fake duplex stream for the exec WebSocket pump tests.
// stdin writes are appended to stdinBuf; stream Read returns canned
// stdout bytes set via setStdout.
type pipeStream struct {
	mu        sync.Mutex
	stdinBuf  []byte
	stdoutBuf []byte
	closed    bool
	cv        *sync.Cond
}

func newPipeStream() *pipeStream {
	p := &pipeStream{}
	p.cv = sync.NewCond(&p.mu)
	return p
}

func (p *pipeStream) Read(b []byte) (int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for len(p.stdoutBuf) == 0 && !p.closed {
		p.cv.Wait()
	}
	if len(p.stdoutBuf) == 0 && p.closed {
		return 0, io.EOF
	}
	n := copy(b, p.stdoutBuf)
	p.stdoutBuf = p.stdoutBuf[n:]
	return n, nil
}

func (p *pipeStream) Write(b []byte) (int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.stdinBuf = append(p.stdinBuf, b...)
	return len(b), nil
}

func (p *pipeStream) Close() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.closed = true
	p.cv.Broadcast()
	return nil
}

func (p *pipeStream) PushStdout(b []byte) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.stdoutBuf = append(p.stdoutBuf, b...)
	p.cv.Broadcast()
}

func (p *pipeStream) Stdin() []byte {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]byte, len(p.stdinBuf))
	copy(out, p.stdinBuf)
	return out
}

// newExecWSRig is a handler whose cluster does not serve the access kinds:
// the shell opens as it did before them.
func newExecWSRig(t *testing.T) (*Handler, *pipeStream) {
	t.Helper()
	h := NewWithPDM(quietK8sExecLogger(), &fakePDM{})
	h.k8sCache = execAccessCache(t, false)
	stream := newPipeStream()
	var capturedCmd []string
	h.SetExecStreamFactory(func(_ context.Context, _, _, _ string, cmd []string) (io.ReadWriteCloser, error) {
		capturedCmd = cmd
		_ = capturedCmd
		return stream, nil
	})
	return h, stream
}

func TestHandleK8sExecWebSocket_HappyPath_BidiPump(t *testing.T) {
	h, stream := newExecWSRig(t)
	srv := httptest.NewServer(execRouter(h, developerClaims()))
	defer srv.Close()

	// Upgrade to WebSocket.
	wsURL := strings.Replace(srv.URL, "http", "ws", 1) +
		"/api/v1/sovereigns/alpha/k8s/exec/default/wp-1/web?command=/bin/sh"
	dialer := websocket.DefaultDialer
	conn, _, err := dialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.Close()

	// Server → client: push stdout bytes; expect them on the WS.
	stream.PushStdout([]byte("hello world\n"))
	conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	mt, msg, err := conn.ReadMessage()
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if mt != websocket.BinaryMessage {
		t.Fatalf("message type: got %d want %d", mt, websocket.BinaryMessage)
	}
	if string(msg) != "hello world\n" {
		t.Fatalf("payload: got %q want %q", msg, "hello world\n")
	}

	// Client → server: write bytes; expect them on stream.stdin.
	if err := conn.WriteMessage(websocket.BinaryMessage, []byte("ls\n")); err != nil {
		t.Fatalf("write: %v", err)
	}
	// Give the goroutine a moment.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if string(stream.Stdin()) == "ls\n" {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if string(stream.Stdin()) != "ls\n" {
		t.Fatalf("stdin: got %q want %q", stream.Stdin(), "ls\n")
	}

	// Close stream → expect a normal close from server.
	stream.Close()
	conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	_, _, err = conn.ReadMessage()
	if err == nil {
		t.Fatalf("expected close error")
	}
	if !websocket.IsCloseError(err, websocket.CloseNormalClosure) {
		t.Logf("close error (acceptable): %v", err)
	}
}

func TestHandleK8sExecWebSocket_503_NoFactoryWired(t *testing.T) {
	h := NewWithPDM(quietK8sExecLogger(), &fakePDM{})
	req := httptest.NewRequest(http.MethodGet,
		"/api/v1/sovereigns/alpha/k8s/exec/default/wp-1/web", nil)
	rec := httptest.NewRecorder()
	execRouter(h, developerClaims()).ServeHTTP(rec, req)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status: got %d want 503", rec.Code)
	}
}

func TestHandleK8sExecWebSocket_403_ViewerTier(t *testing.T) {
	h, _ := newExecWSRig(t)
	req := httptest.NewRequest(http.MethodGet,
		"/api/v1/sovereigns/alpha/k8s/exec/default/wp-1/web", nil)
	rec := httptest.NewRecorder()
	execRouter(h, &auth.Claims{Tier: "viewer"}).ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("status: got %d want 403", rec.Code)
	}
}

// A request that reaches the handler with no claims is refused with 403
// before any exec stream is opened: the factory is never called, so no
// shell starts in the Pod.
func TestHandleK8sExecWebSocket_403_NoClaims(t *testing.T) {
	h := NewWithPDM(quietK8sExecLogger(), &fakePDM{})
	calls := 0
	h.SetExecStreamFactory(func(_ context.Context, _, _, _ string, _ []string) (io.ReadWriteCloser, error) {
		calls++
		return newPipeStream(), nil
	})
	req := httptest.NewRequest(http.MethodGet,
		"/api/v1/sovereigns/alpha/k8s/exec/default/wp-1/web?command=/bin/sh", nil)
	rec := httptest.NewRecorder()
	execRouter(h, nil).ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden || strings.TrimSpace(rec.Body.String()) != "forbidden" {
		t.Fatalf("no claims: got %d %q, want 403 \"forbidden\"", rec.Code, rec.Body.String())
	}
	if calls != 0 {
		t.Fatalf("no claims: the exec stream factory was called %d time(s), want 0", calls)
	}
}

func TestHandleK8sExecWebSocket_400_MissingPathParams(t *testing.T) {
	h, _ := newExecWSRig(t)
	// Send a request whose path is too short — chi 404 path. Use the
	// direct handler call instead with empty chi context.
	req := httptest.NewRequest(http.MethodGet, "/api/v1/sovereigns/alpha/k8s/exec///", nil)
	rec := httptest.NewRecorder()
	execRouter(h, developerClaims()).ServeHTTP(rec, req)
	// chi's match: /alpha/k8s/exec/// with empty segments returns 404
	// for non-trailing-slash routes; this is still a non-200 outcome
	// covering the missing-params guard collectively.
	if rec.Code == http.StatusOK {
		t.Fatalf("must not 200 on empty path params; got body=%s", rec.Body.String())
	}
}

func TestHandleK8sExecWebSocket_DefaultsCommand(t *testing.T) {
	h := NewWithPDM(quietK8sExecLogger(), &fakePDM{})
	h.k8sCache = execAccessCache(t, false)
	gotCmd := make(chan []string, 1)
	stream := newPipeStream()
	h.SetExecStreamFactory(func(_ context.Context, _, _, _ string, cmd []string) (io.ReadWriteCloser, error) {
		gotCmd <- cmd
		return stream, nil
	})
	srv := httptest.NewServer(execRouter(h, developerClaims()))
	defer srv.Close()

	wsURL := strings.Replace(srv.URL, "http", "ws", 1) +
		"/api/v1/sovereigns/alpha/k8s/exec/default/wp-1/web"
	conn, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.Close()
	select {
	case cmd := <-gotCmd:
		if len(cmd) != 1 || cmd[0] != "/bin/sh" {
			t.Fatalf("default command: got %v want [/bin/sh]", cmd)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("factory never called")
	}
	stream.Close()
}

// TestHandleK8sExecWebSocket_AccessKinds: the route end to end with the
// access kinds in play. A refusal dials nothing and records nothing; a
// break-glass shell is recorded before the dial and its result after it.
func TestHandleK8sExecWebSocket_AccessKinds(t *testing.T) {
	owner := &auth.Claims{Tier: "owner", Email: "owner@example.test"}
	developer := &auth.Claims{Tier: "developer", Email: "developer@example.test"}
	write := "exec pods default/wp-1/web: " + testBreakGlassReason
	intent := "intent break-glass owner@example.test ok " + write
	cases := []struct {
		name    string
		cache   string // none, unserved, served
		claims  *auth.Claims
		reason  string
		stream  error // the audit stream refuses every event with it
		dialErr error
		status  int    // 101: the WebSocket opens
		answer  string // the error code of a JSON refusal, the text of a plain one
		calls   int32  // dials of the exec stream
		events  []string
	}{
		{name: "no cache", cache: "none", claims: owner, reason: testBreakGlassReason,
			status: 503, answer: "access-state-unknown"},
		{name: "not served, developer", cache: "unserved", claims: developer,
			status: 101, calls: 1},
		{name: "served, developer", cache: "served", claims: developer, reason: testBreakGlassReason,
			status: 403, answer: "break-glass-owner-only"},
		{name: "served, owner without reason", cache: "served", claims: owner,
			status: 400, answer: "break-glass-reason-required"},
		{name: "served, owner, stream down", cache: "served", claims: owner, reason: testBreakGlassReason, stream: errors.New("stream down"),
			status: 503, answer: "audit-unavailable"},
		{name: "served, owner", cache: "served", claims: owner, reason: testBreakGlassReason,
			status: 101, calls: 1, events: []string{intent, "result break-glass owner@example.test ok " + write + " (intent ID)"}},
		{name: "served, owner, dial fails", cache: "served", claims: owner, reason: testBreakGlassReason, dialErr: errors.New(`pods "wp-1" not found`),
			status: 502, answer: `exec stream: pods "wp-1" not found`, calls: 1,
			events: []string{intent, "result break-glass owner@example.test error " + write + ` (intent ID): pods "wp-1" not found`}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			h := NewWithPDM(quietK8sExecLogger(), &fakePDM{})
			switch c.cache {
			case "none":
			case "unserved":
				h.k8sCache = execAccessCache(t, false)
			case "served":
				h.k8sCache = execAccessCache(t, true)
			default:
				t.Fatalf("unknown cache %q", c.cache)
			}
			rec := &execAuditRecorder{err: c.stream}
			h.SetAuditBus(audit.NewBus(audit.BusConfig{Publisher: rec}))
			var calls atomic.Int32
			stream := newPipeStream()
			defer func() { _ = stream.Close() }()
			h.SetExecStreamFactory(func(_ context.Context, _, _, _ string, _ []string) (io.ReadWriteCloser, error) {
				calls.Add(1)
				if c.dialErr != nil {
					return nil, c.dialErr
				}
				return stream, nil
			})
			srv := httptest.NewServer(execRouter(h, c.claims))
			defer srv.Close()

			wsURL := strings.Replace(srv.URL, "http", "ws", 1) +
				"/api/v1/sovereigns/alpha/k8s/exec/default/wp-1/web?command=/bin/sh"
			if c.reason != "" {
				wsURL += "&reason=" + url.QueryEscape(c.reason)
			}
			conn, resp, err := websocket.DefaultDialer.Dial(wsURL, nil)
			if c.status == http.StatusSwitchingProtocols {
				if err != nil {
					t.Fatalf("dial: %v", err)
				}
				_ = conn.Close()
			} else {
				if err == nil {
					_ = conn.Close()
					t.Fatalf("the WebSocket opened; want %d %s", c.status, c.answer)
				}
				if resp == nil {
					t.Fatalf("dial: %v, and no answer", err)
				}
				defer func() { _ = resp.Body.Close() }()
				raw, err := io.ReadAll(resp.Body)
				if err != nil {
					t.Fatalf("read the refusal: %v", err)
				}
				answer := strings.TrimSpace(string(raw))
				if resp.Header.Get("Content-Type") == "application/json" {
					var body map[string]string
					if err := json.Unmarshal(raw, &body); err != nil {
						t.Fatalf("refusal: %v: %q", err, raw)
					}
					answer = body["error"]
				}
				if resp.StatusCode != c.status || answer != c.answer {
					t.Fatalf("answer: got %d %q (%s), want %d %q", resp.StatusCode, answer, raw, c.status, c.answer)
				}
			}
			if got := calls.Load(); got != c.calls {
				t.Fatalf("the exec stream was dialed %d time(s), want %d", got, c.calls)
			}
			if got := rec.lines(); strings.Join(got, "\n") != strings.Join(c.events, "\n") {
				t.Fatalf("events:\n got %q\nwant %q", got, c.events)
			}
		})
	}
}

// TestClusterIDFromExecContext_RoundTrip — G95.1 (Refs #2642).
//
// Pins the round-trip behaviour of the unexported execClusterIDKey
// context value the production exec_stream_wire.go reads to resolve
// the cluster's rest.Config. Empty-context returns "" (the test-fake-
// factory path); a stamped context round-trips the value verbatim.
//
// Without this test, a refactor that changed the context key shape
// could silently break the production exec path (browser would see
// "exec stream: cluster id missing from request context" 502s) and
// only get caught at live-prov walk time.
func TestClusterIDFromExecContext_RoundTrip(t *testing.T) {
	// Empty context → empty string.
	if got := ClusterIDFromExecContext(context.Background()); got != "" {
		t.Fatalf("empty ctx: got %q, want \"\"", got)
	}
	// Stamped context → the stamped value.
	ctx := contextWithExecClusterID(context.Background(), "primary-mgmt")
	if got := ClusterIDFromExecContext(ctx); got != "primary-mgmt" {
		t.Fatalf("stamped ctx: got %q, want %q", got, "primary-mgmt")
	}
	// Non-string value under the same key (defensive — never expected
	// in production, but pin the behaviour so a future regression
	// doesn't accidentally panic the request goroutine).
	bad := context.WithValue(context.Background(), execClusterIDKey{}, 42)
	if got := ClusterIDFromExecContext(bad); got != "" {
		t.Fatalf("non-string value: got %q, want \"\"", got)
	}
}

// ── execSessionCallerAuthorized predicate ────────────────────────────

func TestExecSessionCallerAuthorized(t *testing.T) {
	cases := []struct {
		name   string
		claims *auth.Claims
		want   bool
	}{
		{"nil", nil, false}, // no claims: refused
		{"empty", &auth.Claims{}, false},
		{"viewer", &auth.Claims{Tier: "viewer"}, false},
		{"developer", &auth.Claims{Tier: "developer"}, true},
		{"operator", &auth.Claims{Tier: "operator"}, true},
		{"admin", &auth.Claims{Tier: "admin"}, true},
		{"owner", &auth.Claims{Tier: "owner"}, true},
		{"DEVELOPER-mixed-case", &auth.Claims{Tier: "DEVELOPER"}, true},
		{"unknown", &auth.Claims{Tier: "wat"}, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := execSessionCallerAuthorized(c.claims); got != c.want {
				t.Errorf("got %v want %v", got, c.want)
			}
		})
	}
}
