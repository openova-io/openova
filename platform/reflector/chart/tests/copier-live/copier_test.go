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
//	L4  the platform's Git token stays over upgrades and a rollback, also the
//	    one of an installation from before SOV-662, whose reflection lists name
//	    its own namespace. Helm itself installs and upgrades it here, from the
//	    chart's own template (run.sh). Red with a template that deletes the
//	    Secret and makes it again;
//	L5  the copier writes only its own copies and shows no value
//	    (rights_test.go, SOV-737).
//
// L1 and L2 are red with reflector 7.1.288. L3 turns red when the copier no
// longer waits for the session's end: then configuration.watcher.timeout can
// leave the chart's values. (7.x is red there too: it begins a new session by
// itself on every such error, five seconds later.)
//
// The copier talks to the API server through a proxy in this process, as the
// account of the chart and with the rights the chart gives it. The proxy counts
// and slows its writes, and ends its watch sessions on demand, as the API server
// does at a session's timeout. The copier's own timeout is one hour here, so no
// session ends unless the test ends it.
package copierlive

import (
	"bytes"
	"context"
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
	"sync/atomic"
	"testing"
	"time"

	batchv1 "k8s.io/api/batch/v1"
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
var environment = &envtest.Environment{}

func TestMain(m *testing.M) {
	cfg, err := environment.Start()
	if err != nil {
		fmt.Fprintln(os.Stderr, "envtest:", err)
		os.Exit(1)
	}
	cfg.QPS = -1
	restConfig = cfg
	direct = kubernetes.NewForConfigOrDie(cfg)
	if err := giveRights(); err != nil {
		fmt.Fprintln(os.Stderr, "the copier's rights:", err)
		_ = environment.Stop()
		os.Exit(1)
	}
	code := m.Run()
	if err := environment.Stop(); err != nil {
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
	r.Header.Del("Authorization")                   // the proxy signs in with envtest's own certificate
	r.Header.Set("Impersonate-User", copierAccount) // and acts as the copier's account
	r.Header.Set("Impersonate-Group", "system:authenticated")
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
// timeout and those of env, and returns its log.
func startCopier(t *testing.T, apiURL string, env ...string) *syncBuffer {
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
	out := &syncBuffer{port: port}
	cmd := exec.Command(filepath.Join(root, "usr/share/dotnet/dotnet"), "ES.Kubernetes.Reflector.dll")
	cmd.Dir = filepath.Join(root, "app")
	cmd.Env = append([]string{
		"HOME=" + t.TempDir(), "TMPDIR=" + t.TempDir(), "PATH=/usr/bin:/bin",
		"KUBECONFIG=" + kubeconfig,
		"DOTNET_SYSTEM_GLOBALIZATION_INVARIANT=1",
		fmt.Sprintf("ASPNETCORE_HTTP_PORTS=%d", port),
		"ES_Serilog__MinimumLevel__Default=Information",
		"ES_Reflector__Watcher__Timeout=3600",
	}, env...)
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
	mu   sync.Mutex
	b    bytes.Buffer
	port int // of the program's own HTTP answers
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

// before is the hook Secret as bp-catalyst-platform rendered it before SOV-662:
// deleted and made again on each upgrade, its lists naming its own namespace.
const before = `apiVersion: v1
kind: Secret
metadata:
  name: catalyst-gitea-token
  annotations:
    helm.sh/hook: pre-install,pre-upgrade
    helm.sh/hook-weight: "5"
    helm.sh/hook-delete-policy: before-hook-creation
    helm.sh/resource-policy: keep
    reflector.v1.k8s.emberstack.com/reflection-allowed: "true"
    reflector.v1.k8s.emberstack.com/reflection-allowed-namespaces: "{{ .Release.Namespace }},l4-to"
    reflector.v1.k8s.emberstack.com/reflection-auto-enabled: "true"
    reflector.v1.k8s.emberstack.com/reflection-auto-namespaces: "{{ .Release.Namespace }},l4-to"
type: Opaque
stringData:
  url: http://gitea-http.gitea.svc.cluster.local:3000
  token: first-token
{{- if .Values.adminKeys }}
  admin-username: admin
  admin-password: read-by-nobody
{{- end }}
`

// cluster is what L4 needs beside the API server: the Helm program, and a
// stand-in for the controllers that would run a hook Job.
type cluster struct{ kubeconfig, bin string }

func newCluster(t *testing.T) cluster {
	t.Helper()
	dir := t.TempDir()
	user, err := environment.AddUser(envtest.User{Name: "helm", Groups: []string{"system:masters"}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	text, err := user.KubeConfig()
	if err != nil {
		t.Fatal(err)
	}
	c := cluster{kubeconfig: filepath.Join(dir, "kubeconfig"), bin: filepath.Join(dir, "bin")}
	kubectl, err := exec.LookPath("kubectl")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(c.bin, 0o700); err != nil {
		t.Fatal(err)
	}
	for path, body := range map[string][]byte{
		c.kubeconfig: text,
		// The Job's kubectl acts with the rights of the Job's account only.
		filepath.Join(c.bin, "kubectl"): fmt.Appendf(nil, "#!/bin/sh\nexec %s --kubeconfig %s --as \"$JOB_ACCOUNT\" \"$@\"\n", kubectl, c.kubeconfig),
		// The Git server: it answers, and mints one token.
		filepath.Join(c.bin, "curl"): []byte("#!/bin/sh\ncase \"$*\" in\n*/version*) printf 200 ;;\n*/tokens*) echo '{\"sha1\":\"minted-token\"}' ;;\nesac\n"),
	} {
		if err := os.WriteFile(path, body, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	return c
}

// runJobs runs the script of every Job of the namespace, as a Pod would, and
// writes the Job's end into its status. It counts the Jobs.
func (c cluster) runJobs(t *testing.T, ns string) func() int {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	var ran atomic.Int32
	done := make(chan struct{})
	go func() {
		defer close(done)
		jobs := direct.BatchV1().Jobs(ns)
		seen := map[types.UID]bool{}
		for ; ctx.Err() == nil; time.Sleep(100 * time.Millisecond) {
			list, err := jobs.List(ctx, metav1.ListOptions{})
			if err != nil {
				continue
			}
			for _, job := range list.Items {
				if seen[job.UID] {
					continue
				}
				seen[job.UID] = true
				ran.Add(1)
				pod := job.Spec.Template.Spec
				cmd := exec.CommandContext(ctx, pod.Containers[0].Command[0], append(pod.Containers[0].Command[1:], pod.Containers[0].Args...)...)
				cmd.Env = []string{"PATH=" + c.bin + ":/usr/bin:/bin", "HOME=" + filepath.Dir(c.bin),
					"JOB_ACCOUNT=system:serviceaccount:" + ns + ":" + pod.ServiceAccountName}
				out, err := cmd.CombinedOutput()
				t.Logf("Job %s: error %v\n%s", job.Name, err, out)
				if err != nil {
					continue // Helm's own timeout ends the test
				}
				now := metav1.Now()
				job.Status = batchv1.JobStatus{Succeeded: 1, StartTime: &now, CompletionTime: &now,
					Conditions: []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue, LastTransitionTime: now}}}
				if _, err := jobs.UpdateStatus(ctx, &job, metav1.UpdateOptions{}); err != nil {
					t.Logf("Job %s: status: %v", job.Name, err)
				}
			}
		}
	}()
	t.Cleanup(func() { cancel(); <-done })
	return func() int { return int(ran.Load()) }
}

func (c cluster) helm(t *testing.T, args ...string) {
	t.Helper()
	cmd := exec.Command("helm", append(args, "--kubeconfig", c.kubeconfig, "--timeout", "60s")...)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("helm %s: %v\n%s", strings.Join(args, " "), err, out)
	}
}

func TestL4TheGitTokenStaysOverUpgrades(t *testing.T) {
	const name = "catalyst-gitea-token"
	ctx := context.Background()
	from, to := home+"-l4", "l4-to"
	makeNamespace(t, from)
	makeNamespace(t, to)
	makeNamespace(t, "gitea")
	admin := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "gitea-admin-secret"},
		StringData: map[string]string{"username": "admin", "password": "read-by-nobody"}}
	if _, err := direct.CoreV1().Secrets("gitea").Create(ctx, admin, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	c := newCluster(t)
	chart := "token-chart" // run.sh lays the chart's own template into it
	old := filepath.Join(t.TempDir(), "old")
	if err := os.MkdirAll(filepath.Join(old, "templates"), 0o700); err != nil {
		t.Fatal(err)
	}
	for file, text := range map[string]string{"Chart.yaml": "apiVersion: v2\nname: token\nversion: 0.0.0\n", "templates/token.yaml": before} {
		if err := os.WriteFile(filepath.Join(old, file), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	for i, tc := range []struct {
		name  string
		first []string // the chart of the installation, before the upgrade
		token string
		jobs  int // over the whole test
	}{
		{"installed from before, all keys current", []string{old, "--set", "adminKeys=true"}, "first-token", 0},
		{"installed from before, without the admin keys", []string{old}, "first-token", 1},
		{"fresh install", []string{chart}, "minted-token", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ns := fmt.Sprintf("l4-system-%d", i)
			makeNamespace(t, ns)
			jobs := c.runJobs(t, ns)
			install := append([]string{"install", "platform"}, tc.first...)
			c.helm(t, append(install, "-n", ns)...)
			live, err := direct.CoreV1().Secrets(ns).Get(ctx, name, metav1.GetOptions{})
			if err != nil {
				t.Fatal(err)
			}

			marker := fmt.Sprintf("l4-marker-%d", i)
			putSecret(t, from, marker, "one", auto(to))
			p, apiURL := newProxy(t)
			// The copier's deletion waits a moment, so that it always meets a
			// Secret made again and never the short gap before it.
			p.set(func() { p.onDelete = func(string) { time.Sleep(500 * time.Millisecond) } })
			startCopier(t, apiURL)
			within(t, 60*time.Second, "the copier runs", func() bool { return holds(to, marker, "one") })

			// stays looks after the copier had its time, then lists the
			// namespaces again: only then is the Secret among its own copies.
			stays := func(after string, uid types.UID) {
				t.Helper()
				time.Sleep(3 * time.Second)
				s, err := direct.CoreV1().Secrets(ns).Get(ctx, name, metav1.GetOptions{})
				if err != nil {
					t.Fatalf("after %s: the Git token is gone: %v", after, err)
				}
				if string(s.Data["token"]) != tc.token {
					t.Fatalf("after %s: the Git token has changed", after)
				}
				if s.UID != uid {
					t.Fatalf("after %s: the Secret was deleted and made again", after)
				}
				p.endSessionOf(t, namespacesPath)
				time.Sleep(2 * time.Second)
			}
			stays("the first listing", live.UID)
			c.helm(t, "upgrade", "platform", chart, "-n", ns)
			stays("the upgrade", live.UID)
			s, err := direct.CoreV1().Secrets(ns).Get(ctx, name, metav1.GetOptions{})
			if err != nil {
				t.Fatal(err)
			}
			if string(s.Data["admin-username"]) != "admin" || string(s.Data["admin-password"]) != "read-by-nobody" {
				t.Fatal("after the upgrade: the Secret lacks the admin credential")
			}
			c.helm(t, "rollback", "platform", "1", "-n", ns)
			stays("the rollback", live.UID)
			c.helm(t, "upgrade", "platform", chart, "-n", ns)
			stays("the second upgrade", live.UID)
			c.helm(t, "upgrade", "platform", chart, "-n", ns)
			stays("the third upgrade", live.UID)
			p.endSession(t)
			stays("the next Secret session", live.UID)
			if got := jobs(); got != tc.jobs {
				t.Errorf("%d Jobs ran, want %d", got, tc.jobs)
			}
		})
	}
}
