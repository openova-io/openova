package closure

import (
	"context"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"net/http"
	"net/http/cgi" // #nosec G504 -- a test server for git http-backend; Go is far past 1.6.3
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/openova-io/openova/core/controllers/pkg/release"
)

// gitea serves the two things --pack-repo uses: the repository API of Gitea
// (GET a repository, POST one into an organisation) and Git over HTTP, by
// git http-backend, over bare repositories in a folder. Every request needs
// the login.
type gitea struct {
	srv   *httptest.Server
	root  string
	login string
	mu    sync.Mutex
	calls []string // "<method> <path>" of every request
}

func newGitea(t *testing.T, login string) *gitea { return startGitea(t, login, false) }

// startGitea starts the Gitea of the test, over TLS with a certificate no
// authority signs when withTLS is set.
func startGitea(t *testing.T, login string, withTLS bool) *gitea {
	git, err := exec.LookPath("git")
	if err != nil {
		t.Fatalf("git is needed: %v", err)
	}
	g := &gitea{root: t.TempDir(), login: login}
	backend := &cgi.Handler{Path: git, Args: []string{"http-backend"}, Root: "/",
		Env: []string{"GIT_PROJECT_ROOT=" + g.root, "GIT_HTTP_EXPORT_ALL=1"}}
	g.srv = httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		g.mu.Lock()
		g.calls = append(g.calls, r.Method+" "+r.URL.Path)
		g.mu.Unlock()
		if r.Header.Get("Authorization") != "Basic "+g.login {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		dir := filepath.Join(g.root, "openova", "provider-pack")
		switch {
		case r.URL.Path == "/api/v1/repos/openova/provider-pack" && r.Method == http.MethodGet:
			if _, err := os.Stat(dir); err != nil {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.WriteHeader(http.StatusOK)
		case r.URL.Path == "/api/v1/orgs/openova/repos" && r.Method == http.MethodPost:
			for _, args := range [][]string{{"init", "-q", "--bare", dir}, {"-C", dir, "config", "http.receivepack", "true"}} {
				cmd := exec.Command(git, args...) // #nosec G204 -- the test's own git
				if out, err := cmd.CombinedOutput(); err != nil {
					t.Errorf("git %v: %v %s", args, err, out)
				}
			}
			w.WriteHeader(http.StatusCreated)
		case strings.HasPrefix(r.URL.Path, "/api/"):
			w.WriteHeader(http.StatusNotFound)
		default:
			backend.ServeHTTP(w, r)
		}
	}))
	if withTLS {
		g.srv.StartTLS()
	} else {
		g.srv.Start()
	}
	t.Cleanup(g.srv.Close)
	return g
}

func (g *gitea) log() []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return append([]string(nil), g.calls...)
}

func gitOut(t *testing.T, dir string, args ...string) string {
	out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput() // #nosec G204 -- the test's own git
	if err != nil {
		t.Fatalf("git %v: %v %s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// TestPackRepoPushIsIdempotent: the first run creates the absent repository
// and pushes the pack's files as the tag v<version>, every one of them, also
// modules/main.tf, which the pack's own .gitignore names; a second run pushes
// nothing; with the tag removed, a run pushes the same commit again.
func TestPackRepoPushIsIdempotent(t *testing.T) {
	x := newFixture(t)
	login := base64.StdEncoding.EncodeToString([]byte("gitea_admin:pw"))
	g := newGitea(t, login)
	run := func() string {
		o := x.opts(t)
		p, err := newPackRepo(g.srv.URL+"/openova/provider-pack", "", login, "git")
		if err != nil {
			t.Fatal(err)
		}
		o.Pack = p
		ev, err := Run(context.Background(), o)
		if err != nil {
			t.Fatal(err)
		}
		return ev[len(ev)-1]
	}
	first := run()
	bare := filepath.Join(g.root, "openova", "provider-pack")
	commit := gitOut(t, bare, "rev-parse", "refs/tags/v"+version)
	want := "pack repository " + g.srv.URL + "/openova/provider-pack: pushed " + packRep + "@" + x.pack + " as the tag v" + version + " (commit " + commit + ")"
	if first != want {
		t.Fatalf("evidence %q; want %q", first, want)
	}
	var files []string
	for n := range x.packFiles {
		at := "infra/providers/local/" + n // contract C6: the path a Workspace names
		files = append(files, at)
		if got := gitOut(t, bare, "show", commit+":"+at); got+"\n" != x.packFiles[n] {
			t.Fatalf("%s holds %q, want %q", n, got, x.packFiles[n])
		}
	}
	sort.Strings(files)
	if got := strings.Split(gitOut(t, bare, "ls-tree", "-r", "--name-only", commit), "\n"); !reflect.DeepEqual(got, files) {
		t.Fatalf("the tag's tree holds %q, want %q", got, files)
	}
	if posts := strings.Count(strings.Join(g.log(), "\n"), "POST /api/v1/orgs/openova/repos"); posts != 1 {
		t.Fatalf("the repository was created %d times", posts)
	}
	n := len(g.log())
	second := run()
	if second != "pack repository "+g.srv.URL+"/openova/provider-pack: the tag v"+version+" exists; nothing pushed" ||
		has(g.log()[n:], "git-receive-pack") || has(g.log()[n:], "POST /api/") {
		t.Fatalf("second run: %q, requests %q", second, g.log()[n:])
	}
	gitOut(t, bare, "tag", "-d", "v"+version)
	if third := run(); third != first || gitOut(t, bare, "rev-parse", "refs/tags/v"+version) != commit {
		t.Fatalf("a push again gave %q, want %q", third, first)
	}
}

// TestPackRepoRefusals: the pack repository needs one provider pack, an
// http address without a login in it, and the login the server takes.
func TestPackRepoRefusals(t *testing.T) {
	x := newFixture(t)
	login := base64.StdEncoding.EncodeToString([]byte("gitea_admin:pw"))
	g := newGitea(t, login)
	for _, c := range []struct{ name, address, path, login, want string }{
		{"a pack the release does not list", g.srv.URL + "/openova/provider-pack", "openova-io/provider-packs/other", login,
			"--pack-repo: the release 1.2.3 lists the provider packs [" + packRep + "]; --pack-path \"openova-io/provider-packs/other\" must name one of them"},
		{"a wrong login", g.srv.URL + "/openova/provider-pack", "", base64.StdEncoding.EncodeToString([]byte("gitea_admin:no")),
			"--pack-repo: GET " + g.srv.URL + "/api/v1/repos/openova/provider-pack answered HTTP 401"},
	} {
		o := x.opts(t)
		p, err := newPackRepo(c.address, c.path, c.login, "git")
		if err != nil {
			t.Fatal(err)
		}
		o.Pack = p
		if _, err := Run(context.Background(), o); err == nil || err.Error() != c.want {
			t.Errorf("%s: error %v; want %q", c.name, err, c.want)
		}
	}
	if _, err := os.Stat(filepath.Join(g.root, "openova", "provider-pack")); err == nil {
		t.Fatal("a refused run created the repository")
	}
	// A release of two provider packs and no --pack-path: refused, naming both; with --pack-path, the tag is pushed.
	other := x.origin.artifact("openova-io/provider-packs/other", tgz(t, map[string]string{"other.yaml": "o\n"}))
	x.publish(t, "1.2.4", append(append([]release.Artifact{}, x.arts...),
		release.Artifact{Path: "openova-io/provider-packs/other", Digest: other, Kind: release.KindProviderPack}))
	for _, c := range []struct{ path, want string }{
		{"", "--pack-repo: the release 1.2.4 lists the provider packs [" + packRep + " openova-io/provider-packs/other]; --pack-path \"\" must name one of them"},
		{"openova-io/provider-packs/other", ""},
	} {
		o := x.opts(t)
		o.Version = "1.2.4"
		p, err := newPackRepo(g.srv.URL+"/openova/provider-pack", c.path, login, "git")
		if err != nil {
			t.Fatal(err)
		}
		o.Pack = p
		_, err = Run(context.Background(), o)
		if (c.want == "" && err != nil) || (c.want != "" && (err == nil || err.Error() != c.want)) {
			t.Errorf("--pack-path %q: error %v; want %q", c.path, err, c.want)
		}
	}
	// Each pack of the release lies in its own folder.
	for at, want := range map[string]string{"other/other.yaml": "o", "local/pack.yaml": "kind: ProviderPack"} {
		if got := gitOut(t, filepath.Join(g.root, "openova", "provider-pack"), "show", "v1.2.4:infra/providers/"+at); got != want {
			t.Fatalf("the tag v1.2.4 holds %s %q, want %q", at, got, want)
		}
	}
	for _, c := range []struct{ address, want string }{
		{"file:///srv/openova/provider-pack", "is not an http or https address"},
		{"http://gitea_admin:pw@gitea/openova/provider-pack", "carries a login"},
		{"http://gitea/provider-pack", "does not end in /<owner>/<repository>"},
	} {
		if _, err := newPackRepo(c.address, "", login, "git"); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: error %v; want %q", c.address, err, c.want)
		}
	}
}

// TestExtractPackStaysInside: a pack entry that would land outside the tree,
// or that is not a regular file, is refused; so is a path with a part named
// .git at any depth, a folder or a regular file, which git would not push.
func TestExtractPackStaysInside(t *testing.T) {
	for _, name := range []string{".git/config", "vendor/m/.git/notes", "sub/.git", "m/.GIT/x"} {
		x := newFixture(t)
		d := x.dest.artifact(packRep, tgz(t, map[string]string{"ok.yaml": "a: 1\n", name: "x"}))
		o := x.opts(t)
		want := "the provider pack " + packRep + "@" + d + " holds \"" + name + "\", a path with a part named .git, which git does not push: refused"
		if err := o.extractPack(context.Background(), releaseArtifact(packRep, d), filepath.Join(t.TempDir(), "tree")); err == nil || err.Error() != want {
			t.Errorf("%s: error %v", name, err)
		}
	}
	for _, name := range []string{"../evil", "/etc/evil", "a/../../evil"} {
		x := newFixture(t)
		d := x.dest.artifact(packRep, tgz(t, map[string]string{"ok.yaml": "a: 1\n", name: "x"}))
		o := x.opts(t)
		dir := filepath.Join(t.TempDir(), "tree")
		err := o.extractPack(context.Background(), releaseArtifact(packRep, d), dir)
		if err == nil || !strings.Contains(err.Error(), "which is not a regular file inside the pack") {
			t.Errorf("%s: error %v", name, err)
		}
		if _, err := os.Stat(filepath.Join(filepath.Dir(dir), "evil")); err == nil {
			t.Errorf("%s: written outside the tree", name)
		}
	}
	x := newFixture(t)
	d := x.dest.artifact(packRep, tgz(t, map[string]string{"a/b.yaml": "b\n"}))
	o := x.opts(t)
	dir := filepath.Join(t.TempDir(), "tree")
	if err := o.extractPack(context.Background(), releaseArtifact(packRep, d), dir); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(dir, "a", "b.yaml")) // #nosec G304 -- the file the test extracted
	if err != nil || string(b) != "b\n" {
		t.Fatalf("a/b.yaml: %q, %v", b, err)
	}
}

// TestPackRepoKeepsVerification: git of --pack-repo checks the certificate
// of the Gitea whatever the environment or a repository's configuration says
// (GIT_SSL_NO_VERIFY, GIT_CONFIG_PARAMETERS, a local http.sslVerify false),
// and dials no proxy the environment names; with the certificate trusted the
// same call passes, so the refusal is the certificate's. The Go clients of
// the Gitea API and of a registry verify and use no proxy of the environment.
func TestPackRepoKeepsVerification(t *testing.T) {
	login := base64.StdEncoding.EncodeToString([]byte("gitea_admin:pw"))
	g := startGitea(t, login, true)
	gitOut(t, g.root, "init", "-q", "--bare", filepath.Join(g.root, "openova", "provider-pack"))
	work := t.TempDir()
	gitOut(t, work, "init", "-q")
	gitOut(t, work, "config", "http.sslVerify", "false")
	t.Setenv("GIT_SSL_NO_VERIFY", "1")
	t.Setenv("GIT_CONFIG_PARAMETERS", "'http.sslverify'='false'")
	for _, k := range []string{"http_proxy", "https_proxy", "HTTPS_PROXY", "all_proxy", "ALL_PROXY"} {
		t.Setenv(k, "http://127.0.0.1:9") // the discard port: nothing answers there
	}
	p, err := newPackRepo(g.srv.URL+"/openova/provider-pack", "", login, "git")
	if err != nil {
		t.Fatal(err)
	}
	if out, err := p.run(context.Background(), work, "ls-remote", p.url); err == nil || !strings.Contains(out, "certificate") {
		t.Fatalf("git reached a Gitea whose certificate nobody trusts: %v %s", err, out)
	}
	ca := filepath.Join(t.TempDir(), "gitea.pem")
	if err := os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: g.srv.Certificate().Raw}), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_SSL_CAINFO", ca)
	if out, err := p.run(context.Background(), work, "ls-remote", p.url); err != nil {
		t.Fatalf("with the certificate trusted, through no proxy: %v %s", err, out)
	}
	r, err := newRegistry("registry.alpha.example.org", "https", "", "")
	if err != nil {
		t.Fatal(err)
	}
	for name, c := range map[string]*http.Client{"the Gitea API": p.client, "a registry": r.client} {
		tr, ok := c.Transport.(*http.Transport)
		if !ok || tr.Proxy != nil || tr.TLSClientConfig == nil || tr.TLSClientConfig.InsecureSkipVerify {
			t.Errorf("the client of %s may use a proxy of the environment or skip the certificate check", name)
		}
	}
}

// TestPackRepoNeverLeavesTLS: a Gitea reached over https that redirects to
// plain http is not followed, by the Gitea API client nor by git, whatever
// GIT_ALLOW_PROTOCOL says; the plain-http address is never dialled.
func TestPackRepoNeverLeavesTLS(t *testing.T) {
	login := base64.StdEncoding.EncodeToString([]byte("gitea_admin:pw"))
	plain := newGitea(t, login)
	gitOut(t, plain.root, "init", "-q", "--bare", filepath.Join(plain.root, "openova", "provider-pack"))
	front := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, plain.srv.URL+r.URL.RequestURI(), http.StatusFound)
	}))
	t.Cleanup(front.Close)
	ca := filepath.Join(t.TempDir(), "front.pem")
	if err := os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: front.Certificate().Raw}), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_SSL_CAINFO", ca)
	t.Setenv("GIT_ALLOW_PROTOCOL", "http:https")
	p, err := newPackRepo(front.URL+"/openova/provider-pack", "", login, "git")
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(front.Certificate())
	p.client.Transport.(*http.Transport).TLSClientConfig.RootCAs = pool
	if err := p.ensure(context.Background()); !errors.Is(err, errLeavesTLS) {
		t.Fatalf("the Gitea API client: %v", err)
	}
	if out, err := p.run(context.Background(), t.TempDir(), "ls-remote", p.url); err == nil {
		t.Fatalf("git followed an https address to plain http: %s", out)
	}
	if calls := plain.log(); len(calls) != 0 {
		t.Fatalf("the plain-http Gitea was dialled: %q", calls)
	}
}
