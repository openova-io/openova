package orgstream

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/kubernetes"
	fakek8s "k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/intent"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/sacaller/sacallertest"
)

const cluster = "sovereign-t01.omani.works"

// fakeCache is an intent.ObjectCache whose test sends the events of a kind.
type fakeCache struct {
	mu       sync.Mutex
	watchers map[string]chan intent.CacheEvent
	clusters []string
}

func newFakeCache() *fakeCache { return &fakeCache{watchers: map[string]chan intent.CacheEvent{}} }

func (c *fakeCache) Get(string, string, string, string) *unstructured.Unstructured { return nil }

func (c *fakeCache) Watch(clusterID, kind string) (<-chan intent.CacheEvent, func()) {
	c.mu.Lock()
	defer c.mu.Unlock()
	ch := make(chan intent.CacheEvent, 16)
	c.watchers[kind] = ch
	c.clusters = append(c.clusters, clusterID)
	var once sync.Once
	return ch, func() {
		once.Do(func() {
			c.mu.Lock()
			defer c.mu.Unlock()
			delete(c.watchers, kind)
			close(ch)
		})
	}
}

// send hands an event to the watcher of kind, failing when none watches it.
func (c *fakeCache) send(t *testing.T, kind, typ string, obj *unstructured.Unstructured) {
	t.Helper()
	c.mu.Lock()
	ch, ok := c.watchers[kind]
	c.mu.Unlock()
	if !ok {
		t.Fatalf("nothing watches kind %q", kind)
	}
	ch <- intent.CacheEvent{Type: typ, Object: obj}
}

func (c *fakeCache) watched() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.watchers)
}

func object(apiVersion, kind, namespace, name string) *unstructured.Unstructured {
	o := &unstructured.Unstructured{Object: map[string]any{
		"spec":   map[string]any{"containers": []any{map[string]any{"name": "app", "env": []any{map[string]any{"name": "PASSWORD", "value": "not-for-the-browser"}}}}},
		"status": map[string]any{"phase": "Running"},
	}}
	o.SetAPIVersion(apiVersion)
	o.SetKind(kind)
	o.SetNamespace(namespace)
	o.SetName(name)
	o.SetResourceVersion("42")
	return o
}

// reviewer answers every TokenReview with user and a token made for this
// route, or refuses the token when user is "".
func reviewer(user string) func() (kubernetes.Interface, error) {
	client := sacallertest.Cluster(user, Audience)
	return func() (kubernetes.Interface, error) { return client, nil }
}

// liveBus is a Bus that holds a live subscription without a server.
func liveBus() *Bus {
	b := NewBus()
	b.up(b.generation())
	return b
}

func route(core func() (kubernetes.Interface, error), cache *fakeCache, bus *Bus, env map[string]string) (*Route, http.Handler) {
	deps := func(context.Context) (intent.Deps, error) {
		if cache == nil {
			return intent.Deps{}, intent.ErrOrganizationsNotReady
		}
		return intent.Deps{Cache: cache, ClusterID: cluster}, nil
	}
	rt := New(slog.New(slog.NewTextHandler(io.Discard, nil)), core, deps, bus, func(k string) string { return env[k] })
	r := chi.NewRouter()
	r.Get("/api/v1/internal/organizations/{id}/stream", rt.HandleStream)
	r.Post("/api/v1/internal/organizations/{id}/stream", rt.HandleStream)
	return rt, r
}

// TestStreamTakesItsOwnToken: the stream takes a token made for it and refuses
// one made for another service. An accepted caller that names no Organization
// gets 400, so no stream stays open.
func TestStreamTakesItsOwnToken(t *testing.T) {
	sacallertest.RouteTakesItsOwnToken(t, GatewayServiceAccount, Audience, http.StatusBadRequest, http.StatusBadGateway,
		func(t *testing.T, review clienttesting.ReactionFunc) int {
			client := fakek8s.NewClientset()
			client.PrependReactor("create", "tokenreviews", review)
			_, h := route(func() (kubernetes.Interface, error) { return client, nil }, newFakeCache(), liveBus(), nil)
			req := httptest.NewRequest(http.MethodGet, "/api/v1/internal/organizations/acme/stream", nil)
			req.Header.Set("Authorization", "Bearer projected")
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			return rec.Code
		})
}

func TestRefusals(t *testing.T) {
	cases := []struct {
		name, method, path, bearer string
		core                       func() (kubernetes.Interface, error)
		env                        map[string]string
		noCache, deadBus           bool
		status                     int
		code                       string
	}{
		{name: "no bearer", method: http.MethodGet, path: "/acme/stream?organization=t-1", core: reviewer(GatewayServiceAccount), status: 401, code: "missing-bearer"},
		{name: "a token the review refuses", method: http.MethodGet, path: "/acme/stream?organization=t-1", bearer: "t", core: reviewer(""), status: 502, code: "token-review-failed"},
		{name: "another ServiceAccount", method: http.MethodGet, path: "/acme/stream?organization=t-1", bearer: "t", core: reviewer("system:serviceaccount:org-services:provisioning"), status: 403, code: "unauthorized-sa"},
		{name: "no cluster client", method: http.MethodGet, path: "/acme/stream?organization=t-1", bearer: "t", core: func() (kubernetes.Interface, error) { return nil, errors.New("no client") }, status: 503, code: "no-cluster-client"},
		{name: "POST", method: http.MethodPost, path: "/acme/stream?organization=t-1", bearer: "t", core: reviewer(GatewayServiceAccount), status: 405, code: "method-not-allowed"},
		{name: "a name that is not a DNS label", method: http.MethodGet, path: "/Acme_1/stream?organization=t-1", bearer: "t", core: reviewer(GatewayServiceAccount), status: 400, code: "invalid-organization"},
		{name: "a kind that is not streamed", method: http.MethodGet, path: "/acme/stream?kinds=pod,secret&organization=t-1", bearer: "t", core: reviewer(GatewayServiceAccount), status: 400, code: "invalid-kind"},
		{name: "the cache not started", method: http.MethodGet, path: "/acme/stream?organization=t-1", bearer: "t", core: reviewer(GatewayServiceAccount), noCache: true, status: 503, code: "intent-not-ready"},
		{name: "no organization id", method: http.MethodGet, path: "/acme/stream", bearer: "t", core: reviewer(GatewayServiceAccount), status: 400, code: "invalid-organization-id"},
		{name: "an organization id that is not one", method: http.MethodGet, path: "/acme/stream?organization=t%2F1", bearer: "t", core: reviewer(GatewayServiceAccount), status: 400, code: "invalid-organization-id"},
		{name: "no bus configured", method: http.MethodGet, path: "/acme/stream?organization=t-1", bearer: "t", core: reviewer(GatewayServiceAccount), deadBus: true, status: 503, code: "bus-not-live"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cache := newFakeCache()
			if tc.noCache {
				cache = nil
			}
			bus := liveBus()
			if tc.deadBus {
				bus = NewBus()
				bus.Start(slog.New(slog.NewTextHandler(io.Discard, nil)), "")
			}
			_, h := route(tc.core, cache, bus, tc.env)
			req := httptest.NewRequest(tc.method, "/api/v1/internal/organizations"+tc.path, nil)
			if tc.bearer != "" {
				req.Header.Set("Authorization", "Bearer "+tc.bearer)
			}
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			var body map[string]string
			_ = json.Unmarshal(rec.Body.Bytes(), &body)
			if rec.Code != tc.status || body["error"] != tc.code {
				t.Fatalf("got %d %q, want %d %q (body %s)", rec.Code, body["error"], tc.status, tc.code, rec.Body.String())
			}
			if tc.noCache && body["detail"] != "the informer cache of this Sovereign is not ready" {
				t.Fatalf("the detail %q is not the route's own sentence", body["detail"])
			}
			if cache != nil && cache.watched() != 0 {
				t.Fatalf("a refused request left %d watches", cache.watched())
			}
		})
	}
}

// open connects to the stream and returns a reader of its lines.
func open(t *testing.T, srv *httptest.Server, path string) (*bufio.Reader, func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"/api/v1/internal/organizations"+path, nil)
	req.Header.Set("Authorization", "Bearer t")
	res, err := srv.Client().Do(req)
	if err != nil {
		cancel()
		t.Fatalf("open the stream: %v", err)
	}
	if res.StatusCode != http.StatusOK || res.Header.Get("Content-Type") != "text/event-stream" {
		cancel()
		t.Fatalf("got %d %q, want 200 text/event-stream", res.StatusCode, res.Header.Get("Content-Type"))
	}
	return bufio.NewReader(res.Body), func() { cancel(); _ = res.Body.Close() }
}

// frame reads up to the next blank line and returns its data line.
func frame(t *testing.T, r *bufio.Reader) string {
	t.Helper()
	got := make(chan string, 1)
	go func() {
		line := ""
		for {
			l, err := r.ReadString('\n')
			if err != nil {
				got <- "EOF: " + err.Error()
				return
			}
			if l == "\n" {
				got <- line
				return
			}
			line = strings.TrimSuffix(l, "\n")
		}
	}()
	select {
	case l := <-got:
		return l
	case <-time.After(5 * time.Second):
		t.Fatal("no frame within 5 s")
		return ""
	}
}

func TestStreamCarriesOnlyTheOrganization(t *testing.T) {
	cache, bus := newFakeCache(), liveBus()
	rt, h := route(reviewer("system:serviceaccount:billing:extra"), cache, bus, map[string]string{CallersEnv: " system:serviceaccount:billing:extra ,"})
	rt.ping = time.Hour
	rt.now = func() time.Time { return time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC) }
	srv := httptest.NewServer(h)
	defer srv.Close()
	r, closeStream := open(t, srv, "/acme/stream?kinds=Pod,organization,pod&organization=t-1")

	if got, want := frame(t, r), ": connected cluster="+cluster+" kinds=organization,pod"; got != want {
		t.Fatalf("first frame %q, want %q", got, want)
	}
	if got, want := frame(t, r), `data: {"at":"2026-12-06T10:00:00Z","cluster":"`+cluster+`","kinds":["organization","pod"],"type":"ready"}`; got != want {
		t.Fatalf("ready frame %q, want %q", got, want)
	}
	for _, c := range cache.clusters {
		if c != cluster {
			t.Fatalf("watched cluster %q, want only %q", c, cluster)
		}
	}

	// Another Organization and the objects of its namespace pass nothing;
	// each is sent before the one that passes on the same kind, so the data
	// line read is the first that passed.
	cache.send(t, "organization", "MODIFIED", object("orgs.openova.io/v1", "Organization", "", "acme-two"))
	cache.send(t, "organization", "ADDED", object("orgs.openova.io/v1", "Organization", "", "acme"))
	if got, want := frame(t, r), `data: {"cluster":"`+cluster+`","kind":"organization","type":"ADDED","object":{"apiVersion":"orgs.openova.io/v1","kind":"Organization","metadata":{"name":"acme","resourceVersion":"42"}},"at":"2026-12-06T10:00:00Z"}`; got != want {
		t.Fatalf("organization frame %q, want %q", got, want)
	}
	cache.send(t, "pod", "ADDED", object("v1", "Pod", "other", "web-1"))
	cache.send(t, "pod", "MODIFIED", object("v1", "Pod", "", "acme"))
	cache.send(t, "pod", "DELETED", object("v1", "Pod", "acme", "web-1"))
	if got, want := frame(t, r), `data: {"cluster":"`+cluster+`","kind":"pod","type":"DELETED","object":{"apiVersion":"v1","kind":"Pod","metadata":{"name":"web-1","namespace":"acme","resourceVersion":"42"}},"at":"2026-12-06T10:00:00Z"}`; got != want {
		t.Fatalf("pod frame %q, want %q", got, want)
	}

	closeStream()
	deadline := time.Now().Add(5 * time.Second)
	for cache.watched() != 0 {
		if time.Now().After(deadline) {
			t.Fatalf("%d watches left after the client went away", cache.watched())
		}
		time.Sleep(10 * time.Millisecond)
	}
	until(t, "the closed stream left the bus", func() bool { bus.mu.Lock(); defer bus.mu.Unlock(); return len(bus.streams) == 0 })
}

func TestStreamDefaultsAndPings(t *testing.T) {
	cache := newFakeCache()
	rt, h := route(reviewer(GatewayServiceAccount), cache, liveBus(), nil)
	rt.ping = 20 * time.Millisecond
	rt.now = func() time.Time { return time.Unix(1700000000, 0) }
	srv := httptest.NewServer(h)
	defer srv.Close()
	r, closeStream := open(t, srv, "/acme/stream?organization=t-1")
	defer closeStream()

	if got, want := frame(t, r), ": connected cluster="+cluster+" kinds=application,organization,pod"; got != want {
		t.Fatalf("first frame %q, want %q", got, want)
	}
	frame(t, r)
	if got, want := frame(t, r), ": ping 1700000000"; got != want {
		t.Fatalf("heartbeat %q, want %q", got, want)
	}
}

func TestKindsOf(t *testing.T) {
	cases := []struct {
		param, want, bad string
	}{
		{param: "", want: "application,organization,pod"},
		{param: " , ", want: "application,organization,pod"},
		{param: "HelmRelease, pod,pod", want: "helmrelease,pod"},
		{param: "deployment,statefulset", want: "deployment,statefulset"},
		{param: "pod,secret", bad: "secret"},
		{param: "configmap", bad: "configmap"},
	}
	for _, tc := range cases {
		got, bad := kindsOf(tc.param)
		if bad != tc.bad || (tc.bad == "" && strings.Join(got, ",") != tc.want) {
			t.Fatalf("kindsOf(%q) = %v, %q; want %q, %q", tc.param, got, bad, tc.want, tc.bad)
		}
	}
}
