package imageorigin

import (
	"context"
	"encoding/base64"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const parent = "parent.example.test"

var one = "sha256:" + strings.Repeat("1", 64)

var projects = map[string]string{"docker.io": "proxy-dockerhub", "registry-1.docker.io": "proxy-dockerhub", "ghcr.io": "proxy-ghcr", "xpkg.upbound.io": "", parent: ""}

// TestOrigin: a path below a project of ours is the registry of the project,
// whichever host names it; one of the parent that nothing translates is
// refused; every other reference stays as it is.
func TestOrigin(t *testing.T) {
	for in, want := range map[string]string{
		parent + "/proxy-dockerhub/library/busybox": "docker.io/library/busybox",
		parent + "/proxy-ghcr/team/app":             "ghcr.io/team/app",
		parent + ":443/proxy-ghcr/team/app":         "ghcr.io/team/app",
		"other.example.org/proxy-ghcr/team/app":     "ghcr.io/team/app",
		parent + "/openova-io/openova/api":          "ghcr.io/openova-io/openova/api",
		"quay.io/team/app":                          "quay.io/team/app",
		"ghcr.io/openova-io/openova/api":            "ghcr.io/openova-io/openova/api",
		parent + "/proxy-unknown/team/app":          "",
		parent + "/team/app":                        "",
		parent + "/proxy-ghcr":                      "",
		"other.example.org/proxy-unknown/team/app":  "",
	} {
		host, repo, _ := strings.Cut(in, "/")
		h, r, err := Origin(parent, projects, host, repo)
		if want == "" {
			if !errors.Is(err, ErrRefused) {
				t.Errorf("%s: %s/%s, %v; want a refusal", in, h, r, err)
			}
			continue
		}
		if err != nil || h+"/"+r != want {
			t.Errorf("%s: %s/%s, %v; want %s", in, h, r, err, want)
		}
	}
}

// counting counts the requests that leave the program and answers 200.
type counting struct{ sent []string }

func (c *counting) RoundTrip(r *http.Request) (*http.Response, error) {
	c.sent = append(c.sent, r.Method+" "+r.URL.String())
	return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody, Header: http.Header{}, Request: r}, nil
}

// TestTransportSendsOnlyTheQuestionOfACheck: what could make a registry fetch
// or send an image is refused before it is sent.
func TestTransportSendsOnlyTheQuestionOfACheck(t *testing.T) {
	for _, c := range []struct {
		method, url string
		sent        bool
	}{
		{"HEAD", "https://ghcr.io/v2/team/app/manifests/1.0", true},
		{"GET", "https://auth.docker.io/token?scope=repository:team/app:pull", true},
		{"HEAD", "https://holder.example.org/v2/proxy-ghcr/team/app/manifests/1.0", true},
		{"GET", "https://ghcr.io/v2/team/app/manifests/1.0", false},
		{"GET", "https://ghcr.io/v2/team/app/blobs/" + one, false},
		{"HEAD", "https://ghcr.io/v2/team/app/blobs/" + one, false},
		{"GET", "https://ghcr.io/v2/_catalog", false},
		{"PUT", "https://ghcr.io/v2/team/app/manifests/1.0", false},
		{"HEAD", "https://" + parent + "/v2/proxy-ghcr/team/app/manifests/1.0", false},
		{"HEAD", "https://" + parent + "/v2/openova-io/openova/api/manifests/1.0", false},
		{"HEAD", "https://" + strings.ToUpper(parent) + ":443/v2/team/app/manifests/1.0", false},
		{"GET", "https://" + parent + "/service/token", false},
		{"HEAD", "https://mirror.example.org/v2/proxy-ghcr/team/app/manifests/1.0", false},
	} {
		next := &counting{}
		client := &http.Client{Transport: Transport{Parent: parent, Next: next, Holds: "holder.example.org"}}
		req, err := http.NewRequestWithContext(t.Context(), c.method, c.url, nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := client.Do(req)
		if err == nil {
			_ = resp.Body.Close()
		}
		if (len(next.sent) == 1) != c.sent || errors.Is(err, ErrRefused) == c.sent {
			t.Errorf("%s %s: sent %q, %v; want sent %t", c.method, c.url, next.sent, err, c.sent)
		}
	}
	// Holds is no way to the parent.
	next := &counting{}
	req, _ := http.NewRequestWithContext(t.Context(), http.MethodHead, "https://"+parent+"/v2/proxy-ghcr/a/b/manifests/1", nil)
	resp, err := Transport{Parent: parent, Next: next, Holds: parent}.RoundTrip(req)
	if err == nil {
		_ = resp.Body.Close()
	}
	if !errors.Is(err, ErrRefused) || len(next.sent) != 0 {
		t.Errorf("the parent as Holds: %v, %q", err, next.sent)
	}
}

// TestWithoutAParentNothingIsAsked: a caller that does not name the parent gets
// no further than the helper.
func TestWithoutAParentNothingIsAsked(t *testing.T) {
	next := &counting{}
	_, err := New(Transport{Next: next}, nil).Digest(t.Context(), "ghcr.io", "team/app", "1.0")
	if !errors.Is(err, ErrRefused) || len(next.sent) != 0 {
		t.Errorf("%v, sent %q; want a refusal", err, next.sent)
	}
	if h, r, err := Origin("", projects, "ghcr.io", "team/app"); !errors.Is(err, ErrRefused) {
		t.Errorf("%s/%s, %v; want a refusal", h, r, err)
	}
}

// TestARedirectAndAChallengeAreRefusedToo: a registry that sends the check on
// to the parent, or names the parent's token service, gets no further.
func TestARedirectAndAChallengeAreRefusedToo(t *testing.T) {
	for name, answer := range map[string]http.HandlerFunc{
		"redirect": func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "https://"+parent+"/v2/proxy-ghcr/team/app/manifests/1.0", http.StatusTemporaryRedirect)
		},
		"challenge": func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Www-Authenticate", `Bearer realm="https://`+parent+`/service/token"`)
			w.WriteHeader(http.StatusUnauthorized)
		},
	} {
		srv := httptest.NewServer(answer)
		a := New(Transport{Parent: parent}, nil)
		a.Base = func(string) string { return srv.URL }
		_, err := a.Digest(t.Context(), "ghcr.io", "team/app", "1.0")
		srv.Close()
		if !errors.Is(err, ErrRefused) {
			t.Errorf("%s: %v; want a refusal", name, err)
		}
	}
}

// TestEndpoint: docker.io is served by another host.
func TestEndpoint(t *testing.T) {
	if Endpoint("docker.io") != "registry-1.docker.io" || Endpoint("ghcr.io") != "ghcr.io" {
		t.Error(Endpoint("docker.io"), Endpoint("ghcr.io"))
	}
}

// TestDigestRetries: an answer 429 or 5xx, of the registry and of its token
// service, is asked again; any other answer is not; a registry that keeps
// answering 429, or asks for a wait beyond the longest one, fails with that
// status.
func TestDigestRetries(t *testing.T) {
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
		{"404 is final", []int{404, 200}, "", nil, 1, ErrNotHeld.Error()},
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
			w.Header().Set("Docker-Content-Digest", one)
			w.WriteHeader(c.answers[min(asked, len(c.answers))-1])
		}))
		a := New(Transport{Parent: parent}, nil)
		a.Wait = time.Millisecond
		a.Base = func(string) string { return srv.URL }
		got, err := a.Digest(context.Background(), "reg.example", "team/app", "1.0")
		srv.Close()
		if asked != c.asked {
			t.Errorf("%s: the registry was asked %d times, want %d", c.name, asked, c.asked)
		}
		if c.fail == "" && (err != nil || got != one) || c.fail != "" && (err == nil || !strings.Contains(err.Error(), c.fail)) {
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

// TestDockerLoginBeforeTheEnvironment: the Docker login of ghcr.io wins over
// GHCR_USER and GHCR_TOKEN.
func TestDockerLoginBeforeTheEnvironment(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("DOCKER_CONFIG", dir)
	t.Setenv("GHCR_USER", "u")
	t.Setenv("GHCR_TOKEN", "p")
	if got := DockerLogins()["ghcr.io"]; got != base64.StdEncoding.EncodeToString([]byte("u:p")) {
		t.Errorf("without a file: %q", got)
	}
	if err := os.WriteFile(filepath.Join(dir, "config.json"), []byte(`{"auths":{"ghcr.io":{"auth":"ZmlsZQ=="}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := DockerLogins()["ghcr.io"]; got != "ZmlsZQ==" {
		t.Errorf("with a file: %q", got)
	}
}
