package releasebuild

import (
	"context"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestResolver: the digest of a manifest by tag and by digest, behind a
// Bearer challenge whose token service takes the Docker login of the host;
// a manifest the registry does not hold and a digest that differs fail.
func TestResolver(t *testing.T) {
	login := base64.StdEncoding.EncodeToString([]byte("robot:secret"))
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/token":
			if r.Header.Get("Authorization") != "Basic "+login || r.URL.Query().Get("scope") != "repository:team/app:pull" {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			_, _ = w.Write([]byte(`{"token":"t1"}`))
		case r.Header.Get("Authorization") != "Bearer t1":
			w.Header().Set("Www-Authenticate", `Bearer realm="`+srv.URL+`/token",service="reg",scope="repository:team/app:pull"`)
			w.WriteHeader(http.StatusUnauthorized)
		case r.Method == http.MethodHead && r.URL.Path == "/v2/team/app/manifests/1.0" && strings.Contains(r.Header.Get("Accept"), "application/vnd.oci.image.index.v1+json"):
			w.Header().Set("Docker-Content-Digest", dg("1"))
		case r.URL.Path == "/v2/team/app/manifests/"+dg("1"):
			w.Header().Set("Docker-Content-Digest", dg("1"))
		case r.URL.Path == "/v2/team/app/manifests/nodigest":
			// an answer without the digest header
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "config.json"), []byte(`{"auths":{"https://reg.example":{"auth":"`+login+`"}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DOCKER_CONFIG", dir)
	rs := newResolver()
	rs.base = func(string) string { return srv.URL }
	ctx := context.Background()
	for _, c := range []struct {
		r          ref
		want, fail string
	}{
		{ref{Host: "reg.example", Repo: "team/app", Tag: "1.0"}, dg("1"), ""},
		{ref{Host: "reg.example", Repo: "team/app", Tag: "1.0", Digest: dg("1")}, dg("1"), ""},
		{ref{Host: "reg.example", Repo: "team/app", Tag: "nodigest"}, "", `the registry answered the digest ""`},
		{ref{Host: "reg.example", Repo: "team/app", Tag: "2.0"}, "", "reg.example/team/app:2.0: the registry answered 404 Not Found"},
		{ref{Host: "reg.example", Repo: "team/app", Tag: "1.0", Digest: dg("2")}, "", "the registry answered 404 Not Found"},
		{ref{Host: "other.example", Repo: "team/app", Tag: "1.0"}, "", "the token service " + srv.URL + "/token answered 403 Forbidden"},
	} {
		got, err := rs.Resolve(ctx, c.r)
		if c.fail != "" {
			if err == nil || !strings.Contains(err.Error(), c.fail) {
				t.Errorf("%s: %q, %v; want the error %q", c.r, got, err, c.fail)
			}
			continue
		}
		if err != nil || got != c.want {
			t.Errorf("%s: %q, %v; want %s", c.r, got, err, c.want)
		}
	}
}

// TestResolverRetries: an answer 429 or 5xx, of the registry and of its token
// service, is asked again; any other answer is not; a registry that keeps
// answering 429, or asks for a wait beyond the longest one, fails with that
// status.
func TestResolverRetries(t *testing.T) {
	t.Setenv("DOCKER_CONFIG", t.TempDir())
	for _, c := range []struct {
		name       string
		answers    []int // of the registry, the last one repeated; 200 gives the digest
		retryAfter string
		tokens     []int // of the token service; none: the registry asks for no token
		asked      int   // requests to the registry
		fail       string
	}{
		{"429, then the digest", []int{429, 200}, "", nil, 2, ""},
		{"502 and 503, then the digest", []int{502, 503, 200}, "", nil, 3, ""},
		{"429 for ever", []int{429}, "", nil, attempts, "the registry answered 429 Too Many Requests"},
		{"404 is final", []int{404, 200}, "", nil, 1, "the registry answered 404 Not Found"},
		{"a wait beyond the longest", []int{429, 200}, "3600", nil, 1, "the registry answered 429 Too Many Requests"},
		{"the token service answers 429 once", []int{200}, "", []int{429, 200}, 2, ""},
	} {
		asked, tokens := 0, 0
		var srv *httptest.Server
		srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/token" {
				tokens++
				w.WriteHeader(c.tokens[min(tokens, len(c.tokens))-1])
				_, _ = w.Write([]byte(`{"token":"t"}`))
				return
			}
			asked++
			if c.tokens != nil && r.Header.Get("Authorization") == "" {
				w.Header().Set("Www-Authenticate", `Bearer realm="`+srv.URL+`/token"`)
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			if c.retryAfter != "" {
				w.Header().Set("Retry-After", c.retryAfter)
			}
			w.Header().Set("Docker-Content-Digest", dg("1"))
			w.WriteHeader(c.answers[min(asked, len(c.answers))-1])
		}))
		rs := newResolver()
		rs.wait = time.Millisecond
		rs.base = func(string) string { return srv.URL }
		got, err := rs.Resolve(context.Background(), ref{Host: "reg.example", Repo: "team/app", Tag: "1.0"})
		srv.Close()
		if asked != c.asked {
			t.Errorf("%s: the registry was asked %d times, want %d", c.name, asked, c.asked)
		}
		if c.fail == "" && (err != nil || got != dg("1")) || c.fail != "" && (err == nil || !strings.Contains(err.Error(), c.fail)) {
			t.Errorf("%s: %q, %v; want the error %q", c.name, got, err, c.fail)
		}
	}
}

// TestRetryAfter: seconds or a date; anything else asks for no wait.
func TestRetryAfter(t *testing.T) {
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	for in, want := range map[string]time.Duration{
		"": 0, "7": 7 * time.Second, "-3": 0, "soon": 0, now.Add(9 * time.Second).Format(http.TimeFormat): 9 * time.Second,
	} {
		if got := retryAfter(in, now); got != want {
			t.Errorf("%q: %s, want %s", in, got, want)
		}
	}
}
