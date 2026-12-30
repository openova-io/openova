package main

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/gorilla/websocket"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/audit"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/auth"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/handler"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/handoverjwt"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/k8scache"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/opsproxy"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/sessionend"
)

const sessionEndFQDN = "console-streams.example.test"

// ownSession is a session of the console as the API signs it.
func ownSession(t *testing.T, s *handoverjwt.Signer) string {
	t.Helper()
	now := time.Now()
	token, err := s.SignCustomClaims(jwt.MapClaims{"iss": handler.SessionIssuer(), "sub": "op@site.example", "email": "op@site.example",
		"tier": "owner", "typ": auth.TypSession, "jti": "j", "iat": now.Unix(), "exp": now.Add(8 * time.Hour).Unix()})
	if err != nil {
		t.Fatal(err)
	}
	return token
}

// TestTheSessionCheckFollowsTheRenewedKey: the check main() builds refuses a
// session of the replaced key and accepts one of the new key. A copy of the
// key taken when the process starts turns both answers round.
func TestTheSessionCheckFollowsTheRenewedKey(t *testing.T) {
	signer, err := handoverjwt.LoadOrGenerate(filepath.Join(t.TempDir(), "private.pem"), "", handler.SessionIssuer(), 0)
	if err != nil {
		t.Fatal(err)
	}
	cfg, own := sessionCheck("http://127.0.0.1:1", signer)
	if !own {
		t.Fatal("the signer is not wired")
	}
	old := ownSession(t, signer)
	if _, err := cfg.ValidateToken(context.Background(), old); err != nil {
		t.Fatalf("a session of the key in use: %v", err)
	}
	if _, _, err := signer.Renew(nil); err != nil {
		t.Fatal(err)
	}
	if _, err := cfg.ValidateToken(context.Background(), old); err == nil {
		t.Error("a session of the replaced key is accepted")
	}
	if _, err := cfg.ValidateToken(context.Background(), ownSession(t, signer)); err != nil {
		t.Errorf("a session of the new key: %v", err)
	}
	if cfg, own := sessionCheck("http://127.0.0.1:1", nil); own || cfg.LocalSigner != nil {
		t.Error("an API without a signer has one wired")
	}
}

// lineThenOpen writes one line and holds the answer open until its reader goes.
func lineThenOpen(contentType, line string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", contentType)
		_, _ = io.WriteString(w, line)
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	})
}

// consoleStreams is the API behind its real router on a real server, with
// everything its long-lived routes read, and the shells it opened.
func consoleStreams(t *testing.T) (srv *httptest.Server, signer *handoverjwt.Signer, shells chan io.ReadWriteCloser) {
	t.Helper()
	t.Setenv("SOVEREIGN_FQDN", sessionEndFQDN)
	t.Setenv("OPERATOR_EMAIL", "op@site.example")
	dir := t.TempDir()
	t.Setenv("CATALYST_DEPLOYMENTS_DIR", filepath.Join(dir, "deployments"))
	t.Setenv("CATALYST_EXECUTIONS_DIR", filepath.Join(dir, "executions"))
	t.Setenv("CATALYST_KUBECONFIGS_DIR", filepath.Join(dir, "kubeconfigs"))

	records := httptest.NewServer(lineThenOpen("text/event-stream", "data: open\n\n"))
	t.Cleanup(records.Close)
	t.Setenv(opsproxy.URLEnv, records.URL)

	cluster := httptest.NewServer(lineThenOpen("text/plain", "a line of the log\n"))
	// A log whose reader is gone stays open here until its next line.
	t.Cleanup(func() { cluster.CloseClientConnections(); cluster.Close() })
	core, err := kubernetes.NewForConfig(&rest.Config{Host: cluster.URL})
	if err != nil {
		t.Fatal(err)
	}
	kinds, lists := k8scache.NewRegistry(), map[schema.GroupVersionResource]string{}
	for _, k := range k8scache.DefaultKinds {
		if list := map[string]string{"pod": "PodList", "customresourcedefinition": "CustomResourceDefinitionList"}[k.Name]; list != "" {
			lists[k.GVR] = list
			k.Optional = false
			if err := kinds.Add(k); err != nil {
				t.Fatal(err)
			}
		}
		if k.Name == k8scache.KindAccessTarget || k.Name == k8scache.KindAccessGrant { // registered, and not served by the cluster
			if err := kinds.Add(k); err != nil {
				t.Fatal(err)
			}
		}
	}
	d := goldenDeps()
	cache, err := k8scache.NewFactory(k8scache.Config{Logger: d.log, Registry: kinds, Clusters: []k8scache.ClusterRef{{
		ID: "alpha", CoreClient: core, DynamicClient: dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), lists)}}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cache.Stop)
	if err := cache.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	for end := time.Now().Add(10 * time.Second); !cache.Synced()["alpha"]["customresourcedefinition"]; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("the informer cache did not sync")
		}
	}

	if signer, err = handoverjwt.LoadOrGenerate(filepath.Join(dir, "private.pem"), "", handler.SessionIssuer(), 0); err != nil {
		t.Fatal(err)
	}
	d.h = handler.New(d.log)
	d.h.SetHandoverSigner(signer)
	d.h.SetK8sCache(cache, nil, "")
	d.h.SetAuditBus(audit.NewBus(audit.BusConfig{}))
	d.h.SetComplianceHandler(handler.NewComplianceHandler(handler.ComplianceConfig{}, d.log, cache))
	cfg, _ := sessionCheck("http://127.0.0.1:1", signer)
	d.h.SetAuthConfig(cfg)
	shells = make(chan io.ReadWriteCloser, 4)
	d.h.SetExecStreamFactory(func(context.Context, string, string, string, []string) (io.ReadWriteCloser, error) {
		// It ends only when the API closes it, as a shell nobody types into.
		in, typed := io.Pipe()
		s := &shell{in: in, typed: typed}
		shells <- s
		return s, nil
	})
	srv = httptest.NewServer(buildRouter(d))
	t.Cleanup(srv.Close)
	return srv, signer, shells
}

// shell answers every byte with itself.
type shell struct {
	in    *io.PipeReader
	typed *io.PipeWriter
}

func (s *shell) Read(p []byte) (int, error)  { return s.in.Read(p) }
func (s *shell) Write(p []byte) (int, error) { return s.typed.Write(p) }
func (s *shell) Close() error                { return s.typed.Close() }

// TestEventStreamsEndWithTheKey: every event stream of the console that is
// open when the key is renewed ends at once with the event that says why, the
// old session opens it no more, and a new one does.
func TestEventStreamsEndWithTheKey(t *testing.T) {
	srv, signer, _ := consoleStreams(t)
	id := "sovereign-" + sessionEndFQDN
	paths := []string{
		"/api/v1/sovereigns/alpha/k8s/stream",
		"/api/v1/sovereigns/alpha/audit/rbac/stream",
		"/api/v1/sovereigns/alpha/audit/continuum/stream",
		"/api/v1/sovereigns/alpha/compliance/stream",
		"/api/v1/sovereign/cutover/events",
		"/api/v1/flows/" + id + "/stream",
		"/api/v1/deployments/" + id + "/jobs/stream",
		"/api/v1/ops/stream",
	}
	open := func(path, token string) *http.Response {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		t.Cleanup(cancel)
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		t.Cleanup(func() { _ = resp.Body.Close() })
		return resp
	}
	old := ownSession(t, signer)
	type ending struct {
		body string
		err  error
		took time.Duration
	}
	ends := map[string]chan ending{}
	var renewed time.Time
	for _, path := range paths {
		resp := open(path, old)
		if resp.StatusCode != http.StatusOK || !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
			b, _ := io.ReadAll(resp.Body)
			t.Fatalf("%s: status %d, %s: %s", path, resp.StatusCode, resp.Header.Get("Content-Type"), b)
		}
		done := make(chan ending, 1)
		ends[path] = done
		go func() {
			b, err := io.ReadAll(resp.Body)
			done <- ending{string(b), err, 0}
		}()
	}
	time.Sleep(200 * time.Millisecond)
	for path, done := range ends {
		select {
		case e := <-done:
			t.Fatalf("%s ended before the renewal: %q %v", path, e.body, e.err)
		default:
		}
	}
	renewed = time.Now()
	if _, _, err := signer.Renew(nil); err != nil {
		t.Fatal(err)
	}
	fresh := ownSession(t, signer)
	for _, path := range paths {
		select {
		case e := <-ends[path]:
			if e.err != nil {
				t.Errorf("%s was cut, not closed: %v", path, e.err)
			}
			if last := "event: " + sessionend.Event + "\ndata: {\"reason\":\"" + sessionend.ErrKeyRenewed.Error() + "\"}\n\n"; !strings.HasSuffix(e.body, last) {
				t.Errorf("%s ends with %q, want the reason", path, e.body[max(0, len(e.body)-200):])
			}
		case <-time.After(10*time.Second - time.Since(renewed)): // below every heartbeat
			t.Errorf("%s is still open", path)
		}
		if resp := open(path, old); resp.StatusCode != http.StatusUnauthorized {
			t.Errorf("%s: the old session gets %d, want 401", path, resp.StatusCode)
		}
		if resp := open(path, fresh); resp.StatusCode != http.StatusOK {
			t.Errorf("%s: a new session gets %d, want 200", path, resp.StatusCode)
		}
	}
}

// TestSocketsEndWithTheKey: a shell and a log stream that are open when the
// key is renewed close with code 1008 and the reason. The stream to the Pod is
// closed too, so nothing typed afterwards arrives there.
func TestSocketsEndWithTheKey(t *testing.T) {
	srv, signer, shells := consoleStreams(t)
	base := "ws" + strings.TrimPrefix(srv.URL, "http") + "/api/v1/sovereigns/alpha/k8s/"
	dial := func(path, token string) (*websocket.Conn, int) {
		t.Helper()
		conn, resp, err := websocket.DefaultDialer.Dial(base+path, http.Header{"Authorization": {"Bearer " + token}})
		if err != nil {
			if resp == nil {
				t.Fatalf("%s: %v", path, err)
			}
			return nil, resp.StatusCode
		}
		t.Cleanup(func() { _ = conn.Close() })
		_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
		return conn, http.StatusSwitchingProtocols
	}
	next := func(c *websocket.Conn) string {
		t.Helper()
		_, b, err := c.ReadMessage()
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	const exec, logs = "exec/ns/pod/main", "logs/ns/pod/main"
	old := ownSession(t, signer)
	sh, status := dial(exec, old)
	if sh == nil {
		t.Fatalf("the shell: status %d", status)
	}
	if err := sh.WriteMessage(websocket.BinaryMessage, []byte("ls")); err != nil {
		t.Fatal(err)
	}
	if got := next(sh); got != "ls" {
		t.Fatalf("the shell answers %q", got)
	}
	lg, status := dial(logs, old)
	if lg == nil {
		t.Fatalf("the log: status %d", status)
	}
	if got := next(lg); got != "a line of the log\n" {
		t.Fatalf("the log: %q", got)
	}
	if _, _, err := signer.Renew(nil); err != nil {
		t.Fatal(err)
	}
	for name, c := range map[string]*websocket.Conn{"the shell": sh, "the log": lg} {
		_, b, err := c.ReadMessage()
		var closed *websocket.CloseError
		if ce, ok := err.(*websocket.CloseError); ok { //nolint:errorlint // ReadMessage returns the type itself
			closed = ce
		}
		if closed == nil || closed.Code != websocket.ClosePolicyViolation || closed.Text != sessionend.ErrKeyRenewed.Error() {
			t.Errorf("%s: %q, %v; want the close code 1008 with the reason", name, b, err)
		}
	}
	pod := (<-shells).(*shell)
	if _, err := pod.Write([]byte("x")); err == nil {
		t.Error("the stream to the Pod is still open")
	}
	fresh := ownSession(t, signer)
	for _, path := range []string{exec, logs} {
		if _, status := dial(path, old); status != http.StatusUnauthorized {
			t.Errorf("%s: the old session gets %d, want 401", path, status)
		}
		if _, status := dial(path, fresh); status != http.StatusSwitchingProtocols {
			t.Errorf("%s: a new session gets %d, want 101", path, status)
		}
	}
}
