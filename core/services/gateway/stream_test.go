package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"log"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"github.com/openova-io/openova/core/services/shared/endedsessions"
	"github.com/openova-io/openova/core/services/shared/endedsessions/endedsessionstest"
)

var streamSecret = []byte("stream-test-secret")

func userJWT(t *testing.T, secret []byte, exp time.Time) string {
	t.Helper()
	s, err := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{"sub": "user-1", "role": "member", "exp": exp.Unix()}).SignedString(secret)
	if err != nil {
		t.Fatalf("sign: %v", err)
	}
	return s
}

// fakeTenant answers GET /tenant/orgs/{id} with status and, on 200, the
// record of the Organization, and records the bearer; like the real tenant
// service (core/services/tenant/main.go) it answers 404 to any other path.
type fakeTenant struct {
	mu     sync.Mutex
	status int
	slug   string
	seen   []string
}

func (f *fakeTenant) lookups() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.seen...)
}

func (f *fakeTenant) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	f.seen = append(f.seen, r.Method+" "+r.URL.Path+" "+r.Header.Get("Authorization"))
	status, slug := f.status, f.slug
	f.mu.Unlock()
	id, ok := strings.CutPrefix(r.URL.Path, "/tenant/orgs/")
	if r.Method != http.MethodGet || !ok || id == "" || strings.Contains(id, "/") {
		http.NotFound(w, r)
		return
	}
	if status != http.StatusOK {
		w.WriteHeader(status)
		_, _ = w.Write([]byte(`{"error":"no"}`))
		return
	}
	_ = json.NewEncoder(w).Encode(map[string]string{"id": id, "slug": slug, "name": "Acme"})
}

// fakeCatalyst is catalyst-api's internal stream: it writes the first frame,
// flushes, and writes the second only when release is closed; it records the
// request it was given and whether its client went away. Between the two it
// writes a heartbeat for every value of ping.
type fakeCatalyst struct {
	status  int
	body    string
	release chan struct{}
	ping    chan struct{}
	gone    chan struct{}
	stall   bool
	mu      sync.Mutex
	got     *http.Request
}

func (f *fakeCatalyst) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	f.got = r.Clone(r.Context())
	f.mu.Unlock()
	if f.stall {
		<-r.Context().Done()
		return
	}
	if f.status != http.StatusOK {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(f.status)
		_, _ = w.Write([]byte(f.body))
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.WriteHeader(http.StatusOK)
	_, _ = fmt.Fprint(w, ": connected cluster=c kinds=organization,pod\n\ndata: {\"type\":\"ready\"}\n\n")
	w.(http.Flusher).Flush()
	for release := f.release; r.Context().Err() == nil; {
		select {
		case <-f.ping:
			_, _ = fmt.Fprint(w, ": ping\n\n")
			w.(http.Flusher).Flush()
		case <-release:
			release = nil
			_, _ = fmt.Fprint(w, "data: {\"kind\":\"pod\",\"type\":\"ADDED\"}\n\n")
			w.(http.Flusher).Flush()
		case <-r.Context().Done():
		}
	}
	close(f.gone)
}

func (f *fakeCatalyst) request() *http.Request {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.got
}

type streamRig struct {
	tenant                 *fakeTenant
	catalyst               *fakeCatalyst
	ended                  *endedsessionstest.Memory
	tenantSrv, catalystSrv *httptest.Server
	handler                *StreamHandler
	gateway                *httptest.Server
}

func newStreamRig(t *testing.T, tokenFile string) *streamRig {
	t.Helper()
	rig := &streamRig{
		ended:    endedsessionstest.NewMemory(),
		tenant:   &fakeTenant{status: http.StatusOK, slug: "acme"},
		catalyst: &fakeCatalyst{status: http.StatusOK, release: make(chan struct{}), ping: make(chan struct{}), gone: make(chan struct{})},
	}
	rig.tenantSrv, rig.catalystSrv = httptest.NewServer(rig.tenant), httptest.NewServer(rig.catalyst)
	t.Cleanup(rig.tenantSrv.Close)
	t.Cleanup(rig.catalystSrv.Close)
	if tokenFile == "" {
		tokenFile = filepath.Join(t.TempDir(), "token")
		if err := os.WriteFile(tokenFile, []byte("sa-token\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	rig.handler = NewStreamHandler(streamSecret, endedsessions.New(rig.ended), rig.tenantSrv.URL+"/", rig.catalystSrv.URL, tokenFile)
	rig.gateway = httptest.NewServer(rig.handler)
	t.Cleanup(rig.gateway.Close)
	return rig
}

func readFrame(t *testing.T, r *bufio.Reader) string {
	t.Helper()
	got := make(chan string, 1)
	go func() {
		var lines []string
		for {
			l, err := r.ReadString('\n')
			if err != nil {
				got <- "EOF"
				return
			}
			if l == "\n" {
				got <- strings.Join(lines, "|")
				return
			}
			lines = append(lines, strings.TrimSuffix(l, "\n"))
		}
	}()
	select {
	case s := <-got:
		return s
	case <-time.After(5 * time.Second):
		t.Fatal("no frame within 5 s")
		return ""
	}
}

func TestStreamRelaysTheOrganizationStream(t *testing.T) {
	rig := newStreamRig(t, "")
	tok := userJWT(t, streamSecret, time.Now().Add(time.Hour))
	res, err := http.Get(rig.gateway.URL + "/api/stream/organizations/t-1?kinds=organization,pod&access_token=" + tok)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode != http.StatusOK || res.Header.Get("Content-Type") != "text/event-stream" {
		t.Fatalf("got %d %q, want 200 text/event-stream", res.StatusCode, res.Header.Get("Content-Type"))
	}
	r := bufio.NewReader(res.Body)
	if got, want := readFrame(t, r), ": connected cluster=c kinds=organization,pod"; got != want {
		t.Fatalf("first frame %q, want %q", got, want)
	}
	// The second frame arrives before catalyst-api writes the third: the
	// gateway flushes each frame and does not wait for the end.
	if got, want := readFrame(t, r), `data: {"type":"ready"}`; got != want {
		t.Fatalf("second frame %q, want %q", got, want)
	}
	close(rig.catalyst.release)
	if got, want := readFrame(t, r), `data: {"kind":"pod","type":"ADDED"}`; got != want {
		t.Fatalf("third frame %q, want %q", got, want)
	}

	if got, want := rig.tenant.lookups(), []string{"GET /tenant/orgs/t-1 Bearer " + tok}; strings.Join(got, ";") != strings.Join(want, ";") {
		t.Fatalf("tenant lookups %q, want %q", got, want)
	}
	up := rig.catalyst.request()
	if got, want := up.URL.Path, "/api/v1/internal/organizations/acme/stream"; got != want {
		t.Fatalf("upstream path %q, want %q", got, want)
	}
	if got, want := up.URL.RawQuery, "kinds=organization%2Cpod&organization=t-1"; got != want {
		t.Fatalf("upstream query %q, want %q (the User's token must not travel on)", got, want)
	}
	if got, want := up.Header.Get("Authorization"), "Bearer sa-token"; got != want {
		t.Fatalf("upstream bearer %q, want %q", got, want)
	}

	_ = res.Body.Close()
	select {
	case <-rig.catalyst.gone:
	case <-time.After(5 * time.Second):
		t.Fatal("catalyst-api's stream stayed open after the client left")
	}
}

func TestStreamEndsWhenTheTokenExpires(t *testing.T) {
	rig := newStreamRig(t, "")
	// exp is a whole second, 1 to 2 s ahead, wherever in its second now is.
	exp := time.Unix(time.Now().Unix()+2, 0)
	tok := userJWT(t, streamSecret, exp)
	req, _ := http.NewRequest(http.MethodGet, rig.gateway.URL+"/api/stream/organizations/t-1", nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("got %d, want 200", res.StatusCode)
	}
	if got := rig.catalyst.request().URL.RawQuery; got != "organization=t-1" {
		t.Fatalf("upstream query %q, want the organization id alone when the client names no kind", got)
	}
	r := bufio.NewReader(res.Body)
	readFrame(t, r)
	readFrame(t, r)
	if got := readFrame(t, r); got != "EOF" || time.Now().Before(exp) {
		t.Fatalf("got %q at %v, want the end of the stream at the expiry %v", got, time.Now(), exp)
	}
	select {
	case <-rig.catalyst.gone:
	case <-time.After(5 * time.Second):
		t.Fatal("catalyst-api's stream stayed open after the token expired")
	}
}

func TestStreamRefusals(t *testing.T) {
	valid := func(t *testing.T) string { return userJWT(t, streamSecret, time.Now().Add(time.Hour)) }
	cases := []struct {
		name       string
		method     string
		path       string
		token      func(t *testing.T) string
		tenant     int
		catalyst   int
		catBody    string
		noToken    bool
		prep       func(rig *streamRig)
		status     int
		message    string
		upstreamed bool
	}{
		{name: "no token", method: "GET", path: "t-1", status: 401, message: "invalid or missing token"},
		{name: "a token of another key", method: "GET", path: "t-1", token: func(t *testing.T) string { return userJWT(t, []byte("other"), time.Now().Add(time.Hour)) }, status: 401, message: "invalid or missing token"},
		{name: "an expired token", method: "GET", path: "t-1", token: func(t *testing.T) string { return userJWT(t, streamSecret, time.Now().Add(-time.Minute)) }, status: 401, message: "invalid or missing token"},
		{name: "POST", method: "POST", path: "t-1", token: valid, status: 405, message: "method not allowed"},
		{name: "a path below the id", method: "GET", path: "t-1/x", token: valid, status: 404, message: "no route matched"},
		{name: "no id", method: "GET", path: "", token: valid, status: 404, message: "no route matched"},
		{name: "not a member", method: "GET", path: "t-1", token: valid, tenant: 403, status: 403, message: "not a member of this organization"},
		{name: "no such Organization", method: "GET", path: "t-1", token: valid, tenant: 404, status: 404, message: "organization not found"},
		{name: "the tenant service fails", method: "GET", path: "t-1", token: valid, tenant: 500, status: 502, message: "the organization service is not available"},
		{name: "no ServiceAccount token", method: "GET", path: "t-1", token: valid, noToken: true, status: 503, message: "the state stream is not available"},
		{name: "a kind not streamed", method: "GET", path: "t-1?kinds=secret", token: valid, catalyst: 400, catBody: `{"error":"invalid-kind","detail":"kind \"secret\" is not streamed"}`, status: 400, message: `kind "secret" is not streamed`, upstreamed: true},
		{name: "the cache not started", method: "GET", path: "t-1", token: valid, catalyst: 503, catBody: `{"error":"intent-not-ready"}`, status: 503, message: "the state stream is not ready", upstreamed: true},
		{name: "the gateway refused by catalyst-api", method: "GET", path: "t-1", token: valid, catalyst: 403, catBody: `{"error":"unauthorized-sa"}`, status: 502, message: "the state stream is not available", upstreamed: true},
		{name: "the tenant service refuses the token", method: "GET", path: "t-1", token: valid, tenant: 401, status: 401, message: "invalid or missing token"},
		{name: "a record without a slug", method: "GET", path: "t-1", token: valid, prep: func(rig *streamRig) { rig.tenant.slug = "" }, status: 502, message: "the organization service is not available"},
		{name: "a slug that is not a DNS label", method: "GET", path: "t-1", token: valid, prep: func(rig *streamRig) { rig.tenant.slug = "Acme_1" }, status: 502, message: "the organization service is not available"},
		{name: "the tenant service unreachable", method: "GET", path: "t-1", token: valid, prep: func(rig *streamRig) { rig.tenantSrv.Close() }, status: 502, message: "the organization service is not available"},
		{name: "catalyst-api unreachable", method: "GET", path: "t-1", token: valid, prep: func(rig *streamRig) { rig.catalystSrv.Close() }, status: 502, message: "the state stream is not available"},
		{name: "a 400 without a sentence", method: "GET", path: "t-1", token: valid, catalyst: 400, catBody: `{"error":"invalid-kind"}`, status: 400, message: "the request names a kind that is not streamed", upstreamed: true},
		{name: "no live bus", method: "GET", path: "t-1", token: valid, catalyst: 503, catBody: `{"error":"bus-not-live","detail":"no live bus"}`, status: 503, message: "no live bus", upstreamed: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tokenFile := ""
			if tc.noToken {
				tokenFile = filepath.Join(t.TempDir(), "absent")
			}
			rig := newStreamRig(t, tokenFile)
			if tc.tenant != 0 {
				rig.tenant.status = tc.tenant
			}
			if tc.catalyst != 0 {
				rig.catalyst.status = tc.catalyst
				rig.catalyst.body = tc.catBody
			}
			if tc.prep != nil {
				tc.prep(rig)
			}
			req, _ := http.NewRequest(tc.method, rig.gateway.URL+streamPrefix+tc.path, nil)
			if tc.token != nil {
				req.Header.Set("Authorization", "Bearer "+tc.token(t))
			}
			res, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = res.Body.Close() }()
			var body map[string]string
			_ = json.NewDecoder(res.Body).Decode(&body)
			if res.StatusCode != tc.status || body["error"] != tc.message {
				t.Fatalf("got %d %q, want %d %q", res.StatusCode, body["error"], tc.status, tc.message)
			}
			if got := rig.catalyst.request() != nil; got != tc.upstreamed {
				t.Fatalf("catalyst-api called: %v, want %v", got, tc.upstreamed)
			}
		})
	}
}

// syncBuffer collects the lines the handler logs from the server's
// goroutines.
type syncBuffer struct {
	mu  sync.Mutex
	buf strings.Builder
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// TestStreamNeverLogsTheToken: no line the route logs holds the User's token.
// Each of the seven paths that log is walked with the token in the query, and
// each line must be there, so the test cannot pass on a route that logs nothing.
func TestStreamNeverLogsTheToken(t *testing.T) {
	logs := &syncBuffer{}
	prevLogger, prevOut, prevFlags := slog.Default(), log.Writer(), log.Flags()
	slog.SetDefault(slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() {
		slog.SetDefault(prevLogger)
		log.SetOutput(prevOut)
		log.SetFlags(prevFlags)
	})

	tok := userJWT(t, streamSecret, time.Now().Add(time.Hour))
	get := func(rig *streamRig) *http.Response {
		t.Helper()
		res, err := http.Get(rig.gateway.URL + streamPrefix + "t-1?kinds=pod&access_token=" + tok)
		if err != nil {
			t.Fatal(err)
		}
		return res
	}

	rig := newStreamRig(t, "")
	res := get(rig)
	if res.StatusCode != http.StatusOK {
		t.Fatalf("relay: got %d, want 200", res.StatusCode)
	}
	readFrame(t, bufio.NewReader(res.Body)) // the relay is logged before its first frame
	_ = res.Body.Close()

	rig = newStreamRig(t, "")
	rig.catalyst.status, rig.catalyst.body = http.StatusForbidden, `{"error":"unauthorized-sa"}`
	_ = get(rig).Body.Close()

	rig = newStreamRig(t, "")
	rig.tenant.status = http.StatusInternalServerError
	_ = get(rig).Body.Close()

	rig = newStreamRig(t, filepath.Join(t.TempDir(), "absent"))
	_ = get(rig).Body.Close()

	for _, prep := range []func(*streamRig){
		func(rig *streamRig) { rig.catalystSrv.Close() },
		func(rig *streamRig) { rig.tenantSrv.Close() },
		func(rig *streamRig) { rig.tenant.slug = "" },
	} {
		rig = newStreamRig(t, "")
		prep(rig)
		_ = get(rig).Body.Close()
	}

	got := logs.String()
	for _, line := range []string{"organization stream relayed", "organization stream: catalyst-api refused", "organization stream: tenant service answered", "organization stream: no ServiceAccount token",
		"organization stream: catalyst-api unreachable", "organization stream: tenant service unreachable", "organization stream: no slug in the Organization record"} {
		if !strings.Contains(got, line) {
			t.Fatalf("no line %q was logged; the log:\n%s", line, got)
		}
	}
	signature := tok[strings.LastIndex(tok, ".")+1:]
	if strings.Contains(got, signature) || strings.Contains(got, "access_token") {
		t.Fatalf("the log holds the User's token:\n%s", got)
	}
}

// TestStreamRelayIsBounded: catalyst-api that sends no header within the
// relay's 10-second limit is answered 502, and a token without an expiry
// is relayed until the 15-minute maxRelay, after which the client reconnects.
func TestStreamRelayIsBounded(t *testing.T) {
	rig := newStreamRig(t, "")
	rig.catalyst.stall = true
	tr := rig.handler.relay.Transport.(*http.Transport)
	if tr.ResponseHeaderTimeout != 10*time.Second || rig.handler.maxRelay != 15*time.Minute {
		t.Fatalf("relay: response-header limit %v, longest relay %v; want 10s, 15m0s", tr.ResponseHeaderTimeout, rig.handler.maxRelay)
	}
	tr.ResponseHeaderTimeout = 200 * time.Millisecond
	client := &http.Client{Timeout: 5 * time.Second}
	res, err := client.Get(rig.gateway.URL + streamPrefix + "t-1?access_token=" + userJWT(t, streamSecret, time.Now().Add(time.Hour)))
	if err != nil {
		t.Fatalf("catalyst-api stalled: %v", err)
	}
	_ = res.Body.Close()
	if res.StatusCode != http.StatusBadGateway {
		t.Fatalf("catalyst-api stalled: got %d, want 502", res.StatusCode)
	}

	rig = newStreamRig(t, "")
	rig.handler.maxRelay = time.Second
	tok, _ := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{"sub": "user-1", "role": "member"}).SignedString(streamSecret)
	start := time.Now()
	res, err = http.Get(rig.gateway.URL + streamPrefix + "t-1?access_token=" + tok)
	if err != nil || res.StatusCode != http.StatusOK {
		t.Fatalf("a token without an expiry: %v %v, want 200", err, res)
	}
	defer func() { _ = res.Body.Close() }()
	r := bufio.NewReader(res.Body)
	readFrame(t, r)
	readFrame(t, r)
	if got := readFrame(t, r); got != "EOF" || time.Since(start) < time.Second {
		t.Fatalf("a token without an expiry: got %q after %v, want the end of the stream after 1 s", got, time.Since(start))
	}
}

// TestRouteTable: the gateway's route table serves the stream outside
// middleware.Logger, so a frame arrives while the relay runs, and every
// other path through the proxy.
func TestRouteTable(t *testing.T) {
	rig := newStreamRig(t, "")
	mux := newMux(NewProxyHandler(nil, streamSecret, nil, nil), rig.handler, NewRateLimiter(nil, 1, 1, 1, nil), "*")
	srv := httptest.NewServer(mux)
	defer srv.Close()
	res, err := http.Get(srv.URL + streamPrefix + "t-1?access_token=" + userJWT(t, streamSecret, time.Now().Add(time.Hour)))
	if err != nil || res.StatusCode != http.StatusOK {
		t.Fatalf("the stream route: %v %v, want 200", err, res)
	}
	defer func() { _ = res.Body.Close() }()
	r := bufio.NewReader(res.Body)
	if got := readFrame(t, r) + " / " + readFrame(t, r); got != `: connected cluster=c kinds=organization,pod / data: {"type":"ready"}` {
		t.Fatalf("the stream route relayed %q before catalyst-api ended", got)
	}
	other, err := http.Get(srv.URL + "/api/elsewhere")
	if err != nil {
		t.Fatal(err)
	}
	_ = other.Body.Close()
	if other.StatusCode != http.StatusNotFound {
		t.Fatalf("another path: got %d, want the proxy's 404", other.StatusCode)
	}
}
