package migration

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

const machinesTarget = "/api/v1/migration/source-providers/dc1/machines"

// controller is a vm-migration controller double that records each request.
type controller struct {
	mu       sync.Mutex
	paths    []string
	queries  []string
	bearers  []string
	code     int
	body     string
	block    chan struct{}
	srv      *httptest.Server
	identity string
}

// newController starts the double and writes the identity file the route
// reads, with the space a mounted token may carry.
func newController(t *testing.T) *controller {
	t.Helper()
	c := &controller{code: http.StatusOK, body: `{"items":[{"id":"vm-4711","name":"web-1"}]}`}
	c.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c.mu.Lock()
		c.paths = append(c.paths, r.URL.EscapedPath())
		c.queries = append(c.queries, r.URL.RawQuery)
		c.bearers = append(c.bearers, r.Header.Get("Authorization"))
		code, body, block := c.code, c.body, c.block
		c.mu.Unlock()
		if block != nil {
			select {
			case <-block:
			case <-r.Context().Done():
			}
			return
		}
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(code)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(c.srv.Close)
	c.identity = filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(c.identity, []byte("  id-value\n"), 0o600); err != nil {
		t.Fatalf("write the identity file: %v", err)
	}
	return c
}

// calls is the number of requests the double received.
func (c *controller) calls() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.paths)
}

// machinesEnv is an env whose route reaches the double.
func machinesEnv(t *testing.T) (*env, *controller) {
	t.Helper()
	e := newEnv(t)
	c := newController(t)
	e.rt.Machines = Machines{BaseURL: c.srv.URL + "/", IdentityFile: c.identity, Client: c.srv.Client()}
	return e, c
}

func TestSourceMachinesPassesTheControllersAnswer(t *testing.T) {
	e, c := machinesEnv(t)
	a := e.call(t, adminSession, http.MethodGet, machinesTarget, nil)
	want(t, a, http.StatusOK, "")
	if a.raw != c.body {
		t.Fatalf("body %s, want the controller's %s", a.raw, c.body)
	}
	if ct := a.header.Get("Content-Type"); ct != "application/json; charset=utf-8" {
		t.Fatalf("Content-Type %q, want the controller's", ct)
	}
	a = e.call(t, ownerSession, http.MethodGet, machinesTarget+"?name=web&limit=7", nil)
	want(t, a, http.StatusOK, "")
	c.mu.Lock()
	paths, queries, bearers := c.paths, c.queries, c.bearers
	c.mu.Unlock()
	for _, p := range paths {
		if p != "/internal/v1/providers/dc1/machines" {
			t.Fatalf("the controller was asked %s", p)
		}
	}
	if queries[0] != "limit=50" || queries[1] != "limit=7&name=web" {
		t.Fatalf("the controller was asked the queries %q, want the default limit 50 then the query given", queries)
	}
	for _, b := range bearers {
		if b != "Bearer id-value" {
			t.Fatalf("the controller was sent Authorization %q, want the identity file's value without its space", b)
		}
	}

	c.mu.Lock()
	c.code, c.body = http.StatusNotFound, `{"error":"provider-not-found"}`
	c.mu.Unlock()
	want(t, e.call(t, adminSession, http.MethodGet, machinesTarget, nil), http.StatusNotFound, "provider-not-found")
}

func TestSourceMachinesRefusesABadQuery(t *testing.T) {
	e, c := machinesEnv(t)
	for _, q := range []string{"?limit=0", "?limit=501", "?limit=x", "?name=" + strings.Repeat("a", maxQueryName+1)} {
		want(t, e.call(t, adminSession, http.MethodGet, machinesTarget+q, nil), http.StatusBadRequest, "bad-request")
	}
	want(t, e.call(t, adminSession, http.MethodGet, "/api/v1/migration/source-providers/DC_1/machines", nil), http.StatusUnprocessableEntity, "invalid-name")
	want(t, e.call(t, adminSession, http.MethodGet, machinesTarget+"?limit=500&name="+strings.Repeat("a", maxQueryName), nil), http.StatusOK, "")
	if n := c.calls(); n != 1 {
		t.Fatalf("the controller was asked %d times, want once", n)
	}
}

func TestSourceMachinesNeedTheController(t *testing.T) {
	e, c := machinesEnv(t)
	blank := filepath.Join(t.TempDir(), "blank")
	if err := os.WriteFile(blank, []byte(" \n"), 0o600); err != nil {
		t.Fatalf("write the blank identity file: %v", err)
	}
	for _, m := range []Machines{
		{IdentityFile: c.identity},
		{BaseURL: c.srv.URL},
		{BaseURL: c.srv.URL, IdentityFile: filepath.Join(t.TempDir(), "missing")},
		{BaseURL: c.srv.URL, IdentityFile: blank},
	} {
		e.rt.Machines = m
		want(t, e.call(t, adminSession, http.MethodGet, machinesTarget, nil), http.StatusServiceUnavailable, "machines-not-configured")
	}
	if n := c.calls(); n != 0 {
		t.Fatalf("the controller was asked %d times without a configuration", n)
	}

	c.mu.Lock()
	c.block = make(chan struct{})
	c.mu.Unlock()
	t.Cleanup(func() { close(c.block) })
	e.rt.Machines = Machines{BaseURL: c.srv.URL, IdentityFile: c.identity, Client: &http.Client{Timeout: 50 * time.Millisecond}}
	want(t, e.call(t, adminSession, http.MethodGet, machinesTarget, nil), http.StatusGatewayTimeout, "source-timeout")

	closed := httptest.NewServer(http.NotFoundHandler())
	closed.Close()
	e.rt.Machines = Machines{BaseURL: closed.URL, IdentityFile: c.identity}
	want(t, e.call(t, adminSession, http.MethodGet, machinesTarget, nil), http.StatusServiceUnavailable, "source-unreachable")
}
