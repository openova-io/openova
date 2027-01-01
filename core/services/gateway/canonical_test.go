package main

import (
	"bufio"
	"bytes"
	"fmt"
	"io"
	"log/slog"
	"math/rand"
	"net"
	"net/http"
	"net/http/httptest"
	"path"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/valkey-io/valkey-go"
)

// serviceRoutes are routes of the services behind the gateway, the internal
// ones first.
var serviceRoutes = []string{
	"GET /tenant/internal/tenants/{id}/subdomain",
	"GET /tenant/internal/tenants/{id}/app-configs",
	"POST /tenant/internal/tenants/{id}/launch",
	"GET /provisioning/backing-services",

	"DELETE /billing/admin/promos/{code}",
	"DELETE /billing/vouchers/revoke/{code}",
	"POST /billing/vouchers/revoke",
	"POST /billing/vouchers/redeem-preview",
	"GET /tenant/check-slug/{slug}",
	"GET /tenant/orgs/{id}",
	"DELETE /tenant/orgs/{id}/members/{userId}",
	"GET /catalog/apps/{slug}",
	"PUT /catalog/admin/apps/{id}",
	"GET /domain/check/{subdomain}/{tld}",
	"GET /provisioning/tenant/{tenantId}",
	"GET /provisioning/console-ready",
	"GET /auth/me",
}

func isInternal(pattern string) bool { return slices.Index(serviceRoutes, pattern) < 4 }

// arrived is one request as a service got it.
type arrived struct {
	pattern string // the route that ran, or none
	path    string // the path that service's router read
	uri     string // the request line's target
	status  int
}

// services answers for every service of the route table with one ServeMux. A
// request is written out and read back, as on a connection.
type services struct {
	mux *http.ServeMux
	got []arrived
}

func (s *services) RoundTrip(r *http.Request) (*http.Response, error) {
	var b bytes.Buffer
	if err := r.Write(&b); err != nil {
		return nil, err
	}
	in, err := http.ReadRequest(bufio.NewReader(&b))
	if err != nil {
		return nil, err
	}
	at := len(s.got)
	s.got = append(s.got, arrived{path: in.URL.Path, uri: in.RequestURI})
	rec := httptest.NewRecorder()
	s.mux.ServeHTTP(rec, in)
	s.got[at].status = rec.Code
	return rec.Result(), nil
}

// front is the gateway as main mounts it, over the real route table, with
// stand-in services.
type front struct {
	handler http.Handler
	token   string
	*services
	judged []string // the path of each request the route table judged
}

func newFront(t *testing.T, rl *RateLimiter) *front {
	t.Helper()
	f := &front{services: &services{mux: http.NewServeMux()}}
	for _, pattern := range serviceRoutes {
		f.mux.HandleFunc(pattern, func(http.ResponseWriter, *http.Request) {
			f.got[len(f.got)-1].pattern = pattern
		})
	}
	secret := []byte("route-table-secret")
	token, err := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
		"sub": "u-1", "role": "superadmin", "exp": time.Now().Add(time.Hour).Unix(),
	}).SignedString(secret)
	if err != nil {
		t.Fatal(err)
	}
	f.token = token
	const u = "http://service:1"
	proxy := NewProxyHandler(apiRoutes(upstreams{
		auth: u, catalog: u, tenant: u, provisioning: u, billing: u, domain: u, notification: u,
	}), secret, nil, nil)
	for _, p := range proxy.proxies {
		p.Transport = f.services
	}
	judge := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.judged = append(f.judged, r.URL.Path)
		proxy.ServeHTTP(w, r)
	})
	if rl == nil {
		rl = NewRateLimiter(nil, 1, 1, 1, nil)
	}
	f.handler = newMux(judge, http.NotFoundHandler(), rl, "*")
	return f
}

// ask sends a request whose target is written as it stands. It is nil for a
// target the HTTP server itself refuses.
func (f *front) ask(method, target string, signed bool) *httptest.ResponseRecorder {
	f.got, f.judged = nil, nil
	head := method + " " + target + " HTTP/1.1\r\nHost: gateway\r\nContent-Length: 0\r\n"
	if signed {
		head += "Authorization: Bearer " + f.token + "\r\n"
	}
	req, err := http.ReadRequest(bufio.NewReader(strings.NewReader(head + "\r\n")))
	if err != nil {
		return nil
	}
	req.RemoteAddr = "192.0.2.7:1"
	rec := httptest.NewRecorder()
	f.handler.ServeHTTP(rec, req)
	return rec
}

// check is the invariant: a service's router acts on the path that was judged,
// letter for letter, and no internal route runs. It returns what is wrong.
func (f *front) check() string {
	if len(f.got) == 0 {
		return ""
	}
	if len(f.got) != 1 || len(f.judged) != 1 {
		return fmt.Sprintf("judged %q, forwarded %+v", f.judged, f.got)
	}
	got, judged := f.got[0], strings.TrimPrefix(f.judged[0], "/api")
	clean := path.Clean(judged)
	if clean != "/" && strings.HasSuffix(judged, "/") {
		clean += "/"
	}
	uri, _, _ := strings.Cut(strings.ToLower(got.uri), "?")
	switch {
	case got.pattern != "" && isInternal(got.pattern):
		return fmt.Sprintf("ran %s", got.pattern)
	case got.path != judged:
		return fmt.Sprintf("judged %q, the service read %q", judged, got.path)
	case got.path != clean || strings.Contains(uri, "%2f") || got.status == http.StatusMovedPermanently:
		return fmt.Sprintf("the service got %q, which has another reading", got.uri)
	}
	return ""
}

// spelling writes a path in one of the many ways a client could: every
// character class encoded or not, upper and lower case, dot segments, doubled
// and trailing slashes, separators that are none, with or without the prefix.
// Some come out plain, some odd in every part. The method is mostly the route's.
func spelling(rng *rand.Rand) (method, target string) {
	pick := func(of ...string) string { return of[rng.Intn(len(of))] }
	oddness := rng.Intn(8)
	plain := func() bool { return rng.Intn(10) >= oddness }
	separator := func() string {
		if plain() {
			return "/"
		}
		return pick("//", "/./", "/x/../", "/%2e/", "/%2e%2e/", "/x/%2E%2E/", "%2F", "%2f", "%2F.%2F", "/x%2F..%2F", "%2F%2e%2e%2F",
			"\\", "%5C", "/%2E%2E%5C", "a%5Cb/../", "a%5Cb/%2e%2e/", "a%5Cb%2F..%2F", "a%252Fb%2F..%2F", "/..;/", "/..;%2F..%2F", ";a/", "/.;x/", "%3B/",
			"%23/", "%3F/", "%00", "%00/", "%09/", "/%20", "%20/", "./", "%252F", "%c0%af", "%EF%BC%8F")
	}
	written := func(word string) string {
		if plain() {
			return word
		}
		var b strings.Builder
		for i := range len(word) {
			c := word[i : i+1]
			switch rng.Intn(8) {
			case 0:
				fmt.Fprintf(&b, "%%%02x", c)
			case 1:
				fmt.Fprintf(&b, "%%%02X", c)
			case 2:
				b.WriteString(strings.ToUpper(c))
			case 3:
				fmt.Fprintf(&b, "%%25%02x", c)
			default:
				b.WriteString(c)
			}
		}
		return b.String()
	}
	method = pick(http.MethodGet, http.MethodPost, http.MethodDelete, http.MethodConnect)
	var segments []string
	if rng.Intn(4) > 0 {
		own, route, _ := strings.Cut(pick(serviceRoutes...), " ")
		if rng.Intn(4) > 0 {
			method = own
		}
		segments = strings.Split(strings.TrimPrefix(route, "/"), "/")
		for i, s := range segments {
			if strings.HasPrefix(s, "{") {
				segments[i] = "ID"
			}
			if segments[i] == "ID" && !plain() {
				segments[i] = pick("a.b", "internal", "50% off", "..", "a+b@c", "..%2F..%2F..%2FID")
			}
		}
	} else {
		segments = []string{pick("tenant", "organizations", "provisioning", "catalog"), pick("internal", "backing-services", "orgs", "..", "x"),
			pick("tenants", "..", "internal"), pick("ID", "..", ""), pick("launch", "..", "tenant%2Finternal%2Ftenants%2FID%2Flaunch")}
	}
	target = "/"
	if !plain() {
		target = pick("//", "http://h/", "http://h//", "/x/../", "/%2e%2e/", "/%2F", "/x%2F..%2F")
	}
	if rng.Intn(12) > 0 {
		target += written("api") + separator()
	}
	for i, s := range segments {
		if i > 0 {
			target += separator()
		}
		if strings.Contains(s, "%2F") {
			target += s
		} else {
			target += written(strings.ReplaceAll(s, "% ", "%25%20"))
		}
	}
	if plain() {
		return method, target
	}
	return method, target + pick("/", "//", "/.", "/..", "?a=%2F..%2F", "#x", ";x", "%2F")
}

func TestEveryServiceReadsTheJudgedPath(t *testing.T) {
	const requests = 12000
	seed := time.Now().UnixNano()
	for _, seed := range []int64{1, seed} {
		f := newFront(t, nil)
		rng := rand.New(rand.NewSource(seed)) //nolint:gosec // G404: a walk that its seed repeats
		ran := map[string]int{}
		refused := 0
		for range requests / 2 {
			method, first := spelling(rng)
			if method == http.MethodConnect && !strings.HasPrefix(first, "/") {
				method = http.MethodGet
			}
			// A client follows a redirect, so the walk does too.
			target := first
			for range 5 {
				rec := f.ask(method, target, true)
				if rec == nil {
					break
				}
				if wrong := f.check(); wrong != "" {
					t.Fatalf("seed %d: %s %q (from %q): %s", seed, method, target, first, wrong)
				}
				for _, got := range f.got {
					ran[got.pattern]++
				}
				if len(f.got) == 0 {
					refused++
				}
				if target = rec.Header().Get("Location"); target == "" {
					break
				}
			}
		}
		// The walk says something only while it reaches the services too.
		reached := 0
		for pattern, n := range ran {
			if pattern != "" {
				reached += n
			}
		}
		if reached < 200 || len(ran) < 8 || refused < 1000 {
			t.Errorf("seed %d: %d requests ran a route (%v) and %d were refused: the walk is too narrow", seed, reached, ran, refused)
		}
	}
}

func TestPathsWithoutOneReading(t *testing.T) {
	f := newFront(t, nil)
	unknown := f.ask(http.MethodPost, "/api/no-such-service/x", true)
	if unknown.Code != http.StatusNotFound {
		t.Fatalf("an unknown path answers %d, want 404", unknown.Code)
	}
	for _, target := range []string{
		"/api/a%5Cb/%2e%2e/tenant/internal/tenants/ID/launch",
		"/api/a%5Cb%2F..%2Ftenant/internal/tenants/ID/launch",
		"/api/a%252Fb%2F..%2Ftenant/internal/tenants/ID/launch",
		"/api/x/..;%2F..%2F..%2Ftenant/internal/tenants/ID/launch",
		"/api/a%5Cb%2F..%2Ftenant/internal/tenants/ID/app-configs",
		"/api/a%5Cb%2F..%2Fprovisioning/backing-services?slug=x",
		"/api/tenant/orgs/a%2Fb",
		"/api/tenant/orgs/a%5Cb",
		"/api/tenant/orgs/a%00",
		"/api/tenant/orgs/a%0D%0Ab",
		"/api/tenant/orgs/a%7F",
		"/api/tenant/orgs/a%FF",
		"/api/tenant/orgs/%2e",
		"/api/tenant/orgs/x/%2e%2e",
		"/api/tenant/orgs/%2541",
		"/api/tenant/orgs/...",
	} {
		for _, method := range []string{http.MethodGet, http.MethodPost} {
			for _, signed := range []bool{true, false} {
				rec := f.ask(method, target, signed)
				if rec.Code != unknown.Code || rec.Body.String() != unknown.Body.String() || len(f.got) != 0 {
					t.Errorf("%s %s (signed in: %v): answered %d %s, reached %+v, want the unknown path's answer", method, target, signed, rec.Code, rec.Body, f.got)
				}
			}
		}
	}
}

// The paths our own clients build arrive as before, with their query.
func TestOrdinaryPathsArriveUnchanged(t *testing.T) {
	f := newFront(t, nil)
	for _, c := range []struct{ method, target, path, query, pattern string }{
		{"GET", "/api/auth/me", "/auth/me", "", "GET /auth/me"},
		{"GET", "/api/tenant/check-slug/internal", "/tenant/check-slug/internal", "", "GET /tenant/check-slug/{slug}"},
		{"GET", "/api/tenant/orgs/0B1c-Id?x=%2F..%2Finternal&y=a", "/tenant/orgs/0B1c-Id", "x=%2F..%2Finternal&y=a", "GET /tenant/orgs/{id}"},
		{"DELETE", "/api/tenant/orgs/ID/members/Jane.Doe%2Btag%40example.org", "/tenant/orgs/ID/members/Jane.Doe+tag@example.org", "", "DELETE /tenant/orgs/{id}/members/{userId}"},
		{"DELETE", "/api/billing/vouchers/revoke/50%25%20OFF%3FA%23B%3BC+D%26E", "/billing/vouchers/revoke/50% OFF?A#B;C+D&E", "", "DELETE /billing/vouchers/revoke/{code}"},
		{"GET", "/api/catalog/apps/Caf%C3%A9", "/catalog/apps/Café", "", "GET /catalog/apps/{slug}"},
		{"GET", "/api/domain/check/www.example/co.uk", "/domain/check/www.example/co.uk", "", "GET /domain/check/{subdomain}/{tld}"},
		{"GET", "/api/auth/me/", "/auth/me/", "", ""},
		{"GET", "/api//auth/./me", "/auth/me", "", "GET /auth/me"},
	} {
		rec := f.ask(c.method, c.target, true)
		if wrong := f.check(); wrong != "" || len(f.got) != 1 {
			t.Errorf("%s %s: answered %d, reached %+v: %s", c.method, c.target, rec.Code, f.got, wrong)
			continue
		}
		_, query, _ := strings.Cut(f.got[0].uri, "?")
		if got := f.got[0]; got.path != c.path || got.pattern != c.pattern || query != c.query {
			t.Errorf("%s %s: the service got %+v, want path %q, query %q, route %q", c.method, c.target, got, c.path, c.query, c.pattern)
		}
	}
}

// Each middleware reads the canonical path.

// The rate limiter: the voucher limit counts a spelling of the path like the
// path itself.
func TestTheRedeemLimitReadsTheCanonicalPath(t *testing.T) {
	for _, target := range []string{
		"/api/billing/vouchers/redeem-preview",
		"/api/billing//vouchers/redeem-preview",
		"/api/billing/x/../vouchers/redeem-preview",
		"/api/billing/%76ouchers/redeem-preview",
		"/api/billing/%2Fvouchers/redeem-preview",
		"/api/billing/x%2F..%2Fvouchers/redeem-preview",
		"/api/billing%2F%2Fvouchers/redeem-preview",
		"/api/x%2F..%2Fbilling/vouchers/redeem-preview",
	} {
		client, err := valkey.NewClient(valkey.ClientOption{
			InitAddress: []string{countingValkey(t)}, DisableCache: true, ForceSingleClient: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		f := newFront(t, NewRateLimiter(client, 600, 5, 3600, nil))
		ran, last := 0, 0
		for range 20 {
			last = f.ask(http.MethodPost, target, false).Code
			ran += len(f.got)
		}
		client.Close()
		refused := strings.Contains(strings.ToLower(target), "%2f")
		switch {
		case refused && (ran != 0 || last != http.StatusNotFound):
			t.Errorf("%s: reached billing %d times, last answer %d, want none and 404", target, ran, last)
		case !refused && (ran != 5 || last != http.StatusTooManyRequests):
			t.Errorf("%s: reached billing %d times, last answer %d, want 5 and 429", target, ran, last)
		}
	}
}

// The token check: a spelling stands on the same route, so it asks for the same
// token.
func TestTheTokenCheckReadsTheCanonicalPath(t *testing.T) {
	f := newFront(t, nil)
	for _, target := range []string{
		"/api/tenant/orgs/x", "/api/tenant//orgs/x", "/api/tenant/check-slug/../orgs/x", "/api/tenant/%6Frgs/x",
	} {
		if rec := f.ask(http.MethodGet, target, false); rec.Code != http.StatusUnauthorized || len(f.got) != 0 {
			t.Errorf("GET %s without a token: answered %d, reached %+v, want 401 and nothing", target, rec.Code, f.got)
		}
	}
}

// The state stream and the health answer are chosen by the same path.
func TestTheStreamReadsTheCanonicalPath(t *testing.T) {
	var got []string
	stream := http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { got = append(got, r.URL.Path) })
	h := newMux(http.NotFoundHandler(), stream, NewRateLimiter(nil, 1, 1, 1, nil), "*")
	for target, want := range map[string]string{
		streamPrefix + "acme":              streamPrefix + "acme",
		"/api//stream/organizations/acme":  streamPrefix + "acme",
		"/api/%73tream/organizations/acme": streamPrefix + "acme",
		streamPrefix + "x%2F..%2Facme":     "",
	} {
		got = nil
		h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, target, nil))
		if strings.Join(got, " ") != want {
			t.Errorf("GET %s: the stream read %q, want %q", target, got, want)
		}
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if rec.Code != http.StatusOK {
		t.Errorf("GET /healthz: answered %d", rec.Code)
	}
}

// The log names the path that was judged.
func TestTheLogReadsTheCanonicalPath(t *testing.T) {
	var log bytes.Buffer
	before := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&log, nil)))
	defer slog.SetDefault(before)
	f := newFront(t, nil)
	f.ask(http.MethodGet, "/api/x/..//%61uth/me", true)
	if !strings.Contains(log.String(), "path=/api/auth/me ") {
		t.Errorf("the log says %q", log.String())
	}
}

// countingValkey is a server that knows only what the rate limiter needs: it
// counts per key what countScript counts and says OK to the rest. It returns
// its address.
func countingValkey(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	var mu sync.Mutex
	counts := map[string]int{}
	answer := func(args []string) string {
		switch strings.ToUpper(args[0]) {
		case "HELLO":
			return "%3\r\n+server\r\n+valkey\r\n+version\r\n+7.2.0\r\n+proto\r\n:3\r\n"
		case "CLUSTER":
			return "-ERR This instance has cluster support disabled\r\n"
		case "EVAL":
			// EVAL script 1 key life
			if len(args) != 5 || args[1] != countScript || args[2] != "1" {
				return "-ERR unknown script\r\n"
			}
			mu.Lock()
			defer mu.Unlock()
			counts[args[3]]++
			return fmt.Sprintf(":%d\r\n", counts[args[3]])
		}
		return "+OK\r\n"
	}
	serve := func(conn net.Conn) {
		defer func() { _ = conn.Close() }()
		in := bufio.NewReader(conn)
		number := func() (int, error) {
			line, err := in.ReadString('\n')
			if err != nil {
				return 0, err
			}
			return strconv.Atoi(strings.TrimSpace(line[1:]))
		}
		for {
			n, err := number()
			if err != nil || n < 1 {
				return
			}
			args := make([]string, n)
			for i := range args {
				size, err := number()
				if err != nil {
					return
				}
				arg := make([]byte, size+2)
				if _, err := io.ReadFull(in, arg); err != nil {
					return
				}
				args[i] = string(arg[:size])
			}
			if _, err := io.WriteString(conn, answer(args)); err != nil {
				return
			}
		}
	}
	go func() {
		for {
			conn, err := l.Accept()
			if err != nil {
				return
			}
			go serve(conn)
		}
	}()
	return l.Addr().String()
}
