package connector

import (
	"context"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"sort"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	git "github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/filemode"
	"github.com/go-git/go-git/v5/plumbing/format/pktline"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/go-git/go-git/v5/plumbing/protocol/packp"
	"github.com/go-git/go-git/v5/plumbing/protocol/packp/capability"
	"github.com/go-git/go-git/v5/plumbing/transport"
	"github.com/go-git/go-git/v5/plumbing/transport/server"
	"github.com/go-git/go-git/v5/storage/memory"
)

// rule returns the rule err names, or "" when err is not a refusal.
func rule(err error) string {
	if rf := (*Refusal)(nil); errors.As(err, &rf) {
		return rf.Rule
	}
	return ""
}

func TestIPLiteralIsRefused(t *testing.T) {
	for i, raw := range []string{"https://10.0.0.1/repo.git", "https://93.184.216.34/repo.git", "https://[::1]/repo.git",
		"https://[fd00::1]:443/repo.git", "https://2130706433/repo.git", "https://0x7f.1/repo.git", "https://127.1/repo.git"} {
		_, err := CheckURL(raw)
		if rule(err) != "2" {
			t.Errorf("CheckURL(%s) = %v, want a refusal by rule 2", raw, err)
		}
		// The four addresses are named as such; the numbers a resolver might read as one are not DNS names.
		if i < 4 && (err == nil || !strings.Contains(err.Error(), "is an IP address")) {
			t.Errorf("CheckURL(%s) = %v, want the reason to name an IP address", raw, err)
		}
	}
	f, _ := NewFence()
	if _, err := f.dial(context.Background(), &net.Dialer{}, "tcp", "10.0.0.1:443"); rule(err) != "2" {
		t.Errorf("dialling an IP literal gave %v, want a refusal by rule 2", err)
	}
	if _, err := CheckURL("https://git.example.com/team/repo.git"); err != nil {
		t.Errorf("a DNS name was refused: %v", err)
	}
}

// TestIPv4InsideIPv6IsRefused: an IPv6 address that carries an IPv4 one, IPv4-compatible
// (::/96) or SIIT (::ffff:0:0:0/96), is refused by rule 3 itself, not only by the cluster fence.
func TestIPv4InsideIPv6IsRefused(t *testing.T) {
	f, err := NewFence("10.42.0.0/16")
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range []string{"::a9fe:a9fe", "::7f00:1", "::808:808", "::ffff:0:a9fe:a9fe", "::ffff:0:7f00:1", "::ffff:0:808:808"} {
		if err := f.Check(netip.MustParseAddr(a)); rule(err) != "3" {
			t.Errorf("Check(%s) = %v, want a refusal by rule 3", a, err)
		}
	}
}

func TestPrivateAddressBehindAPublicNameIsRefused(t *testing.T) {
	f, err := NewFence("10.42.0.0/16", "10.96.0.0/12")
	if err != nil {
		t.Fatal(err)
	}
	f.resolve = func(context.Context, string) ([]netip.Addr, error) {
		return []netip.Addr{netip.MustParseAddr("93.184.216.34"), netip.MustParseAddr("10.0.0.5")}, nil
	}
	if _, err := f.dial(context.Background(), &net.Dialer{Timeout: time.Second}, "tcp", "git.example.com:443"); rule(err) != "3" || !strings.Contains(err.Error(), "10.0.0.5") {
		t.Errorf("a name resolving to a private address gave %v, want a refusal by rule 3", err)
	}
	for _, a := range []string{"127.0.0.1", "169.254.169.254", "10.42.3.4", "10.100.0.1", "172.16.0.1", "192.168.1.1", "100.64.0.1",
		"0.1.2.3", "224.0.0.1", "::1", "fe80::1", "fd00::1", "::ffff:10.0.0.1", "64:ff9b::a00:1", "2001:db8::1", "2002:a00:1::1", "198.18.0.1"} {
		if err := f.Check(netip.MustParseAddr(a)); rule(err) != "3" {
			t.Errorf("Check(%s) = %v, want a refusal by rule 3", a, err)
		}
	}
	for _, a := range []string{"93.184.216.34", "140.82.112.3", "2606:4700::6810:84e5"} {
		if err := f.Check(netip.MustParseAddr(a)); err != nil {
			t.Errorf("Check(%s) refused a public address: %v", a, err)
		}
	}
	// A refusal names the class of the address, so a person reads why.
	for a, class := range map[string]string{"127.0.0.1": "loopback", "::1": "loopback", "169.254.169.254": "link-local",
		"fe80::1": "link-local", "10.0.0.5": "private", "198.18.0.1": "reserved range"} {
		if err := f.Check(netip.MustParseAddr(a)); err == nil || !strings.Contains(err.Error(), class) {
			t.Errorf("Check(%s) = %v, want the reason to name a %s address", a, err, class)
		}
	}
	// A cluster range is refused even where it is public address space.
	pub, err := NewFence("93.184.0.0/16")
	if err != nil {
		t.Fatal(err)
	}
	if err := pub.Check(netip.MustParseAddr("93.184.216.34")); rule(err) != "3" || !strings.Contains(err.Error(), "cluster range") {
		t.Errorf("an address in a public cluster range gave %v, want a refusal by rule 3", err)
	}
	// End to end: the test server is on loopback, which the fence refuses at the dial.
	ts, url, tlsConf := gitServer(t, testRepo(t, map[string]string{"a.md": "alpha"}), nil)
	ts.fence.allow = nil
	_, err = FetchGit(context.Background(), ts.fence, tlsConf, GitSource{URL: url, Ref: "main"}, limits(), discard)
	if rule(err) != "3" || ts.hits.Load() != 0 {
		t.Errorf("a fetch from a loopback address gave %v after %d requests, want a refusal by rule 3 before any", err, ts.hits.Load())
	}
}

func TestRedirectToAnotherHostIsRefused(t *testing.T) {
	ts, url, tlsConf := gitServer(t, testRepo(t, map[string]string{"a.md": "alpha"}), func(w http.ResponseWriter, r *http.Request) bool {
		if strings.HasSuffix(r.URL.Path, "/info/refs") {
			http.Redirect(w, r, "https://other.example.org/repo.git/info/refs?service=git-upload-pack", http.StatusFound)
			return true
		}
		return false
	})
	_, err := FetchGit(context.Background(), ts.fence, tlsConf, GitSource{URL: url, Ref: "main"}, limits(), discard)
	if rule(err) != "4" || !strings.Contains(err.Error(), "other.example.org") {
		t.Errorf("a redirect to another host gave %v, want a refusal by rule 4", err)
	}
	// A redirect on the same host is followed three times, not four.
	ts, url, tlsConf = gitServer(t, testRepo(t, map[string]string{"a.md": "alpha"}), func(w http.ResponseWriter, r *http.Request) bool {
		if strings.HasSuffix(r.URL.Path, "/info/refs") {
			http.Redirect(w, r, "/hop"+fmt.Sprint(ts.hits.Load())+r.URL.Path+"?"+r.URL.RawQuery, http.StatusFound)
			return true
		}
		return false
	})
	_, err = FetchGit(context.Background(), ts.fence, tlsConf, GitSource{URL: url, Ref: "main"}, limits(), discard)
	if rule(err) != "4" || ts.hits.Load() != MaxRedirects+1 {
		t.Errorf("a redirect loop gave %v after %d requests, want a refusal by rule 4 after %d", err, ts.hits.Load(), MaxRedirects+1)
	}
	// A redirect on the same host to an address with a user and password is refused by rule 1,
	// and the password is not echoed. A redirect to plain http fails the fetch before a second
	// request: the library refuses the downgrade first, Remote.redirect is the second layer
	// (TestRedirectRules).
	for to, want := range map[string]string{"http://%s%s": "", "https://alice:s3cret-pass@%s%s": "1"} {
		ts, url, tlsConf = gitServer(t, testRepo(t, map[string]string{"a.md": "alpha"}), func(w http.ResponseWriter, r *http.Request) bool {
			if strings.HasSuffix(r.URL.Path, "/info/refs") {
				http.Redirect(w, r, fmt.Sprintf(to, r.Host, r.URL.Path), http.StatusFound)
				return true
			}
			return false
		})
		_, err = FetchGit(context.Background(), ts.fence, tlsConf, GitSource{URL: url, Ref: "main"}, limits(), discard)
		if err == nil || (want != "" && rule(err) != want) || strings.Contains(err.Error(), "s3cret-pass") || ts.hits.Load() != 1 {
			t.Errorf("a redirect to %s gave %v after %d requests, want a failure without the password after one", to, err, ts.hits.Load())
		}
	}
}

// TestRedirectRules: each redirect is checked again by the client's own rule, whatever the
// library checks before it: plain http, a user or password, another host and one hop too many.
func TestRedirectRules(t *testing.T) {
	f, _ := NewFence()
	get := func(raw string) *http.Request {
		req, err := http.NewRequest(http.MethodGet, raw, nil)
		if err != nil {
			t.Fatal(err)
		}
		return req
	}
	first := []*http.Request{get("https://git.example.com/a")}
	many := make([]*http.Request, MaxRedirects+1)
	for i := range many {
		many[i] = first[0]
	}
	for _, c := range []struct {
		to   string
		via  []*http.Request
		want string
	}{
		{"https://git.example.com/b", first, ""},
		{"https://GIT.example.com/b", first, ""},
		{"http://git.example.com/b", first, "1"},
		{"https://alice:s3cret-pass@git.example.com/b", first, "1"},
		{"https://other.example.org/b", first, "4"},
		{"https://git.example.com/b", many, "4"},
	} {
		r := NewRemote(f, nil, 1<<20)
		err := r.redirect(get(c.to), c.via)
		if rule(err) != c.want || (err != nil && strings.Contains(err.Error(), "s3cret-pass")) {
			t.Errorf("a redirect to %s after %d hops gave %v, want rule %q", c.to, len(c.via), err, c.want)
		}
		if (c.want == "") != (r.Tripped() == nil) {
			t.Errorf("a redirect to %s: the remote's trip is %v", c.to, r.Tripped())
		}
	}
}

// TestDeepTreeIsBounded: a tree nesting more than MaxDepth directories fails the walk by rule 8.
func TestDeepTreeIsBounded(t *testing.T) {
	for depth, want := range map[int]string{MaxDepth: "", MaxDepth + 1: "8"} {
		files := map[string]string{strings.Repeat("d/", depth) + "a.md": "alpha"}
		s := testRepo(t, files)
		repo, err := git.Open(s, nil)
		if err != nil {
			t.Fatal(err)
		}
		tr, err := repo.TreeObject(tree(t, s, files))
		if err != nil {
			t.Fatal(err)
		}
		w := &walker{repo: repo, lim: limits(), emit: discard}
		if err := w.tree(tr, "", 0); rule(err) != want || (want == "" && err != nil) || (want == "" && w.count != 1) {
			t.Errorf("a file under %d directories gave %v (%d items), want rule %q", depth, err, w.count, want)
		}
	}
}

func TestOptionLikeRefIsRefused(t *testing.T) {
	for _, ref := range []string{"--upload-pack=touch /tmp/x", "-n", "main..other", "HEAD@{1}", "a b", "x.lock", "a:b", "a^", "/main", "main/", ".x", "a\nb", ""} {
		if err := CheckRef(ref); rule(err) != "5" {
			t.Errorf("CheckRef(%q) = %v, want a refusal by rule 5", ref, err)
		}
	}
	for _, ref := range []string{"main", "release/1.2", "v1.0.0", "feature-x"} {
		if err := CheckRef(ref); err != nil {
			t.Errorf("CheckRef(%q) refused a name: %v", ref, err)
		}
	}
	ts, url, tlsConf := gitServer(t, testRepo(t, map[string]string{"a.md": "alpha"}), nil)
	_, err := FetchGit(context.Background(), ts.fence, tlsConf, GitSource{URL: url, Ref: "--upload-pack=x"}, limits(), discard)
	if rule(err) != "5" || ts.hits.Load() != 0 {
		t.Errorf("an option-like ref gave %v after %d requests, want a refusal by rule 5 before any", err, ts.hits.Load())
	}
}

func TestQueryStringNameIsRefused(t *testing.T) {
	for _, raw := range []string{"https://git.example.com/repo.git?name=../../etc/passwd", "https://git.example.com/repo.git?", "https://git.example.com/repo.git#x"} {
		if _, err := CheckURL(raw); rule(err) != "6" {
			t.Errorf("CheckURL(%s) = %v, want a refusal by rule 6", raw, err)
		}
	}
	u, err := CheckURL("https://git.example.com/team/guide.md")
	if err != nil || Title(u) != "guide.md" {
		t.Errorf("the title of a path is %v, %v", u, err)
	}
}

func TestSchemeAndUserinfoAreRefusedWithoutEcho(t *testing.T) {
	for _, raw := range []string{"http://git.example.com/r.git", "file:///etc/passwd", "ssh://git.example.com/r.git", "ext::sh -c x",
		"https://alice:s3cret-pass@git.example.com/r.git", "https://alice:s3cret-pass@git.example.com/%zz"} {
		_, err := CheckURL(raw)
		if rule(err) != "1" || strings.Contains(err.Error(), "s3cret-pass") {
			t.Errorf("CheckURL(%s) = %v, want a refusal by rule 1 that does not echo the password", raw, err)
		}
	}
}

func TestTheCredentialIsNeverEchoed(t *testing.T) {
	const cred = "alice:s3cret-token-9f2"
	sent := base64.StdEncoding.EncodeToString([]byte(cred))
	for _, status := range []int{http.StatusInternalServerError, http.StatusUnauthorized, http.StatusForbidden, http.StatusTeapot} {
		var got atomic.Value
		ts, url, tlsConf := gitServer(t, testRepo(t, map[string]string{"a.md": "alpha"}), func(w http.ResponseWriter, r *http.Request) bool {
			got.Store(r.Header.Get("Authorization"))
			// An echoing remote: the request's credential in the header, the body and the address.
			w.Header().Set("WWW-Authenticate", "Basic realm=\""+r.Header.Get("Authorization")+"\"")
			w.Header().Set("Location", "https://"+r.Header.Get("Authorization")+"@x/")
			w.WriteHeader(status)
			_, _ = fmt.Fprintf(w, "denied %s for %s %s", r.Header.Get("Authorization"), cred, r.URL)
			return true
		})
		_, err := FetchGit(context.Background(), ts.fence, tlsConf, GitSource{URL: url, Ref: "main", Credential: []byte(cred + "\n")}, limits(), discard)
		if got.Load() != "Basic "+sent {
			t.Fatalf("HTTP %d: the remote did not receive the credential (%v), so the echo is not tested", status, got.Load())
		}
		if err == nil || strings.Contains(err.Error(), "s3cret") || strings.Contains(err.Error(), sent) || strings.Contains(err.Error(), "denied") {
			t.Errorf("HTTP %d: the fetch error %q echoes the remote or the credential", status, err)
		}
	}
	if _, err := basicAuth([]byte("a:b\nc")); err == nil || strings.Contains(err.Error(), "a:b") {
		t.Errorf("a credential of two lines gave %v", err)
	}
	if a, _ := basicAuth([]byte(" tok \n")); a == nil || a.String() != "http-basic-auth - git:*******" {
		t.Errorf("a bare token is %v, want the user git", a)
	}
}

func TestFetchGitItems(t *testing.T) {
	repo := testRepo(t, map[string]string{
		"README.md":       "top",
		"docs/a.md":       "alpha",
		"docs/deep/b.txt": "beta",
		"docs/logo.png":   "\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR",
		"docs/empty.md":   "",
		"docs/link.md":    "symlink:../../../etc/passwd",
		"vendor":          "submodule",
	})
	ts, url, tlsConf := gitServer(t, repo, nil)
	got := map[string]string{}
	emit := func(it Item) error { got[it.Path] = string(it.Content); return nil }
	n, err := FetchGit(context.Background(), ts.fence, tlsConf, GitSource{URL: url, Ref: "main", Paths: []string{"docs/**"}}, limits(), emit)
	if err != nil || n != 2 || got["docs/a.md"] != "alpha" || got["docs/deep/b.txt"] != "beta" || len(got) != 2 {
		t.Fatalf("FetchGit = %d, %v, items %v; want docs/a.md and docs/deep/b.txt only", n, err, got)
	}
	got = map[string]string{}
	if n, err := FetchGit(context.Background(), ts.fence, tlsConf, GitSource{URL: url, Ref: "main"}, limits(), emit); err != nil || n != 3 || got["README.md"] != "top" {
		t.Errorf("FetchGit with no pattern = %d, %v, %v; want the three text files", n, err, got)
	}
	_, err = FetchGit(context.Background(), ts.fence, tlsConf, GitSource{URL: url, Ref: "nope"}, limits(), emit)
	if err == nil || !strings.Contains(err.Error(), `no branch or tag "nope"`) {
		t.Errorf("a missing ref gave %v", err)
	}
}

func TestDotDotPathFailsTheFetch(t *testing.T) {
	for _, name := range []string{"../escape.md", "a/../../b.md", "./a.md"} {
		ts, url, tlsConf := gitServer(t, testRepo(t, map[string]string{name: "x", "ok.md": "y"}), nil)
		_, err := FetchGit(context.Background(), ts.fence, tlsConf, GitSource{URL: url, Ref: "main"}, limits(), discard)
		if rule(err) != "7" {
			t.Errorf("a tree path %s gave %v, want a refusal by rule 7", name, err)
		}
	}
	for _, p := range []string{"/etc/passwd", "a//b", "a/./b", "", "a\x00b"} {
		if err := CleanPath(p); rule(err) != "7" {
			t.Errorf("CleanPath(%q) = %v", p, err)
		}
	}
}

// A tree naming a directory or file the remote did not send fails the walk: a partial tree
// must never read as a complete fetch that removes the missing items.
func TestMissingObjectFailsTheWalk(t *testing.T) {
	missing := plumbing.NewHash("2222222222222222222222222222222222222222")
	for _, mode := range []filemode.FileMode{filemode.Dir, filemode.Regular} {
		s := testRepo(t, map[string]string{"a.md": "alpha"})
		h := put(t, s, &object.Tree{Entries: []object.TreeEntry{{Name: "gone", Mode: mode, Hash: missing}}})
		repo, err := git.Open(s, nil)
		if err != nil {
			t.Fatal(err)
		}
		tr, err := repo.TreeObject(h)
		if err != nil {
			t.Fatal(err)
		}
		w := &walker{repo: repo, lim: limits(), emit: discard}
		if err := w.tree(tr, "", 0); !errors.Is(err, errNotWhole) {
			t.Errorf("a tree naming a missing %v gave %v, want %v", mode, err, errNotWhole)
		}
	}
}

func TestFetchIsBounded(t *testing.T) {
	ts, url, tlsConf := gitServer(t, testRepo(t, map[string]string{"a.md": "alpha", "b.md": "beta"}), nil)
	cases := map[string]Limits{
		"items":      {MaxItems: 1, MaxItemBytes: 1 << 20, MaxBytes: 1 << 20},
		"item bytes": {MaxItems: 10, MaxItemBytes: 4, MaxBytes: 1 << 20},
		"bytes":      {MaxItems: 10, MaxItemBytes: 1 << 20, MaxBytes: 64},
	}
	for name, lim := range cases {
		if _, err := FetchGit(context.Background(), ts.fence, tlsConf, GitSource{URL: url, Ref: "main"}, lim, discard); rule(err) != "8" {
			t.Errorf("%s: the fetch gave %v, want a refusal by rule 8", name, err)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := FetchGit(ctx, ts.fence, tlsConf, GitSource{URL: url, Ref: "main"}, limits(), discard); err == nil || !strings.Contains(err.Error(), "ran out of time") {
		t.Errorf("a cancelled fetch gave %v", err)
	}
}

func TestPatterns(t *testing.T) {
	for p, names := range map[string][2][]string{
		"docs/**":       {{"docs/a.md", "docs/x/y/z.txt"}, {"doc/a.md", "a.md"}},
		"**/*.md":       {{"a.md", "x/y/a.md"}, {"a.txt", "x/a.mdx"}},
		"docs/*.md":     {{"docs/a.md"}, {"docs/x/a.md"}},
		"guides/**/*.*": {{"guides/a.md", "guides/x/b.txt"}, {"other/a.md"}},
	} {
		if err := CheckPattern(p); err != nil {
			t.Fatalf("CheckPattern(%q) = %v", p, err)
		}
		for _, n := range names[0] {
			if !Matches([]string{p}, n) {
				t.Errorf("%q does not match %q", p, n)
			}
		}
		for _, n := range names[1] {
			if Matches([]string{p}, n) {
				t.Errorf("%q matches %q", p, n)
			}
		}
	}
	for _, p := range []string{"../x", "/x", "a/[", "**/**/**/x", "a**b"} {
		if err := CheckPattern(p); err == nil {
			t.Errorf("CheckPattern(%q) accepted", p)
		}
	}
	if !IsText([]byte("plain words\n")) || IsText([]byte("\x00\x01binary")) || IsText([]byte("%PDF-1.7")) {
		t.Error("IsText misreads")
	}
}

// --- the test Git server -------------------------------------------------------------------

func limits() Limits { return Limits{MaxItems: 100, MaxItemBytes: 1 << 20, MaxBytes: 8 << 20} }

func discard(Item) error { return nil }

type testServer struct {
	fence *Fence
	hits  atomic.Int64
}

// gitServer serves repo over https as example.com/repo.git on loopback, which the returned
// fence resolves and admits; answer, when it returns true, answers a request instead.
func gitServer(t *testing.T, repo *memory.Storage, answer func(http.ResponseWriter, *http.Request) bool) (*testServer, string, *tls.Config) {
	t.Helper()
	ep, err := transport.NewEndpoint("https://example.com/repo.git")
	if err != nil {
		t.Fatal(err)
	}
	srv := server.NewServer(server.MapLoader{ep.String(): repo})
	ts := &testServer{}
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ts.hits.Add(1)
		if answer != nil && answer(w, r) {
			return
		}
		sess, err := srv.NewUploadPackSession(ep, nil)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		switch {
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/repo.git/info/refs"):
			ar, err := sess.AdvertisedReferencesContext(r.Context())
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			ar.Prefix = [][]byte{[]byte("# service=git-upload-pack"), pktline.Flush}
			w.Header().Set("Content-Type", "application/x-git-upload-pack-advertisement")
			_ = ar.Encode(w)
		case r.Method == http.MethodPost && r.URL.Path == "/repo.git/git-upload-pack":
			req := packp.NewUploadPackRequest()
			if err := req.Decode(r.Body); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			// The library's server sends whole histories only; a shallow request is answered
			// with its whole history and an empty list of shallow commits.
			shallow := !req.Depth.IsZero()
			req.Depth = packp.DepthCommits(0)
			req.Capabilities.Delete(capability.Shallow)
			res, err := sess.UploadPack(r.Context(), req)
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			w.Header().Set("Content-Type", "application/x-git-upload-pack-result")
			if shallow {
				_, _ = w.Write([]byte("0000"))
			}
			_ = res.Encode(w)
		default:
			http.NotFound(w, r)
		}
	})
	hs := httptest.NewTLSServer(h)
	t.Cleanup(hs.Close)
	f, err := NewFence("10.42.0.0/16")
	if err != nil {
		t.Fatal(err)
	}
	f.resolve = func(_ context.Context, host string) ([]netip.Addr, error) {
		if host == "example.com" {
			return []netip.Addr{netip.MustParseAddr("127.0.0.1")}, nil
		}
		return nil, errors.New("no such host")
	}
	f.allow = func(a netip.Addr) bool { return a.IsLoopback() }
	ts.fence = f
	port := hs.Listener.Addr().(*net.TCPAddr).Port
	return ts, fmt.Sprintf("https://example.com:%d/repo.git", port), hs.Client().Transport.(*http.Transport).TLSClientConfig
}

// testRepo builds a repository whose branch main holds files: a content "symlink:<target>" is a
// symbolic link and "submodule" a submodule.
func testRepo(t *testing.T, files map[string]string) *memory.Storage {
	t.Helper()
	s := memory.NewStorage()
	sig := object.Signature{Name: "t", Email: "t@example.com", When: time.Unix(1700000000, 0)}
	h := put(t, s, &object.Commit{Author: sig, Committer: sig, Message: "test\n", TreeHash: tree(t, s, files)})
	if err := s.SetReference(plumbing.NewHashReference("refs/heads/main", h)); err != nil {
		t.Fatal(err)
	}
	if err := s.SetReference(plumbing.NewSymbolicReference(plumbing.HEAD, "refs/heads/main")); err != nil {
		t.Fatal(err)
	}
	return s
}

func tree(t *testing.T, s *memory.Storage, files map[string]string) plumbing.Hash {
	sub := map[string]map[string]string{}
	var entries []object.TreeEntry
	for name, content := range files {
		if i := strings.IndexByte(name, '/'); i > 0 {
			if sub[name[:i]] == nil {
				sub[name[:i]] = map[string]string{}
			}
			sub[name[:i]][name[i+1:]] = content
			continue
		}
		mode := filemode.Regular
		switch {
		case content == "submodule":
			entries = append(entries, object.TreeEntry{Name: name, Mode: filemode.Submodule, Hash: plumbing.NewHash("1111111111111111111111111111111111111111")})
			continue
		case strings.HasPrefix(content, "symlink:"):
			mode, content = filemode.Symlink, strings.TrimPrefix(content, "symlink:")
		}
		b := s.NewEncodedObject()
		b.SetType(plumbing.BlobObject)
		w, _ := b.Writer()
		_, _ = w.Write([]byte(content))
		_ = w.Close()
		bh, err := s.SetEncodedObject(b)
		if err != nil {
			t.Fatal(err)
		}
		entries = append(entries, object.TreeEntry{Name: name, Mode: mode, Hash: bh})
	}
	for dir, inner := range sub {
		entries = append(entries, object.TreeEntry{Name: dir, Mode: filemode.Dir, Hash: tree(t, s, inner)})
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name < entries[j].Name })
	return put(t, s, &object.Tree{Entries: entries})
}

func put(t *testing.T, s *memory.Storage, o interface {
	Encode(plumbing.EncodedObject) error
}) plumbing.Hash {
	e := s.NewEncodedObject()
	if err := o.Encode(e); err != nil {
		t.Fatal(err)
	}
	h, err := s.SetEncodedObject(e)
	if err != nil {
		t.Fatal(err)
	}
	return h
}
