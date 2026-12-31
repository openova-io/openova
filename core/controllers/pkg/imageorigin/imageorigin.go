// Package imageorigin is the one way a check asks a registry about an image:
// does it exist, and with which digest.
//
// The parent registry of the platform holds pull-through projects. A read of a
// manifest below one makes the registry fetch the whole image by itself, some
// minutes later, whoever asked and whatever for. A check that asks there about
// an image nobody installs through it fills the disk of the registry's node.
// So a check asks the registry the image is published on (Origin), with HEAD of
// the manifest, and nothing else; Transport refuses every other request before
// it leaves the program, also one a redirect or a token challenge names.
//
// The copy steps, which bring the images a release carries to the parent, do
// not use this package: tools/guards/cmd/registry-asks lists them by name.
//
// The caller hands in the host of the parent. Without one every host counts as
// the parent, so a caller that forgets it asks nothing.
//
// The acceptance suite is a module of its own with the standard library alone:
// it holds a byte-identical copy of this file, and the same guard compares the
// two.
package imageorigin

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// hosted are the projects of the parent that fill nothing by themselves and whose
// images are published, at the same path, on another registry.
var hosted = map[string]string{"openova-io": "ghcr.io"}

const (
	attempts    = 4                // of one request
	longestWait = 60 * time.Second // a registry that asks for more is not waited for
	timeout     = 60 * time.Second // of one request
)

var (
	// ErrRefused is a request a check must not send.
	ErrRefused = errors.New("refused: a check asks an image at its origin registry, by HEAD of its manifest")
	// ErrNotHeld is the one answer that says a registry does not hold a manifest.
	// A refused login, a failing registry and no answer are other errors: they
	// say nothing about the manifest.
	ErrNotHeld = errors.New("the registry answered 404 Not Found")

	digestRe    = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
	challengeRe = regexp.MustCompile(`([a-z]+)="([^"]*)"`)
)

// manifestTypes are the manifest media types a registry may answer with.
var manifestTypes = strings.Join([]string{
	"application/vnd.oci.image.index.v1+json", "application/vnd.oci.image.manifest.v1+json",
	"application/vnd.docker.distribution.manifest.list.v2+json", "application/vnd.docker.distribution.manifest.v2+json",
}, ", ")

// IsParent says whether host, with or without a port, is the parent registry
// parent. Every host is when parent is empty.
func IsParent(parent, host string) bool {
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	return parent == "" || strings.EqualFold(strings.TrimSuffix(host, "."), parent)
}

// Origin returns the registry and the repository host/repo is published at.
// parent is the host of the parent registry.
// projects is REGISTRY_PROXY_PROJECTS_JSON: registry -> its project. A
// repository below the project P of the registry N is <N>/<rest>, whichever
// host it was named at; of two registries with one project the first by name.
// Any other repository of a host that is not the parent is where it says. One
// of the parent that nothing translates is an error: a check cannot ask it.
func Origin(parent string, projects map[string]string, host, repo string) (string, string, error) {
	first, rest, below := strings.Cut(repo, "/")
	if below && rest != "" {
		names := make([]string, 0, len(projects))
		for n, p := range projects {
			if p == first && !IsParent(parent, n) {
				names = append(names, n)
			}
		}
		if len(names) > 0 {
			sort.Strings(names)
			return names[0], rest, nil
		}
	}
	if !IsParent(parent, host) && !strings.HasPrefix(first, "proxy-") {
		return host, repo, nil
	}
	if at := hosted[first]; at != "" && below {
		return at, repo, nil
	}
	return "", "", fmt.Errorf("%s/%s: no registry is known that publishes it: %w", host, repo, ErrRefused)
}

// Transport sends the requests of a check and refuses, before a connection is
// made, every request that could make a registry fetch or send an image.
type Transport struct {
	Parent string            // the host of the parent registry; empty: every request is refused
	Next   http.RoundTripper // nil: http.DefaultTransport
	// Holds is a registry that holds the artifacts of a release below the
	// projects proxy-* itself and fetches none (the registry of an
	// installation). It is never the parent. Empty: no registry does.
	Holds string
}

// RoundTrip implements http.RoundTripper.
func (t Transport) RoundTrip(req *http.Request) (*http.Response, error) {
	if why := t.refuses(req); why != "" {
		if req.Body != nil {
			_ = req.Body.Close()
		}
		return nil, fmt.Errorf("%s %s%s: %s: %w", req.Method, req.URL.Host, req.URL.Path, why, ErrRefused)
	}
	next := t.Next
	if next == nil {
		next = http.DefaultTransport
	}
	return next.RoundTrip(req)
}

func (t Transport) refuses(req *http.Request) string {
	switch {
	case IsParent(t.Parent, req.URL.Host) || IsParent(t.Parent, req.Host):
		return "the parent registry fetches what it is asked for"
	case req.Method != http.MethodGet && req.Method != http.MethodHead:
		return "a check writes nothing"
	}
	rest, api := strings.CutPrefix(req.URL.Path, "/v2/")
	switch {
	case !api || rest == "":
		return "" // a token service, the address of a redirect, the version ping
	case strings.HasPrefix(rest, "proxy-") && (t.Holds == "" || req.URL.Host != t.Holds):
		return "a pull-through project fetches what it is asked for"
	case !strings.Contains(rest, "/manifests/"):
		return "it is no manifest"
	case req.Method != http.MethodHead:
		return "it reads the manifest whole"
	}
	return ""
}

// Asker asks registries for the digest of a manifest with the distribution
// API. A registry that answers 401 with a Bearer challenge is asked for a
// token, with the login of its host when there is one, anonymously otherwise.
// An answer 429 or 5xx is asked again.
type Asker struct {
	Base   func(host string) string // the address of a registry; nil: https, docker.io at registry-1.docker.io
	Logins map[string]string        // host -> base64 user:password
	Wait   time.Duration            // before the second attempt; it doubles
	client *http.Client
	mu     sync.Mutex
	tokens map[string]string // host, realm, service and scope -> token
}

// New returns an Asker that sends through t.
func New(t Transport, logins map[string]string) *Asker {
	return &Asker{Logins: logins, Wait: 2 * time.Second, client: &http.Client{Timeout: timeout, Transport: t}, tokens: map[string]string{}}
}

// Endpoint is the host that serves the registry named host.
func Endpoint(host string) string {
	if host == "docker.io" {
		return "registry-1.docker.io"
	}
	return host
}

// Digest returns the digest of the manifest of repo at host, asked by tag or
// digest. A manifest asked by its digest must be answered with it.
func (a *Asker) Digest(ctx context.Context, host, repo, reference string) (string, error) {
	base := "https://" + Endpoint(host)
	if a.Base != nil {
		base = a.Base(host)
	}
	u := base + "/v2/" + repo + "/manifests/" + reference
	resp, err := a.ask(ctx, u, host, "")
	if err == nil && resp.StatusCode == http.StatusUnauthorized {
		_ = resp.Body.Close()
		var token string
		if token, err = a.token(ctx, host, resp.Header.Get("Www-Authenticate")); err == nil {
			resp, err = a.ask(ctx, u, host, token)
		}
	}
	if err != nil {
		return "", err
	}
	_ = resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return "", ErrNotHeld
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("the registry answered %s", resp.Status)
	}
	d := resp.Header.Get("Docker-Content-Digest")
	if !digestRe.MatchString(d) || (strings.HasPrefix(reference, "sha256:") && d != reference) {
		return "", fmt.Errorf("the registry answered the digest %q", d)
	}
	return d, nil
}

// Do sends a request that has no body, through the Transport. An answer 429 or 5xx is asked again, up
// to attempts times, after a wait that doubles, or after the Retry-After of
// the answer when that is longer. The last answer is returned as it is, so the
// caller names its status. Every other answer, and a request that got none, is
// returned at once.
func (a *Asker) Do(req *http.Request) (*http.Response, error) {
	wait := a.Wait
	for n := 1; ; n++ {
		resp, err := a.client.Do(req) // #nosec G107 G704 -- the registry a reference names, or the realm that registry names; Transport refuses the rest
		if err != nil || n == attempts || (resp.StatusCode != http.StatusTooManyRequests && resp.StatusCode < http.StatusInternalServerError) {
			return resp, err
		}
		pause := wait
		if asked := retryAfter(resp.Header.Get("Retry-After"), time.Now()); asked > pause {
			pause = asked
		}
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

func (a *Asker) ask(ctx context.Context, u, host, token string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, u, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", manifestTypes)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	} else if login := a.Logins[host]; login != "" {
		req.Header.Set("Authorization", "Basic "+login)
	}
	return a.Do(req)
}

func (a *Asker) token(ctx context.Context, host, challenge string) (string, error) {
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
	a.mu.Lock()
	t, ok := a.tokens[host+" "+u]
	a.mu.Unlock()
	if ok {
		return t, nil
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return "", err
	}
	if login := a.Logins[host]; login != "" {
		req.Header.Set("Authorization", "Basic "+login)
	}
	resp, err := a.Do(req)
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
	a.mu.Lock()
	a.tokens[host+" "+u] = t
	a.mu.Unlock()
	return t, nil
}

// DockerLogins reads the logins of config.json in DOCKER_CONFIG, else in
// ~/.docker; no file gives none. When it has none for ghcr.io, GHCR_USER and
// GHCR_TOKEN are that login: the steps that verify a candidate hold the
// release's read login in those two names only.
func DockerLogins() map[string]string {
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
