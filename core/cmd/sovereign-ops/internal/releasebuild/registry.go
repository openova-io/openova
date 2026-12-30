package releasebuild

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// manifestTypes are the manifest media types a registry may answer with.
var manifestTypes = strings.Join([]string{
	"application/vnd.oci.image.index.v1+json", "application/vnd.oci.image.manifest.v1+json",
	"application/vnd.docker.distribution.manifest.list.v2+json", "application/vnd.docker.distribution.manifest.v2+json",
}, ", ")

// resolver asks a registry for the digest of a manifest, with the
// distribution API: HEAD of /v2/<repository>/manifests/<tag or digest>. A
// registry that answers 401 with a Bearer challenge is asked for a token,
// with the login of the Docker client configuration for that host when there
// is one, anonymously otherwise. A reference with a digest must be found by
// that digest. An answer 429 or 5xx is asked again (do).
type resolver struct {
	client *http.Client
	base   func(host string) string // "https://<host>"; docker.io is registry-1.docker.io
	logins map[string]string        // host -> base64 user:password
	mu     sync.Mutex
	tokens map[string]string // host, realm, service and scope -> token
	wait   time.Duration     // before the second attempt; it doubles
}

const (
	attempts    = 4                // of one request
	longestWait = 60 * time.Second // a registry that asks for more is not waited for
)

// errNotHeld is the one answer that says a registry does not hold a manifest.
// A refused login, a failing registry and no answer are other errors: they say
// nothing about the manifest.
var errNotHeld = errors.New("the registry answered 404 Not Found")

func newResolver() *resolver {
	return &resolver{client: &http.Client{Timeout: 60 * time.Second}, logins: dockerLogins(), tokens: map[string]string{}, wait: 2 * time.Second,
		base: func(host string) string {
			if host == "docker.io" {
				host = "registry-1.docker.io"
			}
			return "https://" + host
		}}
}

// dockerLogins reads the logins of config.json in DOCKER_CONFIG, else in
// ~/.docker; no file gives none. When it has none for ghcr.io, GHCR_USER and
// GHCR_TOKEN are that login: the steps that verify a candidate hold the
// release's read login in those two names only.
func dockerLogins() map[string]string {
	dir := os.Getenv("DOCKER_CONFIG")
	if dir == "" {
		home, _ := os.UserHomeDir()
		dir = filepath.Join(home, ".docker")
	}
	var cfg struct {
		Auths map[string]struct {
			Auth string `json:"auth"`
		} `json:"auths"`
	}
	b, err := os.ReadFile(filepath.Join(dir, "config.json")) // #nosec G304 -- the Docker client configuration
	if err != nil || json.Unmarshal(b, &cfg) != nil {
		cfg.Auths = nil
	}
	out := map[string]string{}
	for k, v := range cfg.Auths {
		host := strings.TrimSuffix(strings.TrimPrefix(strings.TrimPrefix(k, "https://"), "http://"), "/")
		if host == "index.docker.io/v1" {
			host = "docker.io"
		}
		out[host] = v.Auth
	}
	if user, token := os.Getenv("GHCR_USER"), os.Getenv("GHCR_TOKEN"); out["ghcr.io"] == "" && user != "" && token != "" {
		out["ghcr.io"] = base64.StdEncoding.EncodeToString([]byte(user + ":" + token))
	}
	return out
}

var challengeRe = regexp.MustCompile(`([a-z]+)="([^"]*)"`)

func (rs *resolver) Resolve(ctx context.Context, r ref) (string, error) {
	want := r.Tag
	if r.Digest != "" {
		want = r.Digest
	}
	u := rs.base(r.Host) + "/v2/" + r.Repo + "/manifests/" + want
	token := ""
	resp, err := rs.ask(ctx, http.MethodHead, u, r.Host, token)
	if err == nil && resp.StatusCode == http.StatusUnauthorized {
		_ = resp.Body.Close()
		if token, err = rs.token(ctx, r.Host, resp.Header.Get("Www-Authenticate")); err == nil {
			resp, err = rs.ask(ctx, http.MethodHead, u, r.Host, token)
		}
	}
	if err != nil {
		return "", fmt.Errorf("%s: %w", r, err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return "", fmt.Errorf("%s: %w", r, errNotHeld)
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("%s: the registry answered %s", r, resp.Status)
	}
	d := resp.Header.Get("Docker-Content-Digest")
	if !digestRe.MatchString(d) || (r.Digest != "" && d != r.Digest) {
		return "", fmt.Errorf("%s: the registry answered the digest %q", r, d)
	}
	return d, nil
}

// do sends a request that has no body. An answer 429 or 5xx is asked again, up
// to attempts times, after a wait that doubles, or after the Retry-After of
// the answer when that is longer. The last answer is returned as it is, so the
// caller names its status. Every other answer, and a request that got none, is
// returned at once.
func (rs *resolver) do(req *http.Request) (*http.Response, error) {
	wait := rs.wait
	for n := 1; ; n++ {
		resp, err := rs.client.Do(req) // #nosec G107 G704 -- the registry a reference of the release names, or the realm that registry names
		if err != nil || n == attempts || (resp.StatusCode != http.StatusTooManyRequests && resp.StatusCode < http.StatusInternalServerError) {
			return resp, err
		}
		pause := max(wait, retryAfter(resp.Header.Get("Retry-After"), time.Now()))
		if pause > longestWait {
			return resp, nil
		}
		_ = resp.Body.Close()
		select {
		case <-req.Context().Done():
			return nil, req.Context().Err()
		case <-time.After(pause):
		}
		wait *= 2
	}
}

// retryAfter reads the header Retry-After: seconds, or a date. Anything else
// asks for no wait.
func retryAfter(v string, now time.Time) time.Duration {
	if s, err := strconv.ParseUint(v, 10, 31); err == nil {
		return time.Duration(s) * time.Second // #nosec G115 -- at most 31 bits
	}
	if at, err := http.ParseTime(v); err == nil {
		return at.Sub(now)
	}
	return 0
}

func (rs *resolver) ask(ctx context.Context, method, u, host, token string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, u, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", manifestTypes)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	} else if login := rs.logins[host]; login != "" {
		req.Header.Set("Authorization", "Basic "+login)
	}
	return rs.do(req)
}

func (rs *resolver) token(ctx context.Context, host, challenge string) (string, error) {
	scheme, params, _ := strings.Cut(challenge, " ")
	if !strings.EqualFold(scheme, "Bearer") {
		return "", fmt.Errorf("the registry asks for a login %q that is not a Bearer challenge", challenge)
	}
	p := map[string]string{}
	for _, m := range challengeRe.FindAllStringSubmatch(params, -1) {
		p[m[1]] = m[2]
	}
	if p["realm"] == "" {
		return "", fmt.Errorf("the Bearer challenge %q names no realm", challenge)
	}
	q := url.Values{}
	for _, k := range []string{"service", "scope"} {
		if p[k] != "" {
			q.Set(k, p[k])
		}
	}
	u := p["realm"] + "?" + q.Encode()
	rs.mu.Lock()
	t, ok := rs.tokens[host+" "+u]
	rs.mu.Unlock()
	if ok {
		return t, nil
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return "", err
	}
	if login := rs.logins[host]; login != "" {
		req.Header.Set("Authorization", "Basic "+login)
	}
	resp, err := rs.do(req)
	if err != nil {
		return "", err
	}
	defer func() { _ = resp.Body.Close() }()
	var body struct {
		Token       string `json:"token"`
		AccessToken string `json:"access_token"`
	}
	if resp.StatusCode != http.StatusOK || json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&body) != nil {
		return "", fmt.Errorf("the token service %s answered %s", p["realm"], resp.Status)
	}
	if t = body.Token; t == "" {
		t = body.AccessToken
	}
	if t == "" {
		return "", fmt.Errorf("the token service %s answered no token", p["realm"])
	}
	rs.mu.Lock()
	rs.tokens[host+" "+u] = t
	rs.mu.Unlock()
	return t, nil
}
