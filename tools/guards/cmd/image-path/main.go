// Command image-path is the registry half of two checks of a fresh install.
// The image list is built by scripts/check-mothership-proxy-image-path.sh
// (--list-only), never here; this command reads it on stdin, one ref a line.
//
//	image-path probe        prov pre-flight item 7: walk every image along the
//	                        path a node pulls it, with the credential a node is
//	                        given: the manifest of the tag, the linux/amd64 child,
//	                        then the config and EVERY layer by HEAD. A first-party
//	                        index is walked for every platform it names.
//	image-path origin-has   check 5 of scripts/check-train-coherent.sh: every
//	                        first-party image is at the origin with the digest
//	                        ghcr has, and the origin serves its config and layers.
//	image-path resolve REF  the node's resolution of one ref.
//	image-path subst        Flux's substitution of the kit, for the list builder.
//	image-path stub         the registry stand-in of the self-tests.
//
// probe. The node registry map (the `mirrors` of /etc/rancher/k3s/registries.yaml,
// built by the script the way the provider modules build it) is the JSON of
// PROBE_MIRRORS; the names of the proxy projects of the origin are the JSON list
// PROBE_PROXY_PROJECTS. Every node starts k3s with
// --disable-default-registry-endpoint, so there is no fallback to a public
// registry: what the origin cannot serve, the node cannot pull. The node's
// credential is PROBE_USER and PROBE_TOKEN; without it the probe refuses to run
// (exit 2), because an anonymous read is not what a node does. PROBE_ORIGIN
// (scheme and host) is the origin registry itself, whose proxy projects the
// node path fronts (the script passes ORIGIN_REGISTRY_URL, by default
// https://harbor.openova.io); without it nothing is filled and a blob no wait
// fills is NEVER FILLED, as before the fill existed. The fill's GET carries
// the node's credential, so a PROBE_ORIGIN whose host the node map rewrites
// into a proxy project (ghcr.io, quay.io, …: a registry the origin proxies,
// not the origin) is refused before any request (exit 2). Verdicts:
//
//	PASS                    tag, child, config and every layer answered.
//	not cached yet          a blob of a PROXY project answered 404 on HEAD.
//	                        Two things fill it and the probe starts both at
//	                        once. The origin pulls a proxied image's blobs by
//	                        itself some minutes after its manifest was asked
//	                        for, so the manifest is asked for once more. And
//	                        the origin stores a proxied blob it lacks once that
//	                        blob is asked for by GET, while the node path (the
//	                        relay in front of the origin) asks by HEAD first,
//	                        so no wait fills such a blob: with PROBE_ORIGIN
//	                        each missing blob is asked for by GET at the origin
//	                        at once (the same proxy project, the node's
//	                        credential: a pull, never a push, never a hosted
//	                        project, never the admin API), smallest first, at
//	                        most -fill-max-bytes a run. Then the node path is
//	                        read again at once and every -fill-every until
//	                        -fill-wait (default 10m) has passed: that wait is
//	                        for a blob over the bound, which only the origin's
//	                        own pull can fill, and for one a GET did not
//	                        settle. Readable in time is a PASS that says which
//	                        way its blobs were filled and after how long, and
//	                        the run lists every such object the same way.
//	NEVER FILLED            still missing through the node path when -fill-wait
//	                        has passed; the line says what the fill did for it.
//	                        Left unfilled by design: a blob over what is left
//	                        of the bound that only a GET fills (the line names
//	                        it and the bound: a GET of it at the origin by
//	                        hand, or a run with a larger -fill-max-bytes), and
//	                        every image the list does not hold (never probed,
//	                        so never filled: when one of its blobs is one only
//	                        a GET fills, its Pod stays in ImagePullBackOff at
//	                        the fire). The run says both in its last lines.
//	still filling           the cache answers a request for a blob it does not
//	                        hold only once it has fetched the whole blob, so a
//	                        large layer is answered after minutes. The request
//	                        is held open until then, up to -fill-wait for one
//	                        image, never cut and asked again: a cache may drop
//	                        a fetch whose reader hangs up. Answered later than
//	                        -timeout is a PASS that says so. A blob that
//	                        answers 404 is then read again for up to once more
//	                        -fill-wait
//	STILL FILLING           no answer within -fill-wait. The line names a blob
//	                        that answered 404, or says that nothing is known to
//	                        be missing. After the first such image of a run the
//	                        others wait only -timeout for a blob, so a cache
//	                        that never answers ends the run
//	DAMAGED CACHE ENTRY     the origin serves the index but not a child of it.
//	                        Only a registry-side repair helps (story
//	                        SOV-162); this command deletes nothing.
//	MISSING AT THE ORIGIN   a first-party image (the hosted project, not a proxy
//	                        project) whose tag, child for a platform or blob the
//	                        origin does not have: the project is written by a
//	                        push, so the remedy is to publish it again.
//	NOT AT THE ORIGIN       a proxy project answers no manifest for the tag.
//	CREDENTIAL REFUSED      the origin refuses the node's credential. It is
//	                        sent only to the parent's addresses, as a node
//	                        does: the endpoints of the names the map rewrites
//	                        into a project of the origin, and PROBE_ORIGIN. A
//	                        name that keeps its own registry is read without it.
//
// Exit codes: 0 every image passed; 1 at least one failed; 2 nothing could be
// judged (no credential, no image, a usage error).
//
// origin-has reads first-party refs and compares, for each, what a node pulls
// from ghcr (GHCR_USER, GHCR_TOKEN) and from the origin (-origin, with
// ORIGIN_USER and ORIGIN_TOKEN), at the path the node map gives it (locate):
// ghcr.io/openova-io/openova/<name> is at the hosted project path
// openova-io/openova/<name>; every other ghcr.io/openova-io/<name>, and a ref
// that names <origin>/proxy-ghcr/openova-io/... itself, is at the
// pull-through project, proxy-ghcr/openova-io/<name>. What a node pulls is the
// linux/amd64 image
// manifest: the child when the tag holds an index, else the manifest itself; and
// on another machine the index's child for its platform, so every child is read.
// It must be ghcr's and be served; and when ghcr's tag holds an index, the
// origin's tag must hold that index, at ghcr's digest. The warm-up
// (.github/workflows/warmup-bastion-harbor.yaml) copies with the cutover's harbor-prewarm's
// copy function (--multi-arch all, --preserve-digests) since 24 Nov 2026, so
// the origin's tag carries ghcr's index. A tag it wrote before then with
// `skopeo copy` at its default carries only ghcr's linux/amd64 child and
// fails: the Sovereign's registry (filled by harbor-prewarm) serves the index for the same tag,
// so a Pod restarted across the cutover runs another digest (the gate records
// of 23 Nov 2026 could not pair); warm the ref again. A registry can serve a
// manifest whose blobs it has lost, and no node starts that image (27 December
// 2026: "could not fetch content descriptor ... config ... not found"). So the
// config and every layer are read whole and compared with their digests: a HEAD,
// a node's first question, can be answered from what the registry remembers of a
// blob its storage has lost. A blob that does not answer the HEAD, or whose
// content is gone or other, is MISSING AT THE ORIGIN. A registry that remembers a
// lost blob also answers its GET with 200 and the full Content-Length, sends no
// content and closes: a blob that ends short of its length at every try is lost
// too, a read that ran out of time is not. Exit 0 every image is there;
// 1 at least one is missing or carries another image (each is named); 2 a
// registry could not be read, so nothing is concluded.
//
// origin-has and origin-copy read well over a thousand times in one cut, so one
// passing answer must not end it: a connection error, a timeout, 429 and 5xx are
// tried again, five times in all, with a doubling pause (-retry-pause, jitter,
// Retry-After honoured). 404, 401 and 403 are answers and are never tried again
// this way. All reads of one image end within -image-limit, the read of one layer
// within a third of it (so a stalled one is tried again), and a registry that
// did not answer five times is then asked once per request until it answers.
//
// origin-copy reads the same refs with the same flags and credentials and copies
// from ghcr to the origin each image the origin lacks, with the skopeo on PATH.
// It writes only where the origin has nothing under the tag, or has ghcr's own
// image but not a child of its index, a config or a layer: an image already
// there costs only reads, and a tag that carries another digest is left for
// origin-has to name. After a copy the image is read again: skopeo skips a blob
// the origin says it has, so one the origin only remembers is then read from
// ghcr, compared with its digest and uploaded by itself; an image that still
// lacks a blob is a failed copy. Nobody can push into a pull-through project: there an
// absent layer is asked for by GET at the origin (the origin then fetches it
// from ghcr and keeps it), whole and compared with its digest, until the origin
// answers a HEAD of it, the first question of a node's pull.
// The source is the digest it read, never the tag. Exit 0 every image it had to
// copy was copied; 1 a copy failed (the reason is on the line); 2 a registry
// could not be read. It judges nothing: run origin-has after it.
package main

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

const accept = "application/vnd.oci.image.index.v1+json, " +
	"application/vnd.docker.distribution.manifest.list.v2+json, " +
	"application/vnd.oci.image.manifest.v1+json, " +
	"application/vnd.docker.distribution.manifest.v2+json"

// The first-party images: every repository of the organisation at ghcr. The
// node map sends those under hostedPath to the origin's hosted project at the
// same path and the others to the pull-through project; a chart may also name
// that project itself, <origin>/proxy-ghcr/openova-io/<name>.
const (
	firstParty  = "ghcr.io/openova-io/"
	hostedPath  = "openova-io/openova/"
	throughPath = "proxy-ghcr/"
)

// place is where one first-party ref is read: its path at ghcr, its path at the
// origin, and whether the origin has it in the pull-through project.
type place struct {
	ghcr, origin, reference string
	through                 bool
}

// locate gives the place of a first-party ref by the node map's rules
// (node_registry_hosted_rewrites of the provider modules), ok false for any
// other ref.
func locate(ref string) (p place, ok bool) {
	_, path, reference := splitRef(ref)
	switch {
	case strings.HasPrefix(path, throughPath+"openova-io/"):
		return place{ghcr: strings.TrimPrefix(path, throughPath), origin: path, reference: reference, through: true}, true
	case strings.HasPrefix(ref, "ghcr.io/"+hostedPath):
		return place{ghcr: path, origin: path, reference: reference}, true
	case strings.HasPrefix(ref, firstParty):
		return place{ghcr: path, origin: throughPath + path, reference: reference, through: true}, true
	}
	return place{}, false
}

// ---- resolution: the node's mirror map

type mirror struct {
	Endpoint []string          `json:"endpoint"`
	Rewrite  map[string]string `json:"rewrite"`
}

type resolved struct {
	kind     string // ok, skip, fail
	why      string
	base     string
	repo     string
	ref      string
	host     string
	upstream string
}

// splitRef gives the host, the path and the tag or digest of an image ref. A
// bare name is docker.io, and Docker Hub's implicit namespace is library/.
func splitRef(ref string) (host, path, reference string) {
	name, digest, hasDigest := strings.Cut(ref, "@")
	tag := "latest"
	last := name[strings.LastIndex(name, "/")+1:]
	if i := strings.LastIndex(last, ":"); i >= 0 {
		tag = last[i+1:]
		name = name[:len(name)-len(last)+i]
	}
	first, rest, slash := strings.Cut(name, "/")
	if slash && (strings.ContainsAny(first, ".:") || first == "localhost") {
		host, path = first, rest
	} else {
		host, path = "docker.io", name
	}
	if (host == "docker.io" || host == "registry-1.docker.io" || host == "index.docker.io") && !strings.Contains(path, "/") {
		path = "library/" + path
	}
	reference = tag
	if hasDigest {
		reference = digest
	}
	return host, path, reference
}

// rewrite applies a containerd rewrite table: the first rule (in key order;
// the tables the modules build hold rules that exclude each other) whose
// pattern matches replaces the path.
func rewrite(rules map[string]string, path string) string {
	keys := make([]string, 0, len(rules))
	for k := range rules {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		rx, err := regexp.Compile(k)
		if err != nil || !rx.MatchString(path) {
			continue
		}
		return rx.ReplaceAllString(path, rules[k])
	}
	return path
}

func resolve(ref string, mirrors map[string]mirror) resolved {
	switch {
	case strings.Contains(ref, "{{") || strings.Contains(ref, "${"):
		return resolved{kind: "skip", why: "helm/envsubst placeholder"}
	case strings.ContainsAny(ref, "*?"):
		return resolved{kind: "skip", why: "image GLOB pattern (Kyverno policy match), not a pull"}
	}
	// A bare name (busybox) is a pull like any other: containerd reads it as
	// docker.io/library/<name>:latest and, since SOV-132, pulls it through the
	// docker.io entry of the map.
	host, path, reference := splitRef(ref)
	m, ok := mirrors[host]
	if !ok {
		m, ok = mirrors["*"]
	}
	if !ok {
		return resolved{kind: "fail", why: fmt.Sprintf("host=%s [the node registry map has no entry for it and no \"*\", and the default endpoint is off]", host)}
	}
	if len(m.Endpoint) == 0 {
		return resolved{kind: "fail", why: fmt.Sprintf("host=%s [no mirror of the node map serves it before the fire, and the default endpoint is off]", host)}
	}
	return resolved{kind: "ok", base: strings.TrimRight(m.Endpoint[0], "/"), repo: rewrite(m.Rewrite, path),
		ref: reference, host: host, upstream: path}
}

// ---- the client: Bearer and Basic challenges, redirects, a token cache

type client struct {
	ctx    context.Context // the caller's: its end ends every request and every pause
	http   *http.Client
	user   string
	pass   string
	shared *shared
	tries  int           // how often one request is sent when it fails in passing (0: once)
	pause  time.Duration // the pause before the second try, doubled before each further one
	limit  time.Duration // the time this client has, for the sentence that says it is over
	send   string        // a file: the body of each request, read from its start at each try
	keep   string        // a file: takes the body of an unkept reply
	// logins holds the addresses (hostKey) the login may be sent to; nil: no
	// address was named, and the login goes to whichever registry asks. Every
	// command names them: the probe its parent's, origin-has and origin-copy
	// the one registry each of their logins was given for.
	logins map[string]bool
}

// shared is what the copies of one client have in common.
type shared struct {
	mu     sync.Mutex
	token  map[string]string
	silent map[string]bool // hosts that gave no answer to every try of a request
}

// newClient is a client whose login goes to the named registries (scheme and
// host) only.
func newClient(ctx context.Context, timeout time.Duration, user, pass string, registries ...string) *client {
	var logins map[string]bool
	for _, r := range registries {
		if logins == nil {
			logins = map[string]bool{}
		}
		logins[hostKey(r)] = true
	}
	delete(logins, "")
	return &client{
		ctx: ctx,
		http: &http.Client{Timeout: timeout, CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		}},
		user: user, pass: pass, logins: logins, shared: newShared(),
	}
}

func newShared() *shared {
	return &shared{token: map[string]string{}, silent: map[string]bool{}}
}

// maxTries is how often a patient client sends one request.
const maxTries = 5

// patient is c trying a request again that failed in passing.
func (c *client) patient(pause time.Duration) *client {
	d := *c
	d.tries, d.pause = maxTries, pause
	return &d
}

// allowing is c giving one request the time t.
func (c *client) allowing(t time.Duration) *client {
	d, h := *c, *c.http
	h.Timeout = t
	d.http = &h
	return &d
}

// within is c with all its requests, tries and pauses ending in limit from now.
func (c *client) within(limit time.Duration) (*client, context.CancelFunc) {
	d := *c
	var cancel context.CancelFunc
	d.limit = limit
	d.ctx, cancel = context.WithTimeout(c.ctx, limit)
	return &d, cancel
}

// taking is c with d for one request, its whole body included.
func (c *client) taking(d time.Duration) *client {
	e, h := *c, *c.http
	h.Timeout = d
	e.http = &h
	return &e
}

// rest waits for d, or until the caller's context ends, and then says why.
func (c *client) rest(d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-c.ctx.Done():
		return c.ctx.Err()
	case <-t.C:
		return nil
	}
}

// mayLogin says whether the login may be sent to the address u. An address the
// login is for over http may be asked over https too, never the other way
// round: the login of a parent known by https is not sent in the clear.
func (c *client) mayLogin(u string) bool {
	k := hostKey(u)
	return c.logins == nil || c.logins[k] || (k != "" && !plain(u) && c.logins["http://"+k])
}

// plain says whether u is read without encryption.
func plain(u string) bool {
	p, err := url.Parse(u)
	return err == nil && p.Scheme == "http"
}

// hostPath is the host and the path of u, for a message: the query of a
// redirect to a store of blobs can hold a signature that is good for a read.
func hostPath(u string) string {
	p, err := url.Parse(u)
	if err != nil {
		return "an address that cannot be read"
	}
	return p.Host + p.EscapedPath()
}

// withoutQuery is err with its address cut to host and path (hostPath).
func withoutQuery(err error) error {
	var e *url.Error
	if !errors.As(err, &e) {
		return err
	}
	return &url.Error{Op: e.Op, URL: hostPath(e.URL), Err: e.Err}
}

// hostKey is the host of u in lower case, without the port its scheme implies;
// that of an http address begins with http://.
func hostKey(u string) string {
	p, err := url.Parse(u)
	if err != nil || p.Host == "" {
		return ""
	}
	host := strings.ToLower(p.Host)
	switch p.Scheme {
	case "https":
		return strings.TrimSuffix(host, ":443")
	case "http":
		return "http://" + strings.TrimSuffix(host, ":80")
	}
	return host
}

// parentHosts are the hosts a node sends its login to: the endpoints of the
// names the node map rewrites into a project of the parent's registry, which is
// how the provider modules choose the hosts of the node's registry login, and
// the origin itself. A name that keeps its own registry has no rewrite: that
// registry belongs to a third party and is read without a login.
func parentHosts(mirrors map[string]mirror, origin string) map[string]bool {
	hosts := map[string]bool{}
	for _, m := range mirrors {
		if len(m.Rewrite) == 0 {
			continue
		}
		for _, e := range m.Endpoint {
			hosts[hostKey(e)] = true
		}
	}
	hosts[hostKey(origin)] = true
	delete(hosts, "")
	return hosts
}

// anonymous is c without its login.
func (c *client) anonymous() *client {
	d := *c
	d.user, d.pass, d.shared = "", "", newShared()
	return &d
}

type reply struct {
	status int
	header http.Header
	body   []byte
	sum    string // the digest of the whole body (limit unkept)
	auth   string // the Authorization the request was answered with
	cut    bool   // a 200 whose body ended short of its Content-Length (of raw: at every try)
	err    error
}

// unkept as a limit reads the whole reply body and keeps only its digest.
const unkept = -1

// maxBody is the most of a reply body a manifest or a token read keeps.
const maxBody = 8 << 20

// passing says whether the same request may well be answered a moment later: no
// answer or a broken one, 429, 5xx. 404, 401 and 403 are answers.
func (r reply) passing() bool {
	return r.err != nil || r.status == http.StatusTooManyRequests || r.status >= http.StatusInternalServerError
}

// retryAfter is the pause a reply asks for (0: none).
func retryAfter(h http.Header) time.Duration {
	v := h.Get("Retry-After")
	if n, err := strconv.Atoi(v); err == nil && n > 0 {
		return time.Duration(n) * time.Second
	}
	if t, err := http.ParseTime(v); err == nil {
		return max(0, time.Until(t))
	}
	return 0
}

// raw sends one request, again while it fails in passing and c has tries and
// time left, and keeps at most limit bytes of the reply body. When a patient
// client gives up, the error says after how many tries. One body that ended short
// can be a broken connection, so the reply is cut only when all of a patient
// client's tries were.
func (c *client) raw(method, u string, header http.Header, limit int64) reply {
	host, tries := hostOf(u), c.tries
	c.shared.mu.Lock()
	if c.shared.silent[host] {
		tries = 1
	}
	c.shared.mu.Unlock()
	cut := true
	for n, pause := 1, c.pause; ; n, pause = n+1, 2*pause {
		r := c.once(method, u, header, limit)
		cut = cut && r.cut
		r.cut = cut && c.tries > 1 && n == c.tries
		if r.status != 0 {
			c.setSilent(host, false)
		}
		if c.tries <= 1 || !r.passing() {
			return r
		}
		wait := max(pause/2+rand.N(pause/2+1), retryAfter(r.header)) //nolint:gosec // G404: jitter, no secret
		end, limited := c.ctx.Deadline()
		over := limited && time.Until(end) <= wait
		if n < tries && !over && c.rest(wait) == nil {
			continue
		}
		if r.status == 0 && !errors.Is(c.ctx.Err(), context.Canceled) {
			c.setSilent(host, true)
		}
		if r.err == nil {
			r.err = fmt.Errorf("http=%d", r.status)
		}
		word := "tries"
		if n == 1 {
			word = "try"
		}
		r.err = fmt.Errorf("%w after %d %s", r.err, n, word)
		switch {
		case errors.Is(c.ctx.Err(), context.Canceled):
			r.err = fmt.Errorf("%w (the run was cancelled)", r.err)
		case over && n < tries:
			r.err = fmt.Errorf("%w (the %s for this image are over)", r.err, c.limit)
		}
		return r
	}
}

func (c *client) setSilent(host string, silent bool) {
	c.shared.mu.Lock()
	defer c.shared.mu.Unlock()
	c.shared.silent[host] = silent
}

// once sends one request, one time.
func (c *client) once(method, u string, header http.Header, limit int64) reply {
	req, err := http.NewRequestWithContext(c.ctx, method, u, nil)
	if err != nil {
		return reply{err: withoutQuery(err)}
	}
	req.Header = header.Clone()
	if c.send != "" {
		f, err := os.Open(c.send)
		if err != nil {
			return reply{err: err}
		}
		defer func() { _ = f.Close() }()
		st, err := f.Stat()
		if err != nil {
			return reply{err: err}
		}
		req.Body, req.ContentLength = f, st.Size()
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return reply{err: withoutQuery(err)}
	}
	defer func() { _ = resp.Body.Close() }()
	if limit == unkept {
		h := sha256.New()
		to := io.Writer(h)
		if c.keep != "" {
			f, err := os.Create(c.keep)
			if err != nil {
				return reply{err: err}
			}
			defer func() { _ = f.Close() }()
			to = io.MultiWriter(h, f)
		}
		n, err := io.Copy(to, resp.Body)
		var late net.Error
		cut := err != nil && resp.StatusCode == http.StatusOK && n < resp.ContentLength &&
			c.keep == "" && c.ctx.Err() == nil && (!errors.As(err, &late) || !late.Timeout())
		return reply{status: resp.StatusCode, header: resp.Header, sum: "sha256:" + hex.EncodeToString(h.Sum(nil)), cut: cut, err: err}
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, limit))
	return reply{status: resp.StatusCode, header: resp.Header, body: body, err: err}
}

var challengeParam = regexp.MustCompile(`(\w+)="([^"]*)"`)

// bearer gives the token a challenge of the registry at asked asks for, from the cache or from its realm,
// and whether it came from the cache; refused is a cached token the registry no
// longer takes. Without a token, the reply is that of a realm that could not be
// read (its err is set), or empty when the realm answered and gave none.
//
// The login is sent only when both the registry and the realm it names are
// addresses the login is for: a token bought with it goes to the registry that
// asked. The realm of a registry read over https is never asked over http with
// the login.
func (c *client) bearer(asked, challenge, refused string) (tok string, cached bool, bad reply) {
	params := map[string]string{}
	for _, m := range challengeParam.FindAllStringSubmatch(challenge, -1) {
		params[m[1]] = m[2]
	}
	realm := params["realm"]
	if realm == "" {
		return "", false, reply{}
	}
	q := url.Values{}
	for _, k := range []string{"service", "scope"} {
		if params[k] != "" {
			q.Set(k, params[k])
		}
	}
	u := realm
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	login := c.pass != "" && c.mayLogin(asked)
	if login && plain(realm) && !plain(asked) {
		return "", false, reply{err: fmt.Errorf("%s names the token service %s over http: the login is not sent without encryption", hostOf(asked), hostOf(realm))}
	}
	if login && !c.mayLogin(realm) {
		return "", false, reply{err: fmt.Errorf("%s names the token service %s, which is not an address of the parent: the login is not sent there", hostOf(asked), hostOf(realm))}
	}
	key := u
	if !login {
		key = "without a login " + u
	}
	c.shared.mu.Lock()
	tok, cached = c.shared.token[key]
	c.shared.mu.Unlock()
	if cached && tok != refused {
		return tok, true, reply{}
	}
	h := http.Header{"Accept": {"application/json"}}
	if login {
		h.Set("Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte(c.user+":"+c.pass)))
	}
	ask := *c
	ask.send = "" // the blob of an upload is not for the realm
	r := ask.raw(http.MethodGet, u, h, maxBody)
	if r.err != nil {
		return "", false, reply{err: fmt.Errorf("the token of %s: %w", hostOf(u), r.err)}
	}
	if r.status != http.StatusOK {
		return "", false, reply{}
	}
	var d struct {
		Token       string `json:"token"`
		AccessToken string `json:"access_token"`
	}
	if json.Unmarshal(r.body, &d) != nil {
		return "", false, reply{}
	}
	tok = d.Token
	if tok == "" {
		tok = d.AccessToken
	}
	if tok != "" {
		c.shared.mu.Lock()
		c.shared.token[key] = tok
		c.shared.mu.Unlock()
	}
	return tok, false, reply{}
}

// do sends a request, answers one 401 challenge (a second one when the token
// was a cached one: it can have expired) and follows up to three redirects. A credential
// never goes to a host other than the one asked, and never from https to http:
// from such a step on the request goes without the login, also on the same host.
func (c *client) do(method, u string, header http.Header) reply {
	return c.doLimit(method, u, header, maxBody)
}

// doLimit is do keeping at most limit bytes of the body of the last reply.
func (c *client) doLimit(method, u string, header http.Header, limit int64) reply {
	header = header.Clone()
	if header == nil {
		header = http.Header{}
	}
	host := hostOf(u)
	r := c.raw(method, u, header, limit)
	answered := false
	stale := "" // the cached token just sent
	for hops := 0; hops < 5 && r.err == nil; hops++ {
		if r.status == http.StatusUnauthorized && (!answered || (stale != "" && header.Get("Authorization") == "Bearer "+stale)) {
			answered = true
			ch := r.header.Get("WWW-Authenticate")
			switch {
			case strings.HasPrefix(strings.ToLower(ch), "bearer"):
				tok, cached, bad := c.bearer(u, ch, stale)
				if bad.err != nil {
					return bad
				}
				if tok == "" {
					return r
				}
				stale = ""
				if cached {
					stale = tok
				}
				header.Set("Authorization", "Bearer "+tok)
			case strings.HasPrefix(strings.ToLower(ch), "basic") && c.pass != "" && c.mayLogin(u):
				header.Set("Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte(c.user+":"+c.pass)))
			default:
				return r
			}
			r = c.raw(method, u, header, limit)
			continue
		}
		if r.status >= 300 && r.status < 400 && r.header.Get("Location") != "" {
			next, err := url.Parse(u)
			if err != nil {
				return r
			}
			loc, err := next.Parse(r.header.Get("Location"))
			if err != nil {
				return r
			}
			if plain(loc.String()) && !plain(u) {
				header.Del("Authorization")
				c = c.anonymous()
			}
			u = loc.String()
			if hostOf(u) != host {
				header.Del("Authorization")
				host = hostOf(u)
			}
			r = c.raw(method, u, header, limit)
			continue
		}
		break
	}
	r.auth = header.Get("Authorization")
	return r
}

func hostOf(u string) string {
	p, err := url.Parse(u)
	if err != nil {
		return ""
	}
	return p.Host
}

// proxiedBy names the proxy project into which the node map rewrites the host
// of u, or "" when that host is not a registry the origin proxies. On every
// fresh install the variables document's ORIGIN_REGISTRY_HOST is ghcr.io, one
// such registry; the origin itself (harbor.openova.io) is served at the root.
func proxiedBy(u string, mirrors map[string]mirror, proxies map[string]bool) string {
	p, err := url.Parse(u)
	if err != nil || p.Host == "" {
		return ""
	}
	for _, h := range []string{p.Host, p.Hostname()} {
		for _, to := range mirrors[h].Rewrite {
			if project, _, _ := strings.Cut(to, "/"); proxies[project] {
				return project
			}
		}
	}
	return ""
}

// ---- the walk

type manifest struct {
	MediaType string `json:"mediaType"`
	Schema    int    `json:"schemaVersion"`
	Manifests []struct {
		Digest   string `json:"digest"`
		Platform struct {
			OS   string `json:"os"`
			Arch string `json:"architecture"`
		} `json:"platform"`
	} `json:"manifests"`
	Config struct {
		Digest string `json:"digest"`
		Size   int64  `json:"size"`
	} `json:"config"`
	Layers []struct {
		Digest string `json:"digest"`
		Size   int64  `json:"size"`
	} `json:"layers"`
	FSLayers []struct {
		BlobSum string `json:"blobSum"`
	} `json:"fsLayers"`
}

type walked struct {
	stage  string // "" when every manifest answered
	status int
	detail string
	child  string
	config string
	blobs  []string
	sizes  map[string]int64 // the size each blob's descriptor gives (none for schema 1)
	others []half           // the images of a first-party index for its other platforms
}

// half is the image an index names for one platform.
type half struct{ platform, digest string }

// others are the images the index names beside its linux/amd64 one, when repo is
// first-party: those run on every platform they are published for. A Sovereign
// runs the images of other projects on linux/amd64 only, so none is named for
// them. unknown/unknown is a record of the build and no image.
func (m manifest) others(repo, amd64 string) []half {
	if _, ours := published(repo); !ours {
		return nil
	}
	var l []half
	for _, e := range m.Manifests {
		p := e.Platform.OS + "/" + e.Platform.Arch
		if e.Digest != amd64 && p != "unknown/unknown" {
			l = append(l, half{p, e.Digest})
		}
	}
	return l
}

func (c *client) manifests(base, repo, reference string) walked {
	r := c.do(http.MethodGet, fmt.Sprintf("%s/v2/%s/manifests/%s", base, repo, reference), http.Header{"Accept": {accept}})
	if r.err != nil {
		return walked{stage: "index", detail: r.err.Error()}
	}
	if r.status != http.StatusOK {
		return walked{stage: "index", status: r.status}
	}
	var m manifest
	if json.Unmarshal(r.body, &m) != nil {
		return walked{stage: "index", status: r.status, detail: "the manifest is not JSON"}
	}
	w := walked{}
	if len(m.Manifests) > 0 {
		for _, e := range m.Manifests {
			if e.Platform.OS == "linux" && e.Platform.Arch == "amd64" {
				w.child = e.Digest
				break
			}
		}
		if w.child == "" {
			return walked{stage: "child", detail: "the index carries no linux/amd64 entry"}
		}
		w.others = m.others(repo, w.child)
		r = c.do(http.MethodGet, fmt.Sprintf("%s/v2/%s/manifests/%s", base, repo, w.child), http.Header{"Accept": {accept}})
		if r.err != nil {
			return walked{stage: "child", child: w.child, detail: r.err.Error()}
		}
		if r.status != http.StatusOK {
			return walked{stage: "child", child: w.child, status: r.status}
		}
		m = manifest{}
		if json.Unmarshal(r.body, &m) != nil {
			return walked{stage: "child", child: w.child, detail: "the child manifest is not JSON"}
		}
	}
	w.sizes = map[string]int64{}
	if m.Config.Digest != "" {
		w.config = m.Config.Digest
		w.blobs = append(w.blobs, m.Config.Digest)
		w.sizes[m.Config.Digest] = m.Config.Size
	}
	for _, l := range m.Layers {
		w.blobs = append(w.blobs, l.Digest)
		w.sizes[l.Digest] = l.Size
	}
	for _, l := range m.FSLayers {
		w.blobs = append(w.blobs, l.BlobSum)
	}
	if len(w.blobs) == 0 {
		return walked{stage: "config", child: w.child, detail: "the manifest names no blob"}
	}
	return w
}

// heads asks for each blob by HEAD and returns the missing ones (404), or the
// first other answer as an error.
func (c *client) heads(base, repo string, blobs []string) ([]string, error) {
	var missing []string
	for _, b := range blobs {
		r := c.do(http.MethodHead, fmt.Sprintf("%s/v2/%s/blobs/%s", base, repo, b), http.Header{})
		switch {
		case r.err != nil:
			return nil, fmt.Errorf("blob %s: %w", short(b), r.err)
		case r.status == http.StatusOK:
		case r.status == http.StatusNotFound:
			missing = append(missing, b)
		default:
			return nil, fmt.Errorf("blob %s http=%d", short(b), r.status)
		}
	}
	return missing, nil
}

// gone says whether the reply to the read of a whole blob shows that the registry
// does not have it: 404, other bytes than the digest names, or a body that ended
// short at every try.
func (r reply) gone(digest string) bool {
	return r.cut || (r.err == nil && (r.status == http.StatusNotFound || (r.status == http.StatusOK && r.sum != digest)))
}

// unread reads each blob whole and returns those that are gone. Any other answer
// but the blob is an error.
func (c *client) unread(base, repo string, blobs []string) ([]string, error) {
	var missing []string
	for _, b := range blobs {
		r := c.doLimit(http.MethodGet, fmt.Sprintf("%s/v2/%s/blobs/%s", base, repo, b), http.Header{}, unkept)
		switch {
		case r.gone(b):
			missing = append(missing, b)
		case r.err != nil:
			return nil, fmt.Errorf("blob %s: %w", short(b), r.err)
		case r.status != http.StatusOK:
			return nil, fmt.Errorf("blob %s http=%d", short(b), r.status)
		}
	}
	return missing, nil
}

// upload stores the file, whose digest is digest, as a blob of repo. A failure in
// passing starts a new upload: the blob is named by its content, so sending it
// twice stores it once.
func (c *client) upload(base, repo, digest, file string) error {
	one := *c
	one.tries = 1
	for n, pause := 1, c.pause; ; n, pause = n+1, 2*pause {
		r := one.uploadOnce(base, repo, digest, file)
		if r.err == nil && r.status == http.StatusCreated {
			return nil
		}
		err := r.err
		if err == nil {
			err = fmt.Errorf("http=%d", r.status)
		}
		wait := max(pause/2+rand.N(pause/2+1), retryAfter(r.header)) //nolint:gosec // G404: jitter, no secret
		if !r.passing() || n >= c.tries || c.rest(wait) != nil {
			return err
		}
	}
}

func (c *client) uploadOnce(base, repo, digest, file string) reply {
	start := fmt.Sprintf("%s/v2/%s/blobs/uploads/", base, repo)
	r := c.do(http.MethodPost, start, http.Header{})
	if r.err != nil || r.status != http.StatusAccepted {
		return r
	}
	from, err := url.Parse(start)
	if err != nil {
		return reply{err: err}
	}
	to, err := from.Parse(r.header.Get("Location"))
	if err != nil {
		return reply{err: err}
	}
	if to.Host != from.Host {
		return reply{status: r.status, err: fmt.Errorf("the upload was sent to another host (%s)", to.Host)}
	}
	to.Scheme = from.Scheme
	q := to.Query()
	q.Set("digest", digest)
	to.RawQuery = q.Encode()
	put := *c
	put.send = file
	header := http.Header{"Content-Type": {"application/octet-stream"}}
	if r.auth != "" {
		header.Set("Authorization", r.auth) // so that no 401 comes in the middle of the body
	}
	return put.do(http.MethodPut, to.String(), header)
}

// lost is what a registry does not serve of an image whose manifest it serves.
type lost struct {
	blobs    int      // how many blobs its images have, one they share counted once
	configs  []string // the configs that are absent or have other bytes
	layers   []string // the layers that are absent or have other bytes
	platform string   // of the first image that lacks one; "" for the linux/amd64 or only image
}

func (l lost) none() bool { return len(l.configs) == 0 && len(l.layers) == 0 }

func (l lost) String() string {
	n, first := len(l.configs)+len(l.layers), ""
	if len(l.configs) > 0 {
		first = "the config " + short(l.configs[0])
	} else if n > 0 {
		first = "layer " + short(l.layers[0])
	}
	if l.platform != "" {
		first += " of its " + l.platform + " image"
	}
	return fmt.Sprintf("%d of its %d blobs, first %s", n, l.blobs, first)
}

// lacks says what the registry does not serve of the images of p, for every
// platform. A blob that an earlier image of p has too is read once.
func (c *client) lacks(base, repo string, p pulled) (lost, error) {
	var l lost
	read := map[string]bool{}
	for _, h := range append([]half{{digest: p.image}}, p.others...) {
		whole := l.none()
		err := c.lacksOf(base, repo, h.digest, read, &l)
		if whole && !l.none() {
			l.platform = h.platform
		}
		if err != nil {
			return l, err
		}
	}
	return l, nil
}

// lacksOf adds to l what the registry does not serve of the image manifest digest
// of repo, but for the blobs in read, and adds its blobs there. The config and every layer are read whole and compared with their
// digests: a HEAD can be answered from what the registry remembers of a blob its
// storage has lost. A layer is asked for by HEAD first, as a node does, and one
// that is absent there is lost without a read.
func (c *client) lacksOf(base, repo, digest string, read map[string]bool, l *lost) error {
	w := c.manifests(base, repo, digest)
	if w.stage != "" {
		return fmt.Errorf("the manifest %s was served and now is not (http=%d %s)", short(digest), w.status, w.detail)
	}
	layers := slices.DeleteFunc(slices.Clone(w.blobs), func(b string) bool { return read[b] })
	l.blobs += len(layers)
	for _, b := range layers {
		read[b] = true
	}
	if w.config != "" && len(layers) > 0 && layers[0] == w.config {
		layers = layers[1:]
		r := c.doLimit(http.MethodGet, fmt.Sprintf("%s/v2/%s/blobs/%s", base, repo, w.config), http.Header{}, unkept)
		switch {
		case r.gone(w.config):
			l.configs = append(l.configs, w.config)
		case r.err != nil:
			return fmt.Errorf("the config %s: %w", short(w.config), r.err)
		case r.status != http.StatusOK:
			return fmt.Errorf("the config %s http=%d", short(w.config), r.status)
		}
	}
	slices.Sort(layers)
	layers = slices.Compact(layers)
	absent, err := c.heads(base, repo, layers)
	if err != nil {
		return err
	}
	layers = slices.DeleteFunc(layers, func(b string) bool { return slices.Contains(absent, b) })
	hollow, err := c.taking(c.limit/3).unread(base, repo, layers)
	l.layers = append(append(l.layers, absent...), hollow...)
	return err
}

// reader is the client that reads p at the origin: the login's, or, where the
// pull-through project (it is public) refuses that login, one without a login.
func (c *client) reader(base string, p place) *client {
	if p.through {
		r := c.do(http.MethodGet, fmt.Sprintf("%s/v2/%s/manifests/%s", base, p.origin, p.reference), http.Header{"Accept": {accept}})
		if r.err == nil && (r.status == http.StatusUnauthorized || r.status == http.StatusForbidden) {
			return c.anonymous()
		}
	}
	return c
}

func short(d string) string {
	if len(d) > 19 {
		return d[:19]
	}
	return d
}

// unanswered tells whether err is a request the server took and did not answer
// in the client's time. A connection that never stood is not that.
func unanswered(err error) bool {
	var op *net.OpError
	if errors.As(err, &op) && op.Op == "dial" {
		return false
	}
	var te interface{ Timeout() bool }
	return errors.As(err, &te) && te.Timeout()
}

// holding is what held read of one image's blobs.
type holding struct {
	missing []string      // answered 404
	slowest time.Duration // the longest answer
	unread  int           // blobs without an answer when err ended the read
	waited  time.Duration // how long the request that err ended was held
	err     error
}

// held asks for each blob by HEAD, as heads does, and holds each request open
// until it is answered or bound has passed since the first: a pull-through
// cache answers for a blob it does not hold only once it has fetched it whole.
// Every blob is given at least the client's own timeout.
func (c *client) held(base, repo string, blobs []string, bound time.Duration) holding {
	var h holding
	until := time.Now().Add(bound)
	for i, b := range blobs {
		start := time.Now()
		absent, err := c.allowing(max(time.Until(until), c.http.Timeout)).heads(base, repo, []string{b})
		took := time.Since(start)
		if err != nil {
			h.unread, h.waited, h.err = len(blobs)-i, took, err
			return h
		}
		h.missing = append(h.missing, absent...)
		h.slowest = max(h.slowest, took)
	}
	return h
}

// reread reads the missing blobs through the node path again, at once when
// now is set and then every `every`, until none is missing or `bound` has
// passed since `since`. A request is held open for what is left of `bound`, and
// at least for the client's own timeout, so that many slow blobs do not take
// `bound` each. It returns the blobs still missing and, for each
// blob that became readable, how long after `since` it was first read. This is
// a poll, bounded by `bound`: the origin fills such a blob by itself, and a
// registry offers no watch.
func (c *client) reread(base, repo string, missing []string, since time.Time, bound, every time.Duration, now bool) ([]string, map[string]time.Duration, error) {
	after := map[string]time.Duration{}
	for len(missing) > 0 && time.Since(since) < bound {
		if !now {
			if err := c.rest(every); err != nil {
				return nil, nil, err
			}
		}
		now = false
		var still []string
		for _, b := range missing {
			absent, err := c.allowing(max(bound-time.Since(since), c.http.Timeout)).heads(base, repo, []string{b})
			if err != nil {
				return nil, nil, err
			}
			if len(absent) == 0 {
				after[b] = time.Since(since)
			}
			still = append(still, absent...)
		}
		missing = still
	}
	return missing, after, nil
}

// longest is the longest of the times in after of the blobs in of.
func longest(after map[string]time.Duration, of []string) time.Duration {
	var d time.Duration
	for _, b := range of {
		d = max(d, after[b])
	}
	return d.Round(time.Second)
}

// ---- the fill: a GET of a proxied blob at the origin

// defaultFillMaxBytes bounds the bytes one run reads to fill. The case is the
// tiny blob: on 20 November 2026 the eight blobs no wait filled were 67 to 351
// bytes, 1,460 in all, and were filled by hand. 16 MiB is more than 10,000
// times that and covers any config or small layer. A larger layer is never
// read by a pre-flight: it is left to the origin's own pull, which the second
// manifest request starts, for -fill-wait. A large layer that only a GET
// fills is therefore NEVER FILLED by design, and the line names it and the
// bound: it needs a GET of it at the origin by hand, or a run with a larger
// -fill-max-bytes. The bytes are read and dropped, so the bound is also the
// most the fill ever holds in memory.
const defaultFillMaxBytes = 16 << 20

// fillState is what became of one object the fill met, by <repo>@<digest>.
type fillState struct {
	size     int64
	status   string // asking, fetched, stopped, refused
	why      string
	readable bool          // read through the node path after the fill
	after    time.Duration // how long after it was found missing it was read
	done     chan struct{} // closed once status is no longer asking
}

// filler asks the origin, by GET and at once, for a blob of a proxy project
// that the node path cannot read: the origin stores such a blob only when it
// is asked for it by GET, and the relay in front of it asks by HEAD first, so
// no wait fills it. The GET goes to the same path of the same proxy project,
// with the node's own credential: a pull, at the origin itself and never at a
// registry the origin proxies (see proxiedBy). A hosted project is never asked
// (a miss there is MISSING AT THE ORIGIN), nothing is pushed, and the
// registry's admin API is never called.
type filler struct {
	c      *client
	origin string
	max    int64
	mu     sync.Mutex
	used   int64
	state  map[string]*fillState
}

// fillOutcome is what the fill did for one image: the status each blob it met
// ended in (fetched, stopped, refused) and why, and what it fetched.
type fillOutcome struct {
	status, why map[string]string
	fetched     int
	bytes       int64
}

// fill asks the origin, smallest first, for each blob of repo in missing. An
// object another image of the run asked for already is not asked again: its
// answer is waited for and counted here as well, with its size. An
// object whose size the manifest does not give, or that does not fit in what
// is left of -fill-max-bytes, is not asked for: it is stopped, and only the
// origin's own pull can fill it.
func (f *filler) fill(repo string, missing []string, sizes map[string]int64) fillOutcome {
	order := append([]string(nil), missing...)
	sort.SliceStable(order, func(i, j int) bool { return sizes[order[i]] < sizes[order[j]] })
	o := fillOutcome{status: map[string]string{}, why: map[string]string{}}
	for _, b := range order {
		key, size := repo+"@"+b, sizes[b]
		f.mu.Lock()
		s, seen := f.state[key]
		if !seen {
			s = &fillState{size: size, status: "asking", done: make(chan struct{})}
			switch {
			case size <= 0:
				s.status, s.why = "stopped", fmt.Sprintf("%s: the manifest gives no size", short(b))
			case f.used+size > f.max:
				s.status, s.why = "stopped", fmt.Sprintf("%s of %d bytes is over the fill bound of %d bytes a run (%d used)", short(b), size, f.max, f.used)
			default:
				f.used += size
			}
			if s.status != "asking" {
				close(s.done)
			}
			f.state[key] = s
		}
		ask := !seen && s.status == "asking"
		f.mu.Unlock()
		if ask {
			// At most the size the manifest gives: a registry that serves more
			// serves another object, and the bound holds either way.
			r := f.c.doLimit(http.MethodGet, fmt.Sprintf("%s/v2/%s/blobs/%s", f.origin, repo, b), http.Header{}, size)
			f.mu.Lock()
			switch {
			case r.err != nil:
				f.used -= size
				s.status, s.why = "refused", fmt.Sprintf("%s: %v", short(b), r.err)
			case r.status != http.StatusOK:
				f.used -= size
				s.status, s.why = "refused", fmt.Sprintf("%s: http=%d", short(b), r.status)
			default:
				f.used += int64(len(r.body)) - size
				s.status, s.size = "fetched", int64(len(r.body))
			}
			close(s.done)
			f.mu.Unlock()
		}
		// Another image of the run may still be asking for the same object:
		// its answer is this image's answer too, so wait for it.
		<-s.done
		f.mu.Lock()
		o.status[b], o.why[b] = s.status, s.why
		if s.status == "fetched" {
			o.fetched++
			o.bytes += s.size
		}
		f.mu.Unlock()
	}
	return o
}

// settled records when the node path first read each object of repo the fill
// met: the first image that reads a shared object sets it.
func (f *filler) settled(repo string, after map[string]time.Duration) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for b, d := range after {
		if s, ok := f.state[repo+"@"+b]; ok && !s.readable {
			s.readable, s.after = true, d
		}
	}
}

// filledHow says, for a PASS line, which way the blobs found missing were
// filled and after how long. Without a fill every blob was filled by the
// origin's own pull, and the line keeps the form it had before the fill.
func filledHow(asked []string, after map[string]time.Duration, o fillOutcome) string {
	var got, own []string
	for _, b := range asked {
		if o.status[b] == "fetched" {
			got = append(got, b)
		} else {
			own = append(own, b)
		}
	}
	if len(got) == 0 {
		return fmt.Sprintf("filled after %s", longest(after, own))
	}
	how := fmt.Sprintf("filled by a GET at the origin, %d object(s), %d bytes, after %s", len(got), o.bytes, longest(after, got))
	if len(own) > 0 {
		how += fmt.Sprintf("; filled by the origin's own pull, %d object(s), after %s", len(own), longest(after, own))
	}
	return how
}

// note says, for a NEVER FILLED line, what became of the blobs still missing.
func (o fillOutcome) note(missing []string, wait time.Duration) string {
	count, first := map[string]int{}, map[string]string{}
	for _, b := range missing {
		st := o.status[b]
		count[st]++
		if first[st] == "" {
			first[st] = o.why[b]
		}
	}
	var parts []string
	if n := count["fetched"]; n > 0 {
		parts = append(parts, fmt.Sprintf("%d fetched at once by a GET at the origin and still not read through the node path after %s", n, wait))
	}
	if n := count["stopped"]; n > 0 {
		parts = append(parts, fmt.Sprintf("%d not fetched and not filled by the origin's own pull within %s either, left unfilled by design (a GET of it at the origin by hand, or a larger -fill-max-bytes), first %s", n, wait, first["stopped"]))
	}
	if n := count["refused"]; n > 0 {
		parts = append(parts, fmt.Sprintf("the origin refused the GET of %d, first %s", n, first["refused"]))
	}
	if n := o.fetched - count["fetched"]; n > 0 {
		parts = append(parts, fmt.Sprintf("%d other(s) of the image filled by a GET at the origin", n))
	}
	return "the fill: " + strings.Join(parts, "; ")
}

// report writes every object the run found missing: which way it was filled
// and after how long, or why it was not, and what the fill leaves unfilled by
// design.
func (f *filler) report(w io.Writer) {
	f.mu.Lock()
	defer f.mu.Unlock()
	keys := make([]string, 0, len(f.state))
	for k := range f.state {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var got, own, unread, stopped, refused []string
	var gotBytes int64
	for _, k := range keys {
		s := f.state[k]
		switch {
		case s.readable && s.status == "fetched":
			got = append(got, k)
			gotBytes += s.size
		case s.readable:
			own = append(own, k)
		case s.status == "fetched":
			unread = append(unread, k)
		case s.status == "refused":
			refused = append(refused, k)
		default:
			stopped = append(stopped, k)
		}
	}
	say(w, "  ℹ filled %d object(s), %d bytes, by a GET through the origin's proxy project at %s (the bound: %d bytes a run, %d read)\n",
		len(got), gotBytes, f.origin, f.max, f.used)
	for _, k := range got {
		say(w, "    filled %s %d bytes by a GET at the origin after %s\n", k, f.state[k].size, f.state[k].after.Round(time.Second))
	}
	if len(own) > 0 {
		say(w, "  ℹ filled %d object(s) by the origin's own pull (over the bound, or the GET did not fill it)\n", len(own))
	}
	for _, k := range own {
		say(w, "    filled %s %d bytes by the origin's own pull after %s\n", k, f.state[k].size, f.state[k].after.Round(time.Second))
	}
	for _, k := range unread {
		say(w, "  ⚠ fetched %s %d bytes at the origin, and the node path still does not read it\n", k, f.state[k].size)
	}
	for _, k := range stopped {
		say(w, "  ⚠ not fetched %s %d bytes, and the origin's own pull did not fill it: %s\n", k, f.state[k].size, f.state[k].why)
	}
	for _, k := range refused {
		say(w, "  ⚠ the origin refused the GET of %s: %s\n", k, f.state[k].why)
	}
	say(w, "  ℹ left unfilled by design: a blob over the fill bound that only a GET fills (NEVER FILLED, the line names it and the bound: GET it at the origin by hand, or run again with a larger -fill-max-bytes, the script's PROBE_FILL_MAX_BYTES); and every image this list does not hold (never probed, never filled: when one of its blobs is one only a GET fills, this check passes and its Pod stays in ImagePullBackOff at the fire)\n")
}

type probeConfig struct {
	mirrors   map[string]mirror
	proxies   map[string]bool
	user      string
	fillWait  time.Duration
	fillEvery time.Duration
	fill      *filler // nil: no origin is named, nothing is filled
	// unfilled is set by the first image of the run that ends STILL FILLING:
	// the others then wait no longer than the timeout of one request.
	unfilled *atomic.Bool
}

// probe walks one ref and returns its line: PASS, FAIL or SKIP first. A
// first-party index passes when its image for every platform does.
func probe(c *client, cfg probeConfig, ref string) string {
	line, others := probeImage(c, cfg, ref, half{platform: "linux/amd64"})
	for _, h := range others {
		if !strings.HasPrefix(line, "PASS ") {
			break
		}
		next, _ := probeImage(c, cfg, ref, h)
		if !strings.HasPrefix(next, "PASS ") {
			return next
		}
		_, found, _ := strings.Cut(next, " child=")
		line += " " + h.platform + " child=" + found
	}
	return line
}

// probeImage walks the image of ref for one platform. Without a digest it reads
// the tag, takes the linux/amd64 or only image and returns the others.
func probeImage(c *client, cfg probeConfig, ref string, of half) (string, []half) {
	res := resolve(ref, cfg.mirrors)
	switch res.kind {
	case "skip":
		return fmt.Sprintf("SKIP %s %s", ref, res.why), nil
	case "fail":
		return fmt.Sprintf("FAIL %s NO NODE PATH %s", ref, res.why), nil
	}
	project, _, _ := strings.Cut(res.repo, "/")
	proxy := cfg.proxies[project]
	where := fmt.Sprintf("%s/%s:%s", res.base, res.repo, res.ref)
	reference := res.ref
	if of.digest != "" {
		reference = of.digest
		where += " (" + of.platform + ")"
	}
	w := c.manifests(res.base, res.repo, reference)
	if of.digest != "" {
		w.child = of.digest
		if w.stage == "index" && w.status != http.StatusUnauthorized && w.status != http.StatusForbidden {
			w.stage = "child"
		}
	}
	switch {
	case w.stage == "index" && (w.status == http.StatusUnauthorized || w.status == http.StatusForbidden) && !c.mayLogin(res.base):
		return fmt.Sprintf("FAIL %s stage=index http=%d %s [%s refuses a read without a login; the node's login goes only to the parent's addresses]", ref, w.status, where, hostOf(res.base)), nil
	case w.stage == "index" && (w.status == http.StatusUnauthorized || w.status == http.StatusForbidden):
		return fmt.Sprintf("FAIL %s CREDENTIAL REFUSED http=%d %s [the origin refuses the node's credential %s]", ref, w.status, where, cfg.user), nil
	case w.stage == "index" && w.status == http.StatusNotFound && !proxy:
		return fmt.Sprintf("FAIL %s MISSING AT THE ORIGIN %s [the hosted project %s has no such tag: push it there]", ref, where, project), nil
	case w.stage == "index" && w.status == http.StatusNotFound:
		return fmt.Sprintf("FAIL %s NOT AT THE ORIGIN %s [the proxy project %s answers no manifest for the tag]", ref, where, project), nil
	case w.stage == "index":
		return fmt.Sprintf("FAIL %s stage=index http=%d %s %s", ref, w.status, where, w.detail), nil
	case w.stage == "child" && w.status == http.StatusNotFound && !proxy:
		// The hosted project is written by a push, not filled by a cache: an
		// index there whose child is absent was published incompletely.
		return fmt.Sprintf("FAIL %s MISSING AT THE ORIGIN %s [the hosted project %s serves the index, but its %s child %s is absent: publish it again]",
			ref, where, project, of.platform, short(w.child)), nil
	case w.stage == "child" && w.status == http.StatusNotFound:
		return fmt.Sprintf("FAIL %s DAMAGED CACHE ENTRY %s/%s [the index is served, its %s child %s is unknown: a registry-side repair (story SOV-162); this check deletes nothing]",
			ref, res.base, res.repo, of.platform, short(w.child)), nil
	case w.stage != "":
		return fmt.Sprintf("FAIL %s stage=%s http=%d %s %s", ref, w.stage, w.status, where, w.detail), nil
	}
	hold := cfg.fillWait
	if cfg.unfilled.Load() {
		hold = 0
	}
	h := c.held(res.base, res.repo, w.blobs, hold)
	missing := h.missing
	if h.err != nil && (proxy || len(missing) == 0) {
		if !unanswered(h.err) {
			return fmt.Sprintf("FAIL %s stage=blob %s %v", ref, where, h.err), nil
		}
		cfg.unfilled.Store(true)
		return stillFilling(ref, where, h.waited, fmt.Sprintf("%d of %d blobs not read", h.unread, len(w.blobs)), missing, h.err), nil
	}
	pass := fmt.Sprintf("PASS %s -> %s child=%s blobs=%d", ref, where, short(orDash(w.child)), len(w.blobs))
	if h.slowest > c.http.Timeout {
		pass += fmt.Sprintf(" (was still filling: answered after %s)", h.slowest.Round(time.Second))
	}
	if len(missing) == 0 {
		return pass, w.others
	}
	if !proxy {
		return fmt.Sprintf("FAIL %s MISSING AT THE ORIGIN %s [%d of %d blobs of the hosted project are absent, first %s: publish it again]", ref, where, len(missing), len(w.blobs), short(missing[0])), nil
	}
	// Not cached yet. Both fills start at once: the manifest is asked for once
	// more (that starts the origin's own pull), and each missing blob within
	// the bound is asked for by GET at the origin (no wait fills a blob the
	// origin stores only on a GET). Then the blobs are read again until the
	// bound has passed: the wait is for what the GET did not fill.
	since := time.Now()
	_ = c.manifests(res.base, res.repo, reference)
	var o fillOutcome
	if cfg.fill != nil {
		o = cfg.fill.fill(res.repo, missing, w.sizes)
	}
	asked := missing
	missing, after, err := c.reread(res.base, res.repo, missing, since, cfg.fillWait, cfg.fillEvery, o.fetched > 0)
	if err != nil && unanswered(err) {
		cfg.unfilled.Store(true)
		return stillFilling(ref, where, time.Since(since), "read again after a 404", asked, err), nil
	}
	if err != nil {
		return fmt.Sprintf("FAIL %s stage=blob %s %v", ref, where, err), nil
	}
	if cfg.fill != nil {
		cfg.fill.settled(res.repo, after)
	}
	if len(missing) == 0 {
		return fmt.Sprintf("%s (was not cached yet: %s)", pass, filledHow(asked, after, o)), w.others
	}
	never := fmt.Sprintf("FAIL %s NEVER FILLED %s [%d blob(s) not cached yet and still missing after %s, first %s", ref, where, len(missing), cfg.fillWait, short(missing[0]))
	if cfg.fill == nil {
		return never + "]", nil
	}
	return fmt.Sprintf("%s; %s]", never, o.note(missing, cfg.fillWait)), nil
}

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

func readRefs(in io.Reader) ([]string, error) {
	var refs []string
	seen := map[string]bool{}
	sc := bufio.NewScanner(in)
	for sc.Scan() {
		ref := strings.TrimSpace(sc.Text())
		if ref == "" || seen[ref] {
			continue
		}
		seen[ref] = true
		refs = append(refs, ref)
	}
	return refs, sc.Err()
}

// stillFilling is the line of an image the cache had not finished fetching;
// absent are its blobs that answered 404.
func stillFilling(ref, where string, waited time.Duration, read string, absent []string, err error) string {
	known := "nothing is known to be missing"
	if len(absent) > 0 {
		known = fmt.Sprintf("%d blob(s) answered 404, first %s: not cached yet, or absent upstream", len(absent), short(absent[0]))
	}
	return fmt.Sprintf("FAIL %s STILL FILLING %s [no answer within %s (%v); %s: the cache is still fetching, %s; run it again, or give it more time with -fill-wait]",
		ref, where, waited.Round(100*time.Millisecond), err, read, known)
}

func runProbe(ctx context.Context, args []string, in io.Reader, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("probe", flag.ContinueOnError)
	fs.SetOutput(stderr)
	parallel := fs.Int("parallel", 4, "images walked at once")
	timeout := fs.Duration("timeout", 25*time.Second, "timeout of one request")
	fillWait := fs.Duration("fill-wait", 10*time.Minute, "how long the blobs of one image may take to fill: a request the cache holds while it fetches, and then once more as long for a blob that answered 404")
	fillEvery := fs.Duration("fill-every", 20*time.Second, "pause between two reads of a blob that is not cached yet")
	fillMax := fs.Int64("fill-max-bytes", defaultFillMaxBytes, "the most bytes a run reads to fill blobs at the origin (PROBE_ORIGIN)")
	if fs.Parse(args) != nil || fs.NArg() != 0 || *parallel < 1 || *fillMax < 0 {
		return 2
	}
	user, token := os.Getenv("PROBE_USER"), os.Getenv("PROBE_TOKEN")
	if user == "" || token == "" {
		sayln(stdout, "IMAGE-PATH FAIL 0/0: no credential (PROBE_USER and PROBE_TOKEN: the registry login a node is given); an anonymous read is not what a node does")
		return 2
	}
	cfg := probeConfig{user: user, unfilled: &atomic.Bool{}, fillWait: *fillWait, fillEvery: *fillEvery, proxies: map[string]bool{}}
	if err := json.Unmarshal([]byte(os.Getenv("PROBE_MIRRORS")), &cfg.mirrors); err != nil || len(cfg.mirrors) == 0 {
		sayln(stdout, "IMAGE-PATH FAIL 0/0: PROBE_MIRRORS holds no node registry map")
		return 2
	}
	var proxies []string
	if err := json.Unmarshal([]byte(os.Getenv("PROBE_PROXY_PROJECTS")), &proxies); err != nil || len(proxies) == 0 {
		sayln(stdout, "IMAGE-PATH FAIL 0/0: PROBE_PROXY_PROJECTS names no proxy project of the origin")
		return 2
	}
	for _, p := range proxies {
		cfg.proxies[p] = true
	}
	refs, err := readRefs(in)
	if err != nil {
		sayln(stderr, err)
		return 2
	}
	if len(refs) == 0 {
		sayln(stdout, "IMAGE-PATH FAIL 0/0: no images extracted")
		return 2
	}
	origin := strings.TrimRight(os.Getenv("PROBE_ORIGIN"), "/")
	if p := proxiedBy(origin, cfg.mirrors, cfg.proxies); p != "" {
		say(stdout, "IMAGE-PATH FAIL 0/0: PROBE_ORIGIN %s is a registry the origin proxies (the node map rewrites %s into the proxy project %s), not the origin: the fill's GET carries the node's credential and is never sent there (set ORIGIN_REGISTRY_URL to the origin registry itself)\n",
			origin, hostOf(origin), p)
		return 2
	}
	c := newClient(ctx, *timeout, user, token)
	c.logins = parentHosts(cfg.mirrors, origin)
	fillDesc := ", no fill: PROBE_ORIGIN names no origin"
	if origin != "" {
		cfg.fill = &filler{c: c, origin: origin, max: *fillMax, state: map[string]*fillState{}}
		fillDesc = fmt.Sprintf(", a blob not cached yet asked for at once by a GET at %s, at most %d bytes a run, then read again for up to %s", origin, *fillMax, *fillWait)
	}
	lines := make([]string, len(refs))
	start := time.Now()
	jobs := make(chan int)
	var wg sync.WaitGroup
	for i := 0; i < *parallel; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := range jobs {
				lines[j] = probe(c, cfg, refs[j])
			}
		}()
	}
	for i := range refs {
		jobs <- i
	}
	close(jobs)
	wg.Wait()
	sort.Strings(lines)
	var pass, fail, skip, filled, gotten, slow int
	var fails, skips []string
	for _, l := range lines {
		sayln(stdout, l)
		switch {
		case strings.HasPrefix(l, "PASS "):
			pass++
			if strings.Contains(l, "was not cached yet: filled after") || strings.Contains(l, "filled by the origin's own pull") {
				filled++
			}
			if strings.Contains(l, "was not cached yet: filled by a GET") {
				gotten++
			}
			if strings.Contains(l, "(was still filling: ") {
				slow++
			}
		case strings.HasPrefix(l, "SKIP "):
			skip++
			skips = append(skips, strings.Fields(l)[1])
		default:
			fail++
			fails = append(fails, l)
		}
	}
	if skip > 0 {
		say(stdout, "  ⚠ %d ref(s) skipped (a placeholder, a policy glob or a server image, not a pull): %s\n", skip, strings.Join(first(skips, 5), " "))
	}
	if slow > 0 {
		say(stdout, "  ℹ %d image(s) were still filling: the cache answered later than %s, within %s\n", slow, *timeout, *fillWait)
	}
	if filled > 0 {
		say(stdout, "  ℹ %d image(s) were not cached yet at the origin and filled within %s\n", filled, *fillWait)
	}
	if gotten > 0 {
		say(stdout, "  ℹ %d image(s) were not cached yet at the origin and filled by a GET there\n", gotten)
	}
	if cfg.fill != nil {
		cfg.fill.report(stdout)
	}
	probed := pass + fail
	say(stdout, "  ℹ probed %d image(s) in %s (parallel=%d, credential %s, layers by HEAD%s)\n", probed, time.Since(start).Round(time.Second), *parallel, user, fillDesc)
	if probed == 0 {
		sayln(stdout, "IMAGE-PATH FAIL 0/0: no images extracted (every ref was skipped)")
		return 2
	}
	if fail == 0 {
		say(stdout, "IMAGE-PATH PASS %d images resolved through the origin (index+child+config+layers)\n", pass)
		return 0
	}
	var named []string
	for _, l := range first(fails, 5) {
		named = append(named, summary(l))
	}
	say(stdout, "IMAGE-PATH FAIL %d/%d: %s\n", fail, probed, strings.Join(named, "; "))
	return 1
}

// summary turns "FAIL <ref> <CLASS> <where> [...]" into "<ref> (<CLASS>)".
func summary(line string) string {
	f := strings.Fields(line)
	if len(f) < 3 {
		return line
	}
	var class []string
	for _, w := range f[2:] {
		if w != strings.ToUpper(w) || strings.ContainsAny(w, "/:") {
			break
		}
		class = append(class, w)
	}
	if len(class) == 0 {
		class = f[2:3]
	}
	return fmt.Sprintf("%s (%s)", f[1], strings.Join(class, " "))
}

func first(l []string, n int) []string {
	if len(l) > n {
		return l[:n]
	}
	return l
}

// ---- origin-has

// pulled is what a node pulls for a tag. image is the digest of the image
// manifest it runs: the linux/amd64 child when the tag holds an index, else
// the manifest under the tag. index is the digest of that index ("" for a
// single manifest), others are its images for other platforms. status is the
// registry's answer; inChild says that a failed answer was the child's, which
// failed names, noAmd64 that the index has no linux/amd64 entry.
type pulled struct {
	image, index     string
	others           []half
	failed           half
	status           int
	inChild, noAmd64 bool
}

// manifestDigest is the Docker-Content-Digest of a reply, else the sha256 of
// its body.
func manifestDigest(r reply) string {
	if d := r.header.Get("Docker-Content-Digest"); d != "" {
		return d
	}
	sum := sha256.Sum256(r.body)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// pull reads a tag the way a node does: the manifest under the tag and, when
// that is an index, its child for each platform by digest.
func pull(c *client, base, repo, reference string) (pulled, error) {
	get := func(ref string) reply {
		return c.do(http.MethodGet, fmt.Sprintf("%s/v2/%s/manifests/%s", base, repo, ref), http.Header{"Accept": {accept}})
	}
	r := get(reference)
	if r.err != nil {
		return pulled{}, r.err
	}
	if r.status != http.StatusOK {
		return pulled{status: r.status}, nil
	}
	var m manifest
	if json.Unmarshal(r.body, &m) != nil {
		return pulled{}, fmt.Errorf("the manifest of %s:%s is not JSON", repo, reference)
	}
	if len(m.Manifests) == 0 && !strings.Contains(m.MediaType, "index") && !strings.Contains(m.MediaType, "manifest.list") {
		return pulled{image: manifestDigest(r), status: http.StatusOK}, nil
	}
	p := pulled{index: manifestDigest(r), status: http.StatusOK}
	for _, e := range m.Manifests {
		if e.Platform.OS == "linux" && e.Platform.Arch == "amd64" {
			p.image = e.Digest
			break
		}
	}
	if p.image == "" {
		p.noAmd64 = true
		return p, nil
	}
	p.others = m.others(repo, p.image)
	for _, h := range append([]half{{"linux/amd64", p.image}}, p.others...) {
		if r = get(h.digest); r.err != nil {
			return pulled{}, r.err
		}
		if r.status != http.StatusOK {
			p.status, p.inChild, p.failed = r.status, true, h
			return p, nil
		}
	}
	return p, nil
}

// each runs f for 0..n-1, at most parallel at the same time, and waits for all.
func each(n, parallel int, f func(int)) {
	slots := make(chan struct{}, parallel)
	var wg sync.WaitGroup
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			slots <- struct{}{}
			defer func() { <-slots }()
			f(i)
		}()
	}
	wg.Wait()
}

// originHas judges one ref: its report line, and 0 when it is there, 1 when it
// is missing, 2 when a registry could not be read.
func originHas(src, dst *client, ghcr, base, ref string) (string, int) {
	p, ok := locate(ref)
	if !ok {
		return fmt.Sprintf("CANNOT READ %s: not a first-party image (%s...)", ref, firstParty), 2
	}
	want, err := pull(src, ghcr, p.ghcr, p.reference)
	switch {
	case err != nil:
		return fmt.Sprintf("CANNOT READ %s: ghcr: %v", ref, err), 2
	case want.status == http.StatusNotFound && want.inChild:
		return fmt.Sprintf("MISSING ON GHCR %s: the index names a %s child %s that ghcr does not serve", ref, want.failed.platform, want.failed.digest), 1
	case want.status == http.StatusNotFound:
		return fmt.Sprintf("MISSING ON GHCR %s: the commit pins a tag that was never published", ref), 1
	case want.status != http.StatusOK:
		return fmt.Sprintf("CANNOT READ %s: ghcr answered http=%d", ref, want.status), 2
	case want.noAmd64:
		return fmt.Sprintf("MISSING ON GHCR %s: the index %s carries no linux/amd64 image, the one a node pulls", ref, want.index), 1
	}
	dst = dst.reader(base, p)
	got, err := pull(dst, base, p.origin, p.reference)
	at := fmt.Sprintf("%s/%s:%s", base, p.origin, p.reference)
	switch {
	case err != nil:
		return fmt.Sprintf("CANNOT READ %s: the origin %s: %v", ref, base, err), 2
	case got.status == http.StatusNotFound && got.inChild:
		return fmt.Sprintf("MISSING AT THE ORIGIN %s: %s is an index whose %s child %s is absent: publish it again", ref, at, got.failed.platform, got.failed.digest), 1
	case got.status == http.StatusNotFound:
		return fmt.Sprintf("MISSING AT THE ORIGIN %s: %s is absent (ghcr has %s)", ref, at, want.image), 1
	case got.status != http.StatusOK:
		return fmt.Sprintf("CANNOT READ %s: the origin %s answered http=%d", ref, base, got.status), 2
	case got.noAmd64:
		return fmt.Sprintf("MISSING AT THE ORIGIN %s: %s is an index without a linux/amd64 image (ghcr has %s)", ref, at, want.image), 1
	case got.image != want.image:
		return fmt.Sprintf("MISSING AT THE ORIGIN %s: %s carries %s, ghcr has %s (the linux/amd64 image a node pulls)", ref, at, got.image, want.image), 1
	case want.index != "" && got.index != want.index:
		holds := "the index " + got.index
		if got.index == "" {
			holds = "only ghcr's linux/amd64 child " + got.image
		}
		return fmt.Sprintf("MISSING AT THE ORIGIN %s: %s carries %s, ghcr has the index %s: one tag, two digests (warm the ref again)", ref, at, holds, want.index), 1
	}
	gone, err := dst.lacks(base, p.origin, got)
	served := got.image
	if gone.platform != "" {
		served = got.index
	}
	switch {
	case err != nil:
		return fmt.Sprintf("CANNOT READ %s: the origin %s: %v", ref, base, err), 2
	case !gone.none():
		return fmt.Sprintf("MISSING AT THE ORIGIN %s: %s serves the manifest %s but not %s: copy it again", ref, at, served, gone), 1
	}
	return fmt.Sprintf("PRESENT %s %s", ref, want.image), 0
}

func runOriginHas(ctx context.Context, args []string, in io.Reader, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("origin-has", flag.ContinueOnError)
	fs.SetOutput(stderr)
	origin := fs.String("origin", "", "the origin registry, scheme and host (https://harbor.openova.io)")
	ghcr := fs.String("ghcr", "https://ghcr.io", "the registry the first-party images are published to")
	timeout := fs.Duration("timeout", 25*time.Second, "timeout of one request")
	parallel := fs.Int("parallel", 6, "images read at the same time")
	pause := fs.Duration("retry-pause", time.Second, "the pause before a failed request is sent again, doubled each time")
	limit := fs.Duration("image-limit", 15*time.Minute, "the time all reads of one image have")
	if fs.Parse(args) != nil || fs.NArg() != 0 || *origin == "" || *parallel < 1 {
		sayln(stdout, "ORIGIN-HAS CANNOT READ: usage: image-path origin-has -origin <scheme://host> [-ghcr <scheme://host>] < refs")
		return 2
	}
	if os.Getenv("ORIGIN_USER") == "" || os.Getenv("ORIGIN_TOKEN") == "" {
		sayln(stdout, "ORIGIN-HAS CANNOT READ: no origin credential (ORIGIN_USER and ORIGIN_TOKEN): the hosted project cannot be read, so nothing is concluded")
		return 2
	}
	refs, err := readRefs(in)
	if err != nil || len(refs) == 0 {
		sayln(stdout, "ORIGIN-HAS CANNOT READ: no first-party image to check")
		return 2
	}
	src := newClient(ctx, *timeout, os.Getenv("GHCR_USER"), os.Getenv("GHCR_TOKEN"), *ghcr).patient(*pause)
	dst := newClient(ctx, *timeout, os.Getenv("ORIGIN_USER"), os.Getenv("ORIGIN_TOKEN"), *origin).patient(*pause)
	base := strings.TrimRight(*origin, "/")
	lines, codes := make([]string, len(refs)), make([]int, len(refs))
	each(len(refs), *parallel, func(i int) {
		s, stop := src.within(*limit)
		defer stop()
		d, done := dst.within(*limit)
		defer done()
		lines[i], codes[i] = originHas(s, d, strings.TrimRight(*ghcr, "/"), base, refs[i])
	})
	var missing, unread int
	for i, line := range lines {
		sayln(stdout, line)
		switch codes[i] {
		case 1:
			missing++
		case 2:
			unread++
		}
	}
	switch {
	case unread > 0:
		say(stdout, "ORIGIN-HAS CANNOT READ %d/%d (and %d missing): nothing is concluded\n", unread, len(refs), missing)
		return 2
	case missing > 0:
		say(stdout, "ORIGIN-HAS FAIL %d/%d first-party image(s) are not at %s with the digest ghcr has\n", missing, len(refs), base)
		return 1
	}
	say(stdout, "ORIGIN-HAS PASS %d first-party image(s) at %s with the digest ghcr has\n", len(refs), base)
	return 0
}

// ---- subst: Flux's substitution of the kit

var varName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*`)

var errForm = errors.New("unsupported substitution")

func closing(text string, i int) (int, error) {
	depth := 0
	for i < len(text) {
		switch {
		case strings.HasPrefix(text[i:], "$$"):
			i += 2
			continue
		case strings.HasPrefix(text[i:], "${"):
			depth++
			i += 2
			continue
		case text[i] == '}':
			if depth == 0 {
				return i, nil
			}
			depth--
		}
		i++
	}
	return 0, fmt.Errorf("%w: a ${ is not closed", errForm)
}

func evaluate(expr string, vars map[string]string) (string, error) {
	name := varName.FindString(expr)
	if name == "" {
		return "", fmt.Errorf("%w: ${%s}", errForm, expr)
	}
	rest := expr[len(name):]
	value, set := vars[name]
	if rest == "" {
		return value, nil
	}
	for _, op := range []string{":-", ":=", "-", "="} {
		if !strings.HasPrefix(rest, op) {
			continue
		}
		use := set
		if strings.HasPrefix(op, ":") {
			use = set && value != ""
		}
		if use {
			return value, nil
		}
		return substitute(rest[len(op):], vars)
	}
	return "", fmt.Errorf("%w: ${%s}", errForm, expr)
}

// substitute is the model of scripts/check-kit-render-equivalence.sh:
// ${NAME}, ${NAME:-d}, ${NAME:=d} (the value when set and not empty, else the
// default), ${NAME-d}, ${NAME=d} (the value when set, else the default); a
// default may hold further ${...}; an unset name gives the empty text; "$$"
// gives "$"; "$NAME" without braces is left as it is.
func substitute(text string, vars map[string]string) (string, error) {
	var b strings.Builder
	for i := 0; i < len(text); {
		switch {
		case strings.HasPrefix(text[i:], "$$"):
			b.WriteByte('$')
			i += 2
		case strings.HasPrefix(text[i:], "${"):
			end, err := closing(text, i+2)
			if err != nil {
				return "", err
			}
			v, err := evaluate(text[i+2:end], vars)
			if err != nil {
				return "", err
			}
			b.WriteString(v)
			i = end + 1
		default:
			b.WriteByte(text[i])
			i++
		}
	}
	return b.String(), nil
}

func readVars(path string, into map[string]string) error {
	f, err := os.Open(path) // #nosec G304 -- a values file the caller names
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	for sc.Scan() {
		line := sc.Text()
		if strings.TrimSpace(line) == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok || varName.FindString(k) != k {
			return fmt.Errorf("%s: %q is not KEY=VALUE", path, line)
		}
		into[k] = v
	}
	return sc.Err()
}

type listFlag []string

func (l *listFlag) String() string     { return strings.Join(*l, ",") }
func (l *listFlag) Set(v string) error { *l = append(*l, v); return nil }

func runSubst(args []string, in io.Reader, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("subst", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var files listFlag
	fs.Var(&files, "vars", "a KEY=VALUE file; later files win (repeatable)")
	if fs.Parse(args) != nil || fs.NArg() != 0 || len(files) == 0 {
		sayln(stderr, "usage: image-path subst -vars <file> [-vars <file>] < text")
		return 2
	}
	vars := map[string]string{}
	for _, f := range files {
		if err := readVars(f, vars); err != nil {
			sayln(stderr, err)
			return 2
		}
	}
	text, err := io.ReadAll(in)
	if err != nil {
		sayln(stderr, err)
		return 2
	}
	out, err := substitute(string(text), vars)
	if err != nil {
		sayln(stderr, err)
		return 2
	}
	_, _ = fmt.Fprint(stdout, out)
	return 0
}

func runResolve(args []string, stdout, stderr io.Writer) int {
	if len(args) != 1 {
		sayln(stderr, "usage: image-path resolve <ref>")
		return 2
	}
	var mirrors map[string]mirror
	if err := json.Unmarshal([]byte(os.Getenv("PROBE_MIRRORS")), &mirrors); err != nil {
		sayln(stderr, "PROBE_MIRRORS holds no node registry map")
		return 2
	}
	r := resolve(args[0], mirrors)
	switch r.kind {
	case "ok":
		say(stdout, "OK %s/%s %s\n", r.base, r.repo, r.ref)
	default:
		say(stdout, "%s %s\n", strings.ToUpper(r.kind), r.why)
	}
	return 0
}

func run(ctx context.Context, args []string, in io.Reader, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		sayln(stderr, "usage: image-path probe|origin-has|origin-copy|resolve|subst|stub ...")
		return 2
	}
	switch args[0] {
	case "probe":
		return runProbe(ctx, args[1:], in, stdout, stderr)
	case "origin-has":
		return runOriginHas(ctx, args[1:], in, stdout, stderr)
	case "origin-copy":
		return runOriginCopy(ctx, args[1:], in, stdout, stderr)
	case "resolve":
		return runResolve(args[1:], stdout, stderr)
	case "subst":
		return runSubst(args[1:], in, stdout, stderr)
	case "stub":
		return runStub(args[1:], stderr)
	}
	say(stderr, "unknown command %q\n", args[0])
	return 2
}

func main() {
	ctx, stop := context.Background(), func() {}
	if len(os.Args) > 1 && slices.Contains([]string{"probe", "origin-has", "origin-copy"}, os.Args[1]) {
		// These read registries for minutes: a cancelled run ends its request, its
		// pause or its copy at once and still says what it did not read.
		ctx, stop = signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	}
	rc := run(ctx, os.Args[1:], os.Stdin, os.Stdout, os.Stderr)
	stop()
	os.Exit(rc)
}

// say and sayln write a line of the report; a failed write to the report has
// nowhere else to be reported.
func say(w io.Writer, format string, args ...any) { _, _ = fmt.Fprintf(w, format, args...) }

func sayln(w io.Writer, args ...any) { _, _ = fmt.Fprintln(w, args...) }
