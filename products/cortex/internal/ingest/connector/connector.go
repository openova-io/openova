// Package connector holds the rules of the connectors that fetch from outside the cluster and
// the Git connector; the web connector (internal/ingest/web) fetches under the same rules. Only
// the fetch Job runs a fetch (cmd/cortex-fetch); the query and index processes use this package
// to check a source's definition and never dial out with it.
//
// The rules, each of which a refusal names:
//
//  1. The address is https, with no user or password in it: a credential is a mounted file.
//  2. The host is a DNS name; an IP literal is refused.
//  3. The host is resolved once, every address it resolves to must be public unicast, and the
//     connection is made to that exact address, which the dialer checks again before it
//     connects. Loopback, link-local (the metadata address), multicast, the private, shared
//     and unique-local ranges, the reserved ranges and the cluster's pod and service ranges are
//     refused.
//  4. A redirect goes to the same host only, and at most three are followed; each is checked by
//     rules 1 and 4 again.
//  5. Git runs through a Go library in the process: no shell, no git program. A ref is a name;
//     one that begins with '-' or holds what Git reads as an expression is refused.
//  6. An item's name comes from its path, never from a query; an address with a query is
//     refused.
//  7. A fetched path is a name, never a place on a filesystem: it is relative and holds no
//     '..', '.' or empty segment. Nothing is read from or written to the local filesystem.
//     Symbolic links are ignored and submodules are not fetched.
//  8. A fetch is bounded: the bytes read from the remote, the items and the bytes of each item.
//  9. The fetch pods are fenced by the chart's network policy: DNS, the outside on 443 and the
//     index process's result port only.
//
// A failed fetch reports a reason built from the refusal or bound that stopped it or from the
// class of the remote's answer, never from the remote's own text, which can echo the request.
package connector

import (
	"context"
	"crypto/tls"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"path"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"
)

// MaxRedirects is the largest number of redirects a fetch follows (rule 4).
const MaxRedirects = 3

// Refusal is an address, a name or an amount a rule refuses. Its text names the rule and never
// holds a credential.
type Refusal struct {
	Rule   string
	Reason string
}

func (r *Refusal) Error() string { return "connector: refused by rule " + r.Rule + ": " + r.Reason }

func refuse(rule, format string, args ...any) error {
	return &Refusal{Rule: rule, Reason: fmt.Sprintf(format, args...)}
}

// hostForm is a DNS name: labels of letters, digits and '-', the last one not all digits, so a
// number the resolver might read as an address (2130706433, 0x7f.1) is refused as well.
var hostForm = regexp.MustCompile(`^([a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\.)*[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

// CheckURL returns the address raw when rules 1, 2 and 6 admit it.
func CheckURL(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil {
		// The parser's text quotes the address, which may hold a user and password.
		return nil, refuse("1", "the address does not parse")
	}
	host := strings.ToLower(u.Hostname())
	last := host[strings.LastIndexByte(host, '.')+1:]
	switch {
	case u.User != nil:
		return nil, refuse("1", "the address holds a user or password; the credential is a mounted file")
	case u.Scheme != "https" || u.Opaque != "":
		return nil, refuse("1", "the scheme is %q; only https is fetched", u.Scheme)
	case host == "":
		return nil, refuse("2", "the address has no host")
	case isIP(host):
		return nil, refuse("2", "the host %s is an IP address; only a DNS name is fetched", host)
	case len(host) > 253 || !hostForm.MatchString(host) || strings.Trim(last, "0123456789") == "" || strings.HasPrefix(last, "0x"):
		return nil, refuse("2", "the host %q is not a DNS name", host)
	case u.RawQuery != "" || u.ForceQuery || u.Fragment != "":
		return nil, refuse("6", "the address has a query or a fragment")
	}
	if p := u.Port(); p != "" {
		if n, err := strconv.Atoi(p); err != nil || n < 1 || n > 65535 {
			return nil, refuse("1", "the port %q is not a port", p)
		}
	}
	return u, nil
}

func isIP(host string) bool {
	_, err := netip.ParseAddr(strings.Trim(host, "[]"))
	return err == nil
}

// Title is the display name of the item at u: the last segment of its path (rule 6).
func Title(u *url.URL) string { return path.Base(u.Path) }

// CheckRef refuses a ref that is not a plain branch or tag name (rule 5).
func CheckRef(ref string) error {
	switch {
	case ref == "" || len(ref) > 200:
		return refuse("5", "a ref has 1 to 200 characters")
	case strings.HasPrefix(ref, "-"):
		return refuse("5", "the ref begins with '-'")
	case strings.Contains(ref, "..") || strings.Contains(ref, "@{") || strings.Contains(ref, "//") || ref == "@":
		return refuse("5", "the ref holds '..', '@{' or '//'")
	case strings.HasPrefix(ref, "/") || strings.HasPrefix(ref, ".") || strings.HasSuffix(ref, "/") ||
		strings.HasSuffix(ref, ".") || strings.HasSuffix(ref, ".lock") || strings.Contains(ref, "/."):
		return refuse("5", "the ref is not a branch or tag name")
	case strings.ContainsAny(ref, " ~^:?*[\\") || strings.IndexFunc(ref, unicode.IsControl) >= 0 || !utf8.ValidString(ref):
		return refuse("5", "the ref holds a character Git reads as an expression")
	}
	return nil
}

// CleanPath refuses a fetched path that is not a relative name (rule 7).
func CleanPath(name string) error {
	if name == "" || len(name) > 1024 || !utf8.ValidString(name) || strings.IndexFunc(name, unicode.IsControl) >= 0 {
		return refuse("7", "a path has 1 to 1024 bytes of text")
	}
	if strings.HasPrefix(name, "/") {
		return refuse("7", "the path %q is absolute", name)
	}
	for _, seg := range strings.Split(name, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return refuse("7", "the path %q holds an empty, '.' or '..' segment", name)
		}
	}
	return nil
}

// CheckPattern refuses a path pattern that is not a relative name, whose segments are path.Match
// patterns or **, with at most two **.
func CheckPattern(p string) error {
	if err := CleanPath(p); err != nil {
		return err
	}
	if strings.Count(p, "**") > 2 {
		return refuse("7", "the pattern %q holds more than two **", p)
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == "**" {
			continue
		}
		if _, err := path.Match(seg, ""); err != nil || strings.Contains(seg, "**") {
			return refuse("7", "the pattern %q is not a path pattern", p)
		}
	}
	return nil
}

// Matches reports whether name matches one of patterns; no pattern matches every name. A
// pattern matches the whole path; ** matches any number of segments.
func Matches(patterns []string, name string) bool {
	if len(patterns) == 0 {
		return true
	}
	n := strings.Split(name, "/")
	for _, p := range patterns {
		if match(strings.Split(p, "/"), n) {
			return true
		}
	}
	return false
}

func match(p, n []string) bool {
	for len(p) > 0 {
		if p[0] == "**" {
			for i := 0; i <= len(n); i++ {
				if match(p[1:], n[i:]) {
					return true
				}
			}
			return false
		}
		if len(n) == 0 {
			return false
		}
		if ok, _ := path.Match(p[0], n[0]); !ok {
			return false
		}
		p, n = p[1:], n[1:]
	}
	return len(n) == 0
}

// IsText reports whether content is UTF-8 text, the one type the index reads.
func IsText(content []byte) bool {
	return http.DetectContentType(content) == "text/plain; charset=utf-8" && utf8.Valid(content)
}

// reserved are the ranges beside those netip classifies that are never a public host.
var reserved = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("100.64.0.0/10"), // shared address space
	netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("192.0.2.0/24"),
	netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("198.51.100.0/24"),
	netip.MustParsePrefix("203.0.113.0/24"),
	netip.MustParsePrefix("240.0.0.0/4"),
	netip.MustParsePrefix("::/96"),           // IPv4-compatible: carries an IPv4 address
	netip.MustParsePrefix("::ffff:0:0:0/96"), // SIIT: carries an IPv4 address
	netip.MustParsePrefix("64:ff9b::/96"),    // NAT64 can reach an IPv4 address behind it
	netip.MustParsePrefix("64:ff9b:1::/48"),
	netip.MustParsePrefix("100::/64"),
	netip.MustParsePrefix("2001::/32"), // Teredo
	netip.MustParsePrefix("2001:db8::/32"),
	netip.MustParsePrefix("2002::/16"), // 6to4
}

// Fence decides which addresses a fetch may connect to (rule 3).
type Fence struct {
	refused []netip.Prefix
	resolve func(ctx context.Context, host string) ([]netip.Addr, error)
	allow   func(netip.Addr) bool // tests only: admits the loopback test server
}

// NewFence returns the fence that refuses, beside the fixed ranges, the cluster's ranges cidrs.
func NewFence(cidrs ...string) (*Fence, error) {
	f := &Fence{resolve: func(ctx context.Context, host string) ([]netip.Addr, error) {
		return net.DefaultResolver.LookupNetIP(ctx, "ip", host)
	}}
	for _, c := range cidrs {
		p, err := netip.ParsePrefix(c)
		if err != nil {
			return nil, fmt.Errorf("connector: the cluster range %q is not a CIDR", c)
		}
		f.refused = append(f.refused, p.Masked())
	}
	return f, nil
}

// WithResolver returns a copy of f that resolves hosts with resolve and admits, before the
// ranges, an address admit admits: the injected dialer of a test that serves a source on its own
// loopback server under a DNS name. The fetch Job never calls it.
func (f *Fence) WithResolver(resolve func(ctx context.Context, host string) ([]netip.Addr, error), admit func(netip.Addr) bool) *Fence {
	return &Fence{refused: f.refused, resolve: resolve, allow: admit}
}

// Check refuses an address that is not a public unicast address or is in a cluster range.
func (f *Fence) Check(a netip.Addr) error {
	a = a.Unmap()
	if f.allow != nil && f.allow(a) {
		return nil
	}
	switch {
	case !a.IsValid() || a.IsUnspecified():
		return refuse("3", "the address %s is unspecified", a)
	case a.IsLoopback():
		return refuse("3", "%s is a loopback address", a)
	case a.IsLinkLocalUnicast() || a.IsLinkLocalMulticast():
		return refuse("3", "%s is a link-local address", a)
	case a.IsMulticast() || a.IsInterfaceLocalMulticast():
		return refuse("3", "%s is a multicast address", a)
	case a.IsPrivate():
		return refuse("3", "%s is a private address", a)
	case !a.IsGlobalUnicast():
		return refuse("3", "%s is not a public unicast address", a)
	}
	for _, p := range reserved {
		if p.Contains(a) {
			return refuse("3", "%s is in the reserved range %s", a, p)
		}
	}
	for _, p := range f.refused {
		if p.Contains(a) {
			return refuse("3", "%s is in the cluster range %s", a, p)
		}
	}
	return nil
}

// dial resolves host once, checks every address it resolves to and connects to one of them; d
// checks the address again just before it connects.
func (f *Fence) dial(ctx context.Context, d *net.Dialer, network, address string) (net.Conn, error) {
	host, p, err := net.SplitHostPort(address)
	if err != nil {
		return nil, refuse("2", "the address %q has no host and port", address)
	}
	if isIP(host) {
		return nil, refuse("2", "the host %s is an IP address; only a DNS name is fetched", host)
	}
	port, err := strconv.ParseUint(p, 10, 16)
	if err != nil {
		return nil, refuse("1", "the port %q is not a port", p)
	}
	addrs, err := f.resolve(ctx, host)
	if err != nil || len(addrs) == 0 {
		return nil, fmt.Errorf("connector: the host %s does not resolve", host)
	}
	for _, a := range addrs {
		if err := f.Check(a); err != nil {
			return nil, err
		}
	}
	var last error
	for _, a := range addrs {
		c, err := d.DialContext(ctx, network, netip.AddrPortFrom(a.Unmap(), uint16(port)).String())
		if err == nil {
			return c, nil
		}
		last = err
	}
	return nil, last
}

// Remote is the HTTP side of one fetch: a client that connects through the fence, follows
// redirects by rules 1 and 4, bounds the bytes it reads and keeps the first refusal or bound
// that stopped it, which a library between it and the caller may not pass on.
type Remote struct {
	Client   *http.Client
	maxBytes int64

	mu     sync.Mutex
	trip   error
	status int
	read   int64
}

// NewRemote returns the client of one fetch through f; tlsConf nil uses the system's roots.
// maxBytes bounds the bytes read from the remote over all of its answers (rule 8).
func NewRemote(f *Fence, tlsConf *tls.Config, maxBytes int64) *Remote {
	r := &Remote{maxBytes: maxBytes}
	d := &net.Dialer{Timeout: 15 * time.Second, Control: func(_, address string, _ syscall.RawConn) error {
		ap, err := netip.ParseAddrPort(address)
		if err != nil {
			return r.note(refuse("3", "the dialled address %q is not an address", address))
		}
		return r.note(f.Check(ap.Addr()))
	}}
	t := &http.Transport{
		Proxy: nil,
		DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
			c, err := f.dial(ctx, d, network, address)
			if _, ok := err.(*Refusal); ok {
				return c, r.note(err)
			}
			return c, err
		},
		TLSClientConfig:        tlsConf,
		TLSHandshakeTimeout:    15 * time.Second,
		ResponseHeaderTimeout:  60 * time.Second,
		MaxResponseHeaderBytes: 64 << 10,
		DisableCompression:     true,
	}
	r.Client = &http.Client{Transport: counter{t, r}, CheckRedirect: r.redirect}
	return r
}

func (r *Remote) note(err error) error {
	if err == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.trip == nil {
		r.trip = err
	}
	return err
}

// Tripped returns the first refusal or bound that stopped the fetch, or nil.
func (r *Remote) Tripped() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.trip
}

// Status returns the last status the remote answered that was not a success, or 0.
func (r *Remote) Status() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.status
}

func (r *Remote) redirect(req *http.Request, via []*http.Request) error {
	switch {
	case len(via) > MaxRedirects:
		return r.note(refuse("4", "more than %d redirects", MaxRedirects))
	case req.URL.User != nil:
		return r.note(refuse("1", "a redirect holds a user or password"))
	case req.URL.Scheme != "https":
		return r.note(refuse("1", "a redirect to the scheme %q", req.URL.Scheme))
	case !strings.EqualFold(req.URL.Host, via[0].URL.Host):
		return r.note(refuse("4", "a redirect from %s to another host %s", via[0].URL.Hostname(), req.URL.Hostname()))
	}
	return nil
}

// counter counts the bytes of every answer against the bound and keeps the last failed status.
type counter struct {
	next http.RoundTripper
	r    *Remote
}

func (c counter) RoundTrip(req *http.Request) (*http.Response, error) {
	res, err := c.next.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	if res.StatusCode >= 400 {
		c.r.mu.Lock()
		c.r.status = res.StatusCode
		c.r.mu.Unlock()
	}
	res.Body = &countedBody{res.Body, c.r}
	return res, nil
}

type countedBody struct {
	body interface {
		Read([]byte) (int, error)
		Close() error
	}
	r *Remote
}

func (b *countedBody) Read(p []byte) (int, error) {
	n, err := b.body.Read(p)
	b.r.mu.Lock()
	left := b.r.maxBytes - b.r.read
	b.r.read += int64(n)
	b.r.mu.Unlock()
	if int64(n) > left {
		// The bytes past the bound are not handed on: a reader that has what it needs from the
		// first bytes cannot pass over the bound, and FetchGit reads the trip after the clone.
		return int(max(left, 0)), b.r.note(refuse("8", "the remote sent more than %d bytes", b.r.maxBytes))
	}
	return n, err
}

func (b *countedBody) Close() error { return b.body.Close() }
