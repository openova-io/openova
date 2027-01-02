package closure

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/ops"
)

// accept is every manifest media type the copy carries: OCI and Docker,
// single and multi-platform.
var accept = strings.Join([]string{
	"application/vnd.oci.image.index.v1+json", "application/vnd.oci.image.manifest.v1+json",
	"application/vnd.docker.distribution.manifest.list.v2+json", "application/vnd.docker.distribution.manifest.v2+json",
}, ", ")

var (
	digestRe    = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
	challengeRe = regexp.MustCompile(`([a-z]+)="([^"]*)"`)
	// errNotFound is a manifest, tag or blob the registry does not hold.
	errNotFound = errors.New("not found")
	// errNoProject is a registry's bare refusal of a path below a project it does not hold.
	errNoProject = errors.New("does not exist there, or is closed to this login")
)

// A mirror that fills itself on demand answers 404 for a blob it is asked for
// the first time, fetches it behind that answer, and serves it once it is
// stored: more than two and up to eleven minutes later, as measured on a live
// cluster. Every object is therefore asked again for up to fillBound, after
// pauses that double from fillPause to fillPauseMax.
var (
	fillBound    = 15 * time.Minute
	fillPause    = 5 * time.Second
	fillPauseMax = time.Minute
)

// maxManifest is the largest manifest or signature payload read into memory.
const maxManifest = 4 << 20

// registry speaks the OCI distribution API to one host, over https with the
// system's certificate authorities and the ones of its CA file, or over http
// when its scheme says so. TLS verification is never turned off. A registry
// that answers 401 with a Bearer challenge is asked for a token of that
// challenge's scope, with the host's login when there is one.
type registry struct {
	host, scheme string
	client       *http.Client
	login        string // base64 user:password, or empty for anonymous
	// fill is set on the registry a candidate is staged on, which may be a mirror
	// that fills itself: a 404 for a digest is asked again there (see read), and
	// each wait is written to it. Nil: every 404 is final.
	fill   io.Writer
	mu     sync.Mutex
	tokens map[string]string // repository -> the last token its challenge gave
	dials  *dials
	open   bool // its content is public: a login it refuses is left out
	// It answered restErr, HTTP 429, and is asked nothing before restTo (places.go).
	restTo  time.Time
	restErr error
}

func newRegistry(host, scheme, caFile, login string) (*registry, error) {
	if scheme != "https" && scheme != "http" {
		return nil, fmt.Errorf("the scheme of %s is %q, want https or http", host, scheme)
	}
	if host == "" || strings.ContainsAny(host, "/ ") {
		return nil, fmt.Errorf("the registry host %q is not a host name", host)
	}
	pool, err := x509.SystemCertPool()
	if err != nil || pool == nil {
		pool = x509.NewCertPool()
	}
	if caFile != "" {
		pem, err := os.ReadFile(caFile) // #nosec G304 -- the CA bundle the step mounts
		if err != nil {
			return nil, fmt.Errorf("the CA bundle of %s: %w", host, err)
		}
		if !pool.AppendCertsFromPEM(pem) {
			return nil, fmt.Errorf("the CA bundle %s of %s holds no PEM certificate", caFile, host)
		}
	}
	// Proxy nil: no proxy of the environment is used; the step dials the
	// registry and the addresses it names (its token service, a redirect of a
	// read, an upload address), directly.
	r := &registry{host: host, scheme: scheme, login: login, tokens: map[string]string{}, dials: newDials()}
	tr := &http.Transport{Proxy: nil, DialContext: r.dials.connect, TLSHandshakeTimeout: dialBound, TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12},
		MaxIdleConnsPerHost: 16, IdleConnTimeout: 90 * time.Second, ResponseHeaderTimeout: 2 * time.Minute}
	// A redirect: Go has copied the Authorization header when the new host name is the same, on any
	// port, or a subdomain; it goes to this registry's own scheme and host:port only, and back on them
	// after a hop elsewhere too.
	r.client = &http.Client{Transport: tr, CheckRedirect: func(req *http.Request, via []*http.Request) error {
		if len(via) >= 10 {
			return errors.New("stopped after 10 redirects")
		}
		req.Header.Del("Authorization")
		if a := via[0].Header.Get("Authorization"); a != "" && r.own(req.URL) {
			req.Header.Set("Authorization", a)
		}
		return r.keepTLS(req.URL)
	}}
	return r, nil
}

// own: the address is on this registry's own scheme and host:port, the only one its login goes to.
func (r *registry) own(u *url.URL) bool {
	return u.Scheme == r.scheme && strings.EqualFold(u.Host, r.host)
}

// errLeavesTLS is an address of an https registry that is not https.
var errLeavesTLS = errors.New("refused, an https registry is never followed to plain http")

// keepTLS refuses an address that an https registry names (its token
// service, a redirect, an upload address) when it is not https: the login
// and the bytes of an https registry never travel without TLS.
func (r *registry) keepTLS(u *url.URL) error {
	if r.scheme == "https" && u.Scheme != "https" {
		return fmt.Errorf("%s names %s: %w", r.host, u.Scheme+"://"+u.Host+u.EscapedPath(), errLeavesTLS)
	}
	return nil
}

func (r *registry) String() string { return r.host }

// statusError is an answer of the registry that is not the one asked for.
type statusError struct {
	method, what string
	code         int
	said         string        // the registry's own reason, "" when its answer has none
	after        time.Duration // what its Retry-After asks to wait, 0 for none
}

func (e *statusError) Error() string {
	s := fmt.Sprintf("%s %s: the registry answered HTTP %d", e.method, e.what, e.code)
	if e.said != "" {
		s += ": " + e.said
	}
	return s
}

// classify turns an answer into an error: 404 is errNotFound; 408, 429 and
// 5xx are transient, the rest is a refusal.
func classify(method, what string, code int) error {
	return classified(&statusError{method: method, what: what, code: code})
}

func classified(e *statusError) error {
	switch code := e.code; {
	case code == http.StatusNotFound:
		return fmt.Errorf("%s %s: %w", e.method, e.what, errNotFound)
	case code == http.StatusRequestTimeout || code == http.StatusTooManyRequests || code >= 500:
		return ops.Transient(e)
	}
	return e
}

// refused is classify for an answer whose reason is kept: the code and message
// of the registry's error, else the first line of its text. After an HTTP 429
// the registry rests for the time its Retry-After names (places.go).
func (r *registry) refused(method, what string, resp *http.Response) error {
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<10))
	after, given := time.Duration(0), resp.Header.Get("Retry-After")
	if n, nerr := strconv.Atoi(given); nerr == nil {
		after = time.Duration(min(n, 1<<20)) * time.Second
	} else if t, terr := http.ParseTime(given); terr == nil {
		after = time.Until(t)
	}
	err := classified(&statusError{method: method, what: what, code: resp.StatusCode, said: reason(b), after: after})
	if resp.StatusCode == http.StatusTooManyRequests {
		r.rest(after, err)
	}
	return err
}

// reason is a registry's own words in the body of a refusal, on one line and at most 200 characters.
func reason(b []byte) string {
	var m struct {
		Errors []struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"errors"`
	}
	s := string(b)
	if json.Unmarshal(b, &m) == nil && len(m.Errors) > 0 {
		s = strings.Trim(m.Errors[0].Code+": "+m.Errors[0].Message, ": ")
	}
	s, _, _ = strings.Cut(strings.TrimSpace(s), "\n")
	out := []rune{}
	for _, c := range s {
		if unicode.IsPrint(c) && len(out) < 200 {
			out = append(out, c)
		}
	}
	return strings.TrimSpace(string(out))
}

// do sends one request for repository repo. body returns a fresh body for
// each try (nil for none): a 401 is answered once with the token of its
// challenge and the request is sent again. A failure to connect is transient.
// The login and the token go only to this registry's own scheme and host:port:
// an address on another host or port it names (an upload address, a redirect
// of a read, see newRegistry) gets neither, and its 401 is not answered.
// An error names the host and the path of an address and never its query, which
// may be a signature that opens the file to whoever has it.
func (r *registry) do(ctx context.Context, method, target, repo string, hdr http.Header, body func() (io.ReadCloser, int64, error)) (*http.Response, error) {
	resp, err := r.send(ctx, method, target, repo, hdr, body)
	if err != nil {
		return nil, unsigned{err}
	}
	return resp, nil
}

// unsigned is an error whose text has no query of an address.
type unsigned struct{ error }

var (
	quotedQueryRe = regexp.MustCompile(`("[^"?\s]*)\?(?:[^"\\]|\\.)*"`)
	queryRe       = regexp.MustCompile(`\?[^\s"]*[^\s":]`)
)

func (e unsigned) Error() string {
	return queryRe.ReplaceAllString(quotedQueryRe.ReplaceAllString(e.error.Error(), `$1"`), "")
}
func (e unsigned) Unwrap() error { return e.error }

func (r *registry) send(ctx context.Context, method, target, repo string, hdr http.Header, body func() (io.ReadCloser, int64, error)) (*http.Response, error) {
	u := target
	if !strings.HasPrefix(u, "http://") && !strings.HasPrefix(u, "https://") {
		u = r.scheme + "://" + r.host + target
	}
	pu, err := url.Parse(u)
	if err != nil {
		return nil, err
	}
	if err = r.keepTLS(pu); err != nil {
		return nil, fmt.Errorf("%s %s: %w", method, r.host+"/"+repo, err)
	}
	own := r.own(pu)
	for try := 0; ; try++ {
		req, err := http.NewRequestWithContext(ctx, method, u, nil)
		if err != nil {
			return nil, err
		}
		if body != nil {
			b, n, err := body()
			if err != nil {
				return nil, err
			}
			req.Body, req.ContentLength = b, n
		}
		for k, v := range hdr {
			req.Header[k] = v
		}
		r.mu.Lock()
		tok := r.tokens[repo]
		r.mu.Unlock()
		if own && tok != "" {
			req.Header.Set("Authorization", "Bearer "+tok)
		} else if own && r.login != "" {
			req.Header.Set("Authorization", "Basic "+r.login)
		}
		resp, err := r.client.Do(req) // #nosec G107 -- the registry of --from or --to
		if err != nil {
			return nil, connectError(method, u, err)
		}
		if resp.StatusCode != http.StatusUnauthorized || try > 0 || !own {
			return resp, nil
		}
		ch := resp.Header.Get("Www-Authenticate")
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<16))
		_ = resp.Body.Close()
		if ch == "" {
			// Harbor asks for no login below a project it does not hold: it answers 401 without a challenge.
			project, _, _ := strings.Cut(repo, "/")
			return nil, fmt.Errorf("%s %s: HTTP 401 without a challenge: the project %q of %s %w", method, u, project, r.host, errNoProject)
		}
		tok, err = r.token(ctx, ch)
		if err != nil {
			return nil, fmt.Errorf("%s %s: %w", method, u, err)
		}
		r.mu.Lock()
		r.tokens[repo] = tok
		r.mu.Unlock()
	}
}

// token answers a Bearer challenge.
func (r *registry) token(ctx context.Context, challenge string) (string, error) {
	scheme, params, _ := strings.Cut(challenge, " ")
	if !strings.EqualFold(scheme, "Bearer") {
		return "", fmt.Errorf("the registry refused the login of %s (challenge %q)", r.host, scheme)
	}
	p := map[string]string{}
	for _, m := range challengeRe.FindAllStringSubmatch(params, -1) {
		p[m[1]] = m[2]
	}
	realm, err := url.Parse(p["realm"])
	if p["realm"] == "" || err != nil || !realm.IsAbs() {
		return "", fmt.Errorf("the Bearer challenge of %s names no realm address", r.host)
	}
	if err := r.keepTLS(realm); err != nil {
		return "", err
	}
	q := url.Values{}
	for _, k := range []string{"service", "scope"} {
		if p[k] != "" {
			q.Set(k, p[k])
		}
	}
	tok, err := r.tokenAt(ctx, p["realm"]+"?"+q.Encode(), r.login)
	var refused *statusError
	if r.open && r.login != "" && errors.As(err, &refused) && (refused.code == http.StatusUnauthorized || refused.code == http.StatusForbidden) {
		// A login that is not valid any more does not close what is public. The first answer stands when this is refused too.
		if t, oerr := r.tokenAt(ctx, p["realm"]+"?"+q.Encode(), ""); oerr == nil {
			return t, nil
		}
	}
	return tok, err
}

// tokenAt asks the token service at address with login, or without one.
func (r *registry) tokenAt(ctx context.Context, address, login string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return "", err
	}
	if login != "" {
		req.Header.Set("Authorization", "Basic "+login)
	}
	resp, err := r.client.Do(req) // #nosec G107 -- the realm the registry names
	if err != nil {
		return "", connectError(http.MethodGet, "the token service of "+r.host, err)
	}
	defer func() { _ = resp.Body.Close() }()
	var b struct {
		Token       string `json:"token"`
		AccessToken string `json:"access_token"`
	}
	if resp.StatusCode != http.StatusOK {
		return "", r.refused(http.MethodGet, "the token service of "+r.host, resp)
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&b); err != nil || b.Token+b.AccessToken == "" {
		return "", fmt.Errorf("the token service of %s answered no token", r.host)
	}
	if b.Token != "" {
		return b.Token, nil
	}
	return b.AccessToken, nil
}

// read GETs the manifest or the file (kind) ref of repo and returns the answer
// 200. Any other answer is an error. A 404 is final and names what was asked;
// only on a registry with fill, and only for a digest, which names the same
// bytes for ever, it is asked again until fillBound has passed. A tag may
// rightly be absent, so its 404 is final everywhere.
func (r *registry) read(ctx context.Context, kind, repo, ref string, h http.Header) (*http.Response, error) {
	what := r.host + "/" + repo + refSep(ref) + ref
	at := "/blobs/"
	if kind == "manifest" {
		at = "/manifests/"
	}
	since, asked := time.Now(), 0
	for pause := fillPause; ; pause = min(2*pause, fillPauseMax) {
		resp, err := r.do(ctx, http.MethodGet, "/v2/"+repo+at+ref, repo, h, nil)
		if err != nil {
			return nil, err
		}
		if resp.StatusCode == http.StatusOK {
			return resp, nil
		}
		if resp.StatusCode != http.StatusNotFound {
			defer func() { _ = resp.Body.Close() }()
			return nil, r.refused(http.MethodGet, what, resp)
		}
		_ = resp.Body.Close()
		asked++
		if r.fill == nil || !digestRe.MatchString(ref) {
			return nil, fmt.Errorf("GET %s: %s %w", what, kind, errNotFound)
		}
		// Jitter: the reads that wait side by side do not ask in one burst.
		wait := pause/2 + rand.N(pause/2+1) // #nosec G404 -- spreads requests, guards nothing
		waited := time.Since(since)
		if waited+wait > fillBound {
			return nil, fmt.Errorf("GET %s: %s %w, asked %d times in %s", what, kind, errNotFound, asked, waited.Round(time.Second))
		}
		r.mu.Lock()
		_, _ = fmt.Fprintf(r.fill, "GET %s: %s %v yet, asked again in %s\n", what, kind, errNotFound, wait.Round(time.Second))
		r.mu.Unlock()
		t := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			t.Stop()
			return nil, fmt.Errorf("GET %s: %s %w: %w", what, kind, errNotFound, ctx.Err())
		case <-t.C:
		}
	}
}

// manifest reads repo:ref (a tag or a digest). It returns the bytes, their
// media type and their digest. A digest ref must be the digest of the bytes
// read: a registry that serves other bytes for it is refused.
func (r *registry) manifest(ctx context.Context, repo, ref string) ([]byte, string, string, error) {
	what := r.host + "/" + repo + refSep(ref) + ref
	resp, err := r.read(ctx, "manifest", repo, ref, http.Header{"Accept": {accept}})
	if err != nil {
		return nil, "", "", err
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxManifest+1))
	if err != nil {
		return nil, "", "", ops.Transient(fmt.Errorf("GET %s: %w", what, err))
	}
	if len(b) > maxManifest {
		return nil, "", "", fmt.Errorf("GET %s: the manifest is larger than %d bytes", what, maxManifest)
	}
	d := digestOf(b)
	if digestRe.MatchString(ref) && d != ref {
		return nil, "", "", fmt.Errorf("GET %s: the registry served bytes of digest %s: refused, the content does not match its digest", what, d)
	}
	mt := resp.Header.Get("Content-Type")
	var m struct {
		MediaType string `json:"mediaType"`
	}
	if json.Unmarshal(b, &m) == nil && m.MediaType != "" {
		mt = m.MediaType
	}
	return b, mt, d, nil
}

// tagDigest returns the digest repo:tag holds, or "" when the tag is absent.
func (r *registry) tagDigest(ctx context.Context, repo, tag string) (string, error) {
	_, _, d, err := r.manifest(ctx, repo, tag)
	if errors.Is(err, errNotFound) {
		return "", nil
	}
	return d, err
}

// headTag is tagDigest asked with HEAD, which reads no manifest: the digest
// is the one Docker-Content-Digest names. Without that header it reads the
// manifest. What the digest names is read by digest, and checked, later.
func (r *registry) headTag(ctx context.Context, repo, tag string) (string, error) {
	resp, err := r.do(ctx, http.MethodHead, "/v2/"+repo+"/manifests/"+tag, repo, http.Header{"Accept": {accept}}, nil)
	if err != nil {
		return "", err
	}
	defer func() { _ = resp.Body.Close() }()
	switch d := resp.Header.Get("Docker-Content-Digest"); {
	case resp.StatusCode == http.StatusNotFound:
		return "", nil
	case resp.StatusCode != http.StatusOK:
		return "", r.refused(http.MethodHead, r.host+"/"+repo+":"+tag, resp)
	case digestRe.MatchString(d):
		return d, nil
	}
	return r.tagDigest(ctx, repo, tag)
}

// maxTagPages bounds a tag list: a registry that names a next page more
// often than this is refused, so a list read always ends.
const maxTagPages = 64

// tags lists the tags of repo, a page of up to 1000 at a time, following the
// next page each Link header names. A repository the registry does not hold
// has no tags.
func (r *registry) tags(ctx context.Context, repo string) ([]string, error) {
	var all []string
	next := "/v2/" + repo + "/tags/list?n=1000"
	for page := 0; next != ""; page++ {
		if page == maxTagPages {
			return nil, fmt.Errorf("GET %s/%s tags: the registry names more than %d pages: refused", r.host, repo, maxTagPages)
		}
		tags, link, err := r.tagPage(ctx, repo, next)
		if errors.Is(err, errNotFound) && page == 0 {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		all, next = append(all, tags...), link
	}
	return all, nil
}

// tagPage reads one page of a tag list and the address of the next page, or
// "" when the Link header names none.
func (r *registry) tagPage(ctx context.Context, repo, target string) ([]string, string, error) {
	what := r.host + "/" + repo + " tags"
	resp, err := r.do(ctx, http.MethodGet, target, repo, nil, nil)
	if err != nil {
		return nil, "", err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, "", r.refused(http.MethodGet, what, resp)
	}
	var b struct {
		Tags []string `json:"tags"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxManifest)).Decode(&b); err != nil {
		return nil, "", fmt.Errorf("GET %s: the answer is not a tag list: %w", what, err)
	}
	next := ""
	if l := resp.Header.Get("Link"); strings.Contains(l, `rel="next"`) {
		start, end := strings.Index(l, "<"), strings.Index(l, ">")
		if start < 0 || end < start {
			return nil, "", fmt.Errorf("GET %s: the Link header %q names no address", what, l)
		}
		next = l[start+1 : end]
	}
	return b.Tags, next, nil
}

// has asks whether repo holds the manifest or the blob (kind "manifests" or
// "blobs") of digest d.
func (r *registry) has(ctx context.Context, kind, repo, d string) (bool, error) {
	hdr := http.Header{}
	if kind == "manifests" {
		hdr.Set("Accept", accept)
	}
	resp, err := r.do(ctx, http.MethodHead, "/v2/"+repo+"/"+kind+"/"+d, repo, hdr, nil)
	if err != nil {
		return false, err
	}
	_ = resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK:
		return true, nil
	case http.StatusNotFound:
		return false, nil
	}
	return false, r.refused(http.MethodHead, r.host+"/"+repo+"@"+d, resp)
}

func (r *registry) putManifest(ctx context.Context, repo, ref, mediaType string, b []byte) error {
	what := r.host + "/" + repo + refSep(ref) + ref
	resp, err := r.do(ctx, http.MethodPut, "/v2/"+repo+"/manifests/"+ref, repo, http.Header{"Content-Type": {mediaType}},
		func() (io.ReadCloser, int64, error) { return io.NopCloser(bytes.NewReader(b)), int64(len(b)), nil })
	if err != nil {
		return err
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<16))
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusAccepted {
		return r.refused(http.MethodPut, what, resp)
	}
	return nil
}

// fetchBlob writes blob d of repo into a file of dir and returns its path.
// The bytes must be of digest d, else the blob is refused.
func (r *registry) fetchBlob(ctx context.Context, repo, d, dir string) (string, error) {
	what := r.host + "/" + repo + "@" + d
	resp, err := r.read(ctx, "file", repo, d, nil)
	if err != nil {
		return "", err
	}
	defer func() { _ = resp.Body.Close() }()
	f, err := os.CreateTemp(dir, "blob-")
	if err != nil {
		return "", err
	}
	h := sha256.New()
	_, cerr := io.Copy(io.MultiWriter(f, h), resp.Body)
	if err := errors.Join(cerr, f.Close()); err != nil {
		_ = os.Remove(f.Name())
		return "", ops.Transient(fmt.Errorf("GET %s: %w", what, err))
	}
	if got := "sha256:" + hex.EncodeToString(h.Sum(nil)); got != d {
		_ = os.Remove(f.Name())
		return "", fmt.Errorf("GET %s: the registry served bytes of digest %s: refused, the content does not match its digest", what, got)
	}
	return f.Name(), nil
}

// blobBytes reads a small blob (a signature payload, release.yaml) into
// memory, refused unless it is of digest d.
func (r *registry) blobBytes(ctx context.Context, repo, d string) ([]byte, error) {
	what := r.host + "/" + repo + "@" + d
	resp, err := r.read(ctx, "file", repo, d, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxManifest+1))
	if err != nil {
		return nil, ops.Transient(fmt.Errorf("GET %s: %w", what, err))
	}
	if got := digestOf(b); got != d {
		return nil, fmt.Errorf("GET %s: the registry served bytes of digest %s: refused, the content does not match its digest", what, got)
	}
	return b, nil
}

// pushBlob uploads the file at p as blob d of repo, in one PUT.
func (r *registry) pushBlob(ctx context.Context, repo, d, p string) error {
	what := r.host + "/" + repo + "@" + d
	resp, err := r.do(ctx, http.MethodPost, "/v2/"+repo+"/blobs/uploads/", repo, nil, nil)
	if err != nil {
		return err
	}
	loc := resp.Header.Get("Location")
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<16))
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusAccepted || loc == "" {
		return r.refused(http.MethodPost, what+" (upload)", resp)
	}
	lu, err := url.Parse(loc)
	if err != nil {
		return unsigned{fmt.Errorf("POST %s: the upload location %q: %w", what, loc, err)}
	}
	q := lu.Query()
	q.Set("digest", d)
	lu.RawQuery = q.Encode()
	target := lu.String()
	if !lu.IsAbs() {
		target = lu.RequestURI()
	}
	resp, err = r.do(ctx, http.MethodPut, target, repo, http.Header{"Content-Type": {"application/octet-stream"}},
		func() (io.ReadCloser, int64, error) {
			f, err := os.Open(filepath.Clean(p))
			if err != nil {
				return nil, 0, err
			}
			st, err := f.Stat()
			if err != nil {
				_ = f.Close()
				return nil, 0, err
			}
			return f, st.Size(), nil
		})
	if err != nil {
		return err
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<16))
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		return r.refused(http.MethodPut, what, resp)
	}
	return nil
}

// connectError is a request that got no answer: transient, unless the
// server's certificate is not trusted, which no retry changes.
func connectError(method, what string, err error) error {
	var verify *tls.CertificateVerificationError
	err = fmt.Errorf("%s %s: %w", method, what, err)
	if errors.As(err, &verify) {
		return fmt.Errorf("%w: refused, the certificate is not one the step trusts (the system's authorities and --from-ca or --to-ca)", err)
	}
	if errors.Is(err, errLeavesTLS) {
		return err
	}
	return ops.Transient(err)
}

func digestOf(b []byte) string {
	sum := sha256.Sum256(b)
	return "sha256:" + hex.EncodeToString(sum[:])
}

func refSep(ref string) string {
	if strings.HasPrefix(ref, "sha256:") {
		return "@"
	}
	return ":"
}

// loginsOf reads the logins of Docker configuration files (the key auths,
// or the user name and password of each entry), by host. An entry for a path
// of a host (ghcr.io/<owner>/<project>) is the login of those images alone and
// is left out; the API paths /v1 and /v2 stand for the host.
func loginsOf(files []string) (map[string]string, error) {
	out := map[string]string{}
	for _, f := range files {
		b, err := os.ReadFile(f) // #nosec G304 -- a Docker configuration the step mounts
		if err != nil {
			return nil, fmt.Errorf("the login file: %w", err)
		}
		var cfg struct {
			Auths map[string]struct {
				Auth     string `json:"auth"`
				Username string `json:"username"`
				Password string `json:"password"`
			} `json:"auths"`
		}
		if err := json.Unmarshal(b, &cfg); err != nil {
			return nil, fmt.Errorf("the login file %s is not a Docker configuration", f)
		}
		for k, v := range cfg.Auths {
			host := strings.TrimSuffix(strings.TrimPrefix(strings.TrimPrefix(k, "https://"), "http://"), "/")
			host, path, _ := strings.Cut(host, "/")
			if path != "" && path != "v1" && path != "v2" {
				continue
			}
			a := v.Auth
			if a == "" && v.Username != "" {
				a = base64.StdEncoding.EncodeToString([]byte(v.Username + ":" + v.Password))
			}
			if a != "" {
				out[host] = a
			}
		}
	}
	return out, nil
}

// loginDir reads the files username and password of a mounted Secret and
// returns the base64 login. An empty dir gives none.
func loginDir(dir string) (string, error) {
	if dir == "" {
		return "", nil
	}
	u, uerr := os.ReadFile(filepath.Join(dir, "username")) // #nosec G304 -- the Secret the step mounts
	p, perr := os.ReadFile(filepath.Join(dir, "password")) // #nosec G304 -- the Secret the step mounts
	if err := errors.Join(uerr, perr); err != nil {
		return "", fmt.Errorf("the login of %s: %w", dir, err)
	}
	user, pass := strings.TrimSpace(string(u)), strings.TrimSpace(string(p))
	if user == "" || pass == "" {
		return "", fmt.Errorf("the login of %s has an empty username or password", dir)
	}
	return base64.StdEncoding.EncodeToString([]byte(user + ":" + pass)), nil
}
