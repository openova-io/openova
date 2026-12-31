// Package copierlive runs the copier that bp-reflector ships against a real
// API server (SOV-662). See run.sh for how it starts.
//
//	L1  while Secrets come and go, every new namespace has all its copies at
//	    once, and the copier still carries a later change;
//	L2  the list of copies the copier keeps per source has the same number of
//	    entries after many watch sessions as after few;
//	L3  why the chart still ends a watch session after some minutes: a copy
//	    that is gone before the copier deletes it stops the handling of
//	    Secrets until the session ends;
//	L4  a Secret that Helm deletes and makes again on an upgrade stays when
//	    its reflection lists do not name its own namespace, as the platform's
//	    Git token (run.sh renders it from its chart); and what the command in
//	    products/catalyst/README.md does to one that still names it.
//
// L1 and L2 are red with reflector 7.1.288. L3 turns red when the copier no
// longer waits for the session's end: then configuration.watcher.timeout can
// leave the chart's values. (7.x is red there too: it begins a new session by
// itself on every such error, five seconds later.)
//
// The copier talks to the API server through a proxy in this process. The
// proxy counts and slows its writes, and ends its watch sessions on demand, as
// the API server does at a session's timeout. The copier's own timeout is one
// hour here, so no session ends unless the test ends it.
package copierlive

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
)

const (
	prefix = "reflector.v1.k8s.emberstack.com/"
	home   = "sources"
	// atOnce is the time a copy may take. The copier needs milliseconds; a
	// copy that waits for the next session never comes within it.
	atOnce = 10 * time.Second
)

var direct *kubernetes.Clientset // past the proxy
var restConfig *rest.Config

func TestMain(m *testing.M) {
	env := &envtest.Environment{}
	cfg, err := env.Start()
	if err != nil {
		fmt.Fprintln(os.Stderr, "envtest:", err)
		os.Exit(1)
	}
	cfg.QPS = -1
	restConfig = cfg
	direct = kubernetes.NewForConfigOrDie(cfg)
	code := m.Run()
	if err := env.Stop(); err != nil {
		fmt.Fprintln(os.Stderr, "envtest stop:", err)
	}
	os.Exit(code)
}

const (
	secretsPath    = "/api/v1/secrets"
	namespacesPath = "/api/v1/namespaces"
)

// session counts the watch sessions of one path and ends the running one.
type session struct {
	begun int
	cut   chan struct{} // closed to end the running session
}

// proxy stands between the copier and the API server.
type proxy struct {
	mu       sync.Mutex
	creates  map[string]int      // POSTs of Secrets by namespace
	sessions map[string]*session // watch sessions by path
	slow     time.Duration       // added to each creation of a Secret
	onDelete func(path string)
	forward  *httputil.ReverseProxy
	client   http.RoundTripper
	upstream *url.URL
}

func newProxy(t *testing.T) (*proxy, string) {
	t.Helper()
	upstream, err := url.Parse(restConfig.Host)
	if err != nil {
		t.Fatal(err)
	}
	transport, err := rest.TransportFor(restConfig)
	if err != nil {
		t.Fatal(err)
	}
	p := &proxy{creates: map[string]int{}, client: transport, upstream: upstream, sessions: map[string]*session{
		secretsPath: {cut: make(chan struct{})}, namespacesPath: {cut: make(chan struct{})},
	}}
	p.forward = httputil.NewSingleHostReverseProxy(upstream)
	p.forward.Transport = transport
	p.forward.FlushInterval = -1
	p.forward.ErrorLog = nil
	srv := httptest.NewServer(p)
	t.Cleanup(func() {
		srv.CloseClientConnections()
		srv.Close()
	})
	return p, srv.URL
}

func (p *proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	r.Header.Del("Authorization")                              // the proxy signs in with envtest's own certificate
	parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/") // api v1 namespaces <ns> secrets [name]
	namespacedSecret := len(parts) >= 5 && parts[2] == "namespaces" && parts[4] == "secrets"
	switch {
	case r.Method == http.MethodGet && p.sessions[r.URL.Path] != nil && r.URL.Query().Get("watch") == "true":
		p.watch(w, r, p.sessions[r.URL.Path])
		return
	case r.Method == http.MethodPost && namespacedSecret:
		p.mu.Lock()
		p.creates[parts[3]]++
		slow := p.slow
		p.mu.Unlock()
		time.Sleep(slow)
	case r.Method == http.MethodDelete && namespacedSecret:
		p.mu.Lock()
		hook := p.onDelete
		p.mu.Unlock()
		if hook != nil {
			hook(parts[3] + "/" + parts[5])
		}
	}
	p.forward.ServeHTTP(w, r)
}

// watch relays one session until the API server or endSession ends it. Both
// ends look the same to the copier: the body is complete.
func (p *proxy) watch(w http.ResponseWriter, r *http.Request, s *session) {
	p.mu.Lock()
	s.begun++
	cut := s.cut
	p.mu.Unlock()
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	out := r.Clone(ctx)
	out.RequestURI = ""
	out.URL.Scheme, out.URL.Host, out.Host = p.upstream.Scheme, p.upstream.Host, p.upstream.Host
	resp, err := p.client.RoundTrip(out)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	defer func() { _ = resp.Body.Close() }()
	go func() {
		select {
		case <-cut:
			cancel()
		case <-ctx.Done():
		}
	}()
	for k, v := range resp.Header {
		w.Header()[k] = v
	}
	w.WriteHeader(resp.StatusCode)
	flusher := w.(http.Flusher)
	flusher.Flush()
	buf := make([]byte, 64<<10)
	for {
		n, err := resp.Body.Read(buf)
		if n > 0 {
			if _, werr := w.Write(buf[:n]); werr != nil {
				return
			}
			flusher.Flush()
		}
		if err != nil {
			return
		}
	}
}

func (p *proxy) set(f func()) {
	p.mu.Lock()
	defer p.mu.Unlock()
	f()
}

func (p *proxy) created(ns string) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.creates[ns]
}

// begun counts the watch sessions of Secrets.
func (p *proxy) begun() int { return p.begunOf(secretsPath) }

func (p *proxy) begunOf(path string) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.sessions[path].begun
}

// endSession ends the running Secret session and waits for the next one.
func (p *proxy) endSession(t *testing.T) {
	t.Helper()
	p.endSessionOf(t, secretsPath)
}

func (p *proxy) endSessionOf(t *testing.T, path string) {
	t.Helper()
	before := p.begunOf(path)
	p.set(func() {
		close(p.sessions[path].cut)
		p.sessions[path].cut = make(chan struct{})
	})
	within(t, 30*time.Second, "the copier begins its next session", func() bool { return p.begunOf(path) > before })
}

// startCopier runs the image's program with the chart's settings but the
// timeout, and returns its log.
func startCopier(t *testing.T, apiURL string) *syncBuffer {
	t.Helper()
	root := os.Getenv("COPIER_ROOT")
	if root == "" {
		t.Fatal("COPIER_ROOT is not set: start this test with run.sh")
	}
	kubeconfig := filepath.Join(t.TempDir(), "kubeconfig")
	text := fmt.Sprintf(`apiVersion: v1
kind: Config
current-context: c
contexts: [{name: c, context: {cluster: c, user: u}}]
clusters: [{name: c, cluster: {server: %q}}]
users: [{name: u, user: {token: read-by-nobody}}]
`, apiURL)
	if err := os.WriteFile(kubeconfig, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := l.Addr().(*net.TCPAddr).Port
	_ = l.Close()
	out := &syncBuffer{}
	cmd := exec.Command(filepath.Join(root, "usr/share/dotnet/dotnet"), "ES.Kubernetes.Reflector.dll")
	cmd.Dir = filepath.Join(root, "app")
	cmd.Env = []string{
		"HOME=" + t.TempDir(), "TMPDIR=" + t.TempDir(), "PATH=/usr/bin:/bin",
		"KUBECONFIG=" + kubeconfig,
		"DOTNET_SYSTEM_GLOBALIZATION_INVARIANT=1",
		fmt.Sprintf("ASPNETCORE_HTTP_PORTS=%d", port),
		"ES_Serilog__MinimumLevel__Default=Information",
		"ES_Reflector__Watcher__Timeout=3600",
	}
	cmd.Stdout, cmd.Stderr = out, out
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	ended := make(chan error, 1)
	go func() { ended <- cmd.Wait() }()
	t.Cleanup(func() {
		select {
		case err := <-ended:
			t.Errorf("the copier ended by itself: %v", err)
		default:
			_ = cmd.Process.Kill()
			<-ended
		}
		if t.Failed() {
			t.Logf("the end of the copier's log:\n%s", out.tail(6000))
		}
	})
	return out
}

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) tail(n int) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return string(s.b.Bytes()[max(0, s.b.Len()-n):])
}

var _ io.Writer = (*syncBuffer)(nil)

func eventually(limit time.Duration, ok func() bool) bool {
	for end := time.Now().Add(limit); time.Now().Before(end); time.Sleep(50 * time.Millisecond) {
		if ok() {
			return true
		}
	}
	return ok()
}

func within(t *testing.T, limit time.Duration, what string, ok func() bool) {
	t.Helper()
	if !eventually(limit, ok) {
		t.Fatalf("not within %s: %s", limit, what)
	}
}

func makeNamespace(t *testing.T, name string) {
	t.Helper()
	_, err := direct.CoreV1().Namespaces().Create(context.Background(),
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name}}, metav1.CreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
}

func putSecret(t *testing.T, ns, name, value string, annotations map[string]string) {
	t.Helper()
	s := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name, Annotations: annotations}}
	if value != "" {
		s.Data = map[string][]byte{"v": []byte(value)}
	}
	if _, err := direct.CoreV1().Secrets(ns).Create(context.Background(), s, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
}

func changeSecret(t *testing.T, ns, name, value string) {
	t.Helper()
	s, err := direct.CoreV1().Secrets(ns).Get(context.Background(), name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	s.Data = map[string][]byte{"v": []byte(value)}
	if _, err := direct.CoreV1().Secrets(ns).Update(context.Background(), s, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
}

func holds(ns, name, value string) bool {
	s, err := direct.CoreV1().Secrets(ns).Get(context.Background(), name, metav1.GetOptions{})
	return err == nil && string(s.Data["v"]) == value
}

// auto are the annotations of a source that is copied into the namespaces.
func auto(namespaces string) map[string]string {
	return map[string]string{
		prefix + "reflection-allowed":            "true",
		prefix + "reflection-allowed-namespaces": namespaces,
		prefix + "reflection-auto-enabled":       "true",
		prefix + "reflection-auto-namespaces":    namespaces,
	}
}

func TestL1NewNamespaceHasItsCopiesAtOnce(t *testing.T) {
	const namespaces, endPerPass = 10, 15
	ctx := context.Background()
	from := home + "-l1"
	makeNamespace(t, from)

	// The copier goes through the Secrets it knows, and 7.x takes those of one
	// namespace from the newest to the oldest. So the Secrets that end stand
	// between the sources: the pass is still busy with the newer sources when
	// they end, meets them next, and the older sources come after them.
	older, newer := []string{"l1-a0", "l1-a1", "l1-a2"}, []string{"l1-z0", "l1-z1", "l1-z2"}
	sources := append(append([]string{}, older...), newer...)
	for _, name := range older {
		putSecret(t, from, name, "one", auto("l1-new-.*"))
	}
	for i := range namespaces * endPerPass {
		putSecret(t, from, fmt.Sprintf("l1-m%d", i), "", nil)
	}
	for _, name := range newer {
		putSecret(t, from, name, "one", auto("l1-new-.*"))
	}
	p, apiURL := newProxy(t)
	startCopier(t, apiURL)
	missing := func(ns, value string) []string {
		var out []string
		for _, name := range sources {
			if !holds(ns, name, value) {
				out = append(out, name)
			}
		}
		return out
	}
	makeNamespace(t, "l1-new-first")
	within(t, 60*time.Second, "the copier runs and fills the first namespace",
		func() bool { return len(missing("l1-new-first", "one")) == 0 })

	p.set(func() { p.slow = 50 * time.Millisecond })
	secrets := direct.CoreV1().Secrets(from)
	broken := 0
	for n := range namespaces {
		ns := fmt.Sprintf("l1-new-%d", n)
		makeNamespace(t, ns)
		start := time.Now()
		for i := range endPerPass { // Secrets go and come while the pass runs
			k := n*endPerPass + i
			if err := secrets.Delete(ctx, fmt.Sprintf("l1-m%d", k), metav1.DeleteOptions{}); err != nil {
				t.Fatal(err)
			}
			putSecret(t, from, fmt.Sprintf("l1-n%d", k), "", nil)
			time.Sleep(10 * time.Millisecond)
		}
		if eventually(atOnce, func() bool { return len(missing(ns, "one")) == 0 }) {
			t.Logf("%s has its %d copies after %s", ns, len(sources), time.Since(start).Round(10*time.Millisecond))
			continue
		}
		broken++
		t.Errorf("%s has no copy of %v after %s: the pass broke off", ns, missing(ns, "one"), atOnce)
	}
	t.Logf("%d of %d passes broke off", broken, namespaces)

	for _, name := range sources {
		changeSecret(t, from, name, "two")
	}
	for n := range namespaces {
		ns := fmt.Sprintf("l1-new-%d", n)
		if !eventually(atOnce, func() bool { return len(missing(ns, "two")) == 0 }) {
			t.Errorf("%s: the change did not reach %v", ns, missing(ns, "two"))
		}
	}
	if got := p.begun(); got != 1 {
		t.Errorf("%d Secret sessions, want 1: a copy may have come from a new listing", got)
	}
}

func TestL2TheListDoesNotGrowOverSessions(t *testing.T) {
	from, to := home+"-l2", "l2-to"
	makeNamespace(t, from)
	makeNamespace(t, to)
	putSecret(t, from, "l2-source", "v0", map[string]string{
		prefix + "reflection-allowed": "true", prefix + "reflection-allowed-namespaces": to,
	})
	putSecret(t, to, "l2-copy", "", map[string]string{prefix + "reflects": from + "/l2-source"})
	p, apiURL := newProxy(t)
	startCopier(t, apiURL)
	within(t, 60*time.Second, "the copier runs and fills the copy", func() bool { return holds(to, "l2-copy", "v0") })

	// On a change of the source the copier goes through the list and tries to
	// create the copy once per entry, before it patches it.
	change := 0
	entries := func() int {
		t.Helper()
		time.Sleep(2 * time.Second) // the session's listing is handled
		change++
		value := fmt.Sprintf("v%d", change)
		before := p.created(to)
		changeSecret(t, from, "l2-source", value)
		within(t, atOnce, "the change reaches the copy", func() bool { return holds(to, "l2-copy", value) })
		time.Sleep(2 * time.Second) // the rest of the list is handled
		return p.created(to) - before
	}
	p.endSession(t)
	few := entries()
	for range 20 {
		p.endSession(t)
		time.Sleep(300 * time.Millisecond)
	}
	many := entries()
	t.Logf("entries of the list: %d after 2 sessions, %d after %d", few, many, p.begun())
	if few < 1 {
		t.Fatalf("no entry counted: the test counts nothing")
	}
	if many != few {
		t.Errorf("the list grew from %d to %d entries", few, many)
	}
}

func TestL3TheEndOfASessionIsStillNeeded(t *testing.T) {
	from, to := home+"-l3", "l3-to"
	makeNamespace(t, from)
	makeNamespace(t, to)
	putSecret(t, from, "l3-leaves", "one", auto(to))
	putSecret(t, from, "l3-stays", "one", auto(to))
	p, apiURL := newProxy(t)
	startCopier(t, apiURL)
	within(t, 60*time.Second, "the copier runs and fills both copies", func() bool {
		return holds(to, "l3-leaves", "one") && holds(to, "l3-stays", "one")
	})

	// A source and its copy are removed together, as when an Organization is:
	// the copy is gone when the copier comes to delete it.
	met := make(chan struct{}, 8)
	p.set(func() {
		p.onDelete = func(path string) {
			if path == to+"/l3-leaves" {
				_ = direct.CoreV1().Secrets(to).Delete(context.Background(), "l3-leaves", metav1.DeleteOptions{})
				met <- struct{}{}
			}
		}
	})
	if err := direct.CoreV1().Secrets(from).Delete(context.Background(), "l3-leaves", metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-met:
	case <-time.After(atOnce):
		t.Fatal("the copier did not delete the copy")
	}
	changeSecret(t, from, "l3-stays", "two")
	if eventually(atOnce, func() bool { return holds(to, "l3-stays", "two") }) {
		t.Fatal("the copier went on by itself: configuration.watcher.timeout is no longer needed for this")
	}
	p.endSession(t)
	within(t, atOnce, "the next session brings the change", func() bool { return holds(to, "l3-stays", "two") })
	t.Log("the change came with the next session, not before")
}

// hookToken is the Secret catalyst-gitea-token as its chart renders it.
func hookToken(t *testing.T) *corev1.Secret {
	t.Helper()
	text, err := os.ReadFile("hook-token.json")
	if err != nil {
		t.Fatal(err)
	}
	s := &corev1.Secret{}
	if err := json.Unmarshal(text, s); err != nil {
		t.Fatal(err)
	}
	if s.Namespace == "" || s.Name != "catalyst-gitea-token" {
		t.Fatalf("hook-token.json holds %q in namespace %q", s.Name, s.Namespace)
	}
	return s
}

func TestL4AHookSecretMadeAgainStays(t *testing.T) {
	ctx := context.Background()
	from, to := home+"-l4", "l4-to"
	makeNamespace(t, from)
	makeNamespace(t, to)
	chart := hookToken(t)
	// own is the chart's Secret in another namespace, with the lists that name
	// that namespace, as the chart rendered it before SOV-662; bare is the same
	// without them.
	own := func(ns string) *corev1.Secret {
		s := chart.DeepCopy()
		s.Namespace = ns
		for k, v := range auto(ns + "," + to) {
			s.Annotations[k] = v
		}
		return s
	}
	bare := func(ns string) *corev1.Secret {
		s := own(ns)
		for k := range auto("") {
			delete(s.Annotations, k)
		}
		return s
	}

	for i, c := range []struct {
		name          string
		live, next    *corev1.Secret // before the upgrade, and what the upgrade makes
		annotate      map[string]any // the change by hand before it; nil takes one off
		lostByHand    bool
		lostByUpgrade bool
	}{
		{name: "the chart's Secret", live: chart, next: chart},
		{name: "own namespace listed, nothing done before the upgrade",
			live: own("l4-nothing"), next: bare("l4-nothing"), lostByUpgrade: true},
		{name: "own namespace listed, the four annotations taken off",
			live: own("l4-off"), next: bare("l4-off"), lostByHand: true,
			annotate: map[string]any{
				prefix + "reflection-allowed": nil, prefix + "reflection-allowed-namespaces": nil,
				prefix + "reflection-auto-enabled": nil, prefix + "reflection-auto-namespaces": nil,
			}},
		{name: "own namespace listed, the command of the README",
			live: own("l4-command"), next: bare("l4-command"),
			annotate: map[string]any{prefix + "reflects": "l4-command/catalyst-gitea-token"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			ns, name := c.live.Namespace, c.live.Name
			secrets := direct.CoreV1().Secrets(ns)
			makeNamespace(t, ns)
			live, err := secrets.Create(ctx, c.live.DeepCopy(), metav1.CreateOptions{})
			if err != nil {
				t.Fatal(err)
			}
			marker := fmt.Sprintf("l4-marker-%d", i)
			putSecret(t, from, marker, "one", auto(to))
			p, apiURL := newProxy(t)
			// The copier's deletion waits a moment, so that it always meets the
			// Secret made again and never the short gap before it.
			p.set(func() { p.onDelete = func(string) { time.Sleep(500 * time.Millisecond) } })
			startCopier(t, apiURL)
			within(t, 60*time.Second, "the copier runs", func() bool { return holds(to, marker, "one") })
			relisted := func() {
				time.Sleep(time.Second)
				p.endSessionOf(t, namespacesPath)
				time.Sleep(2 * time.Second)
			}
			is := func(uid types.UID) bool {
				s, err := secrets.Get(ctx, name, metav1.GetOptions{})
				return err == nil && s.UID == uid && string(s.Data["url"]) == string(chart.Data["url"])
			}

			relisted()
			if !is(live.UID) {
				t.Fatal("the Secret is gone or changed before anything was done")
			}
			if c.annotate != nil {
				patch, err := json.Marshal(map[string]any{"metadata": map[string]any{"annotations": c.annotate}})
				if err != nil {
					t.Fatal(err)
				}
				if _, err := secrets.Patch(ctx, name, types.MergePatchType, patch, metav1.PatchOptions{}); err != nil {
					t.Fatal(err)
				}
				time.Sleep(2 * time.Second)
				if lost := !is(live.UID); lost != c.lostByHand {
					t.Fatalf("after the change by hand: Secret lost = %v, want %v", lost, c.lostByHand)
				}
				if c.lostByHand {
					return
				}
				relisted()
				if !is(live.UID) {
					t.Fatal("the Secret is gone after the namespaces were listed again")
				}
			}

			// The upgrade: Helm deletes the hook Secret and makes it again.
			if err := secrets.Delete(ctx, name, metav1.DeleteOptions{}); err != nil {
				t.Fatal(err)
			}
			again, err := secrets.Create(ctx, c.next.DeepCopy(), metav1.CreateOptions{})
			if err != nil {
				t.Fatal(err)
			}
			time.Sleep(3 * time.Second)
			if lost := !is(again.UID); lost != c.lostByUpgrade {
				t.Fatalf("after the upgrade: Secret lost = %v, want %v", lost, c.lostByUpgrade)
			}
			if c.lostByUpgrade {
				return
			}
			relisted()
			p.endSession(t)
			time.Sleep(2 * time.Second)
			if !is(again.UID) {
				t.Fatal("the Secret made again is gone after the next listings")
			}
		})
	}
}
