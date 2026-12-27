package main

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

// A path for another service, /api/<service>/internal/..., is not served to a
// caller from outside: for every service of the route table, signed in as an
// administrator or not, the answer is the one of an unknown path and nothing
// reaches the service.
func TestInternalPathsAreNotServed(t *testing.T) {
	var mu sync.Mutex
	var reached []string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		reached = append(reached, r.URL.Path)
		mu.Unlock()
	}))
	defer upstream.Close()
	take := func() []string {
		mu.Lock()
		defer mu.Unlock()
		got := reached
		reached = nil
		return got
	}

	secret := []byte("route-table-secret")
	token, err := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
		"sub": "u-1", "role": "superadmin", "exp": time.Now().Add(time.Hour).Unix(),
	}).SignedString(secret)
	if err != nil {
		t.Fatal(err)
	}
	u := upstreams{
		auth: upstream.URL, catalog: upstream.URL, tenant: upstream.URL, provisioning: upstream.URL,
		billing: upstream.URL, domain: upstream.URL, notification: upstream.URL,
	}
	routes := apiRoutes(u)
	proxy := NewProxyHandler(routes, secret, nil)
	ask := func(method, target, bearer string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, target, nil)
		if bearer != "" {
			req.Header.Set("Authorization", "Bearer "+bearer)
		}
		rec := httptest.NewRecorder()
		proxy.ServeHTTP(rec, req)
		return rec
	}
	unknown := ask(http.MethodGet, "/api/no-such-service/x", token)
	if unknown.Code != http.StatusNotFound {
		t.Fatalf("an unknown path answers %d, want 404", unknown.Code)
	}

	// The services are read from the route table: a service added there is held
	// by this test without a line here.
	services := map[string]bool{}
	for _, route := range routes {
		services[strings.Split(route.PathPrefix, "/")[2]] = true
	}
	for _, name := range []string{"auth", "catalog", "tenant", "organizations", "provisioning", "billing", "domain", "notification"} {
		if !services[name] {
			t.Errorf("the route table has no service %s", name)
		}
	}
	for service := range services {
		for _, tail := range []string{
			"/internal", "/internal/", "/internal/tenants/x/launch",
			"/%69nternal/x", "/internal%2Fx", "//internal/x", "/./internal/x", "/x/../internal/x", "/x/%2e%2e/internal/x",
		} {
			for _, method := range []string{http.MethodGet, http.MethodPost} {
				for _, bearer := range []string{token, ""} {
					target := "/api/" + service + tail
					rec := ask(method, target, bearer)
					if rec.Code != unknown.Code || rec.Body.String() != unknown.Body.String() {
						t.Errorf("%s %s (token: %v): answered %d %s, want the unknown path's %d %s",
							method, target, bearer != "", rec.Code, rec.Body.String(), unknown.Code, unknown.Body.String())
					}
				}
			}
		}
	}
	if got := take(); len(got) != 0 {
		t.Errorf("internal paths reached a service: %v", got)
	}

	// The rule takes nothing else: these pass as before.
	for target, want := range map[string]string{
		"/api/tenant/orgs/x":              "/tenant/orgs/x",
		"/api/tenant/check-slug/internal": "/tenant/check-slug/internal",
		"/api/tenant/internals":           "/tenant/internals",
		"/api/billing/admin/orders":       "/billing/admin/orders",
		// The Organization's own view of its backing services is for outside.
		"/api/organizations/x/backing-services": "/organizations/x/backing-services",
		"/api/provisioning/status/x":            "/provisioning/status/x",
	} {
		rec := ask(http.MethodGet, target, token)
		if got := take(); rec.Code != http.StatusOK || len(got) != 1 || got[0] != want {
			t.Errorf("GET %s: answered %d and reached %v, want 200 and %s", target, rec.Code, got, want)
		}
	}
}

// Another spelling of a path that is not served gets the same answer and
// reaches nothing. The requests go over a real connection, written as they
// stand here, so no client library cleans them first.
func TestAnotherSpellingIsNotServed(t *testing.T) {
	var mu sync.Mutex
	var reached []string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		reached = append(reached, r.RequestURI)
	}))
	defer upstream.Close()
	take := func() []string {
		mu.Lock()
		defer mu.Unlock()
		got := reached
		reached = nil
		return got
	}

	secret := []byte("route-table-secret")
	token, err := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
		"sub": "u-1", "role": "superadmin", "exp": time.Now().Add(time.Hour).Unix(),
	}).SignedString(secret)
	if err != nil {
		t.Fatal(err)
	}
	proxy := NewProxyHandler(apiRoutes(upstreams{
		auth: upstream.URL, catalog: upstream.URL, tenant: upstream.URL, provisioning: upstream.URL,
		billing: upstream.URL, domain: upstream.URL, notification: upstream.URL,
	}), secret, nil)
	gateway := httptest.NewServer(proxy)
	defer gateway.Close()
	// The same routes behind a ServeMux, which is how the gateway mounts them:
	// the mux may answer an unclean path with a redirect of its own.
	mux := http.NewServeMux()
	mux.Handle("/api/", proxy)
	mounted := httptest.NewServer(mux)
	defer mounted.Close()

	ask := func(server *httptest.Server, target string) (int, string) {
		t.Helper()
		conn, err := net.Dial("tcp", server.Listener.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = conn.Close() }()
		if _, err := fmt.Fprintf(conn, "POST %s HTTP/1.1\r\nHost: gateway\r\nAuthorization: Bearer %s\r\nContent-Length: 0\r\nConnection: close\r\n\r\n", target, token); err != nil {
			t.Fatal(err)
		}
		res, err := http.ReadResponse(bufio.NewReader(conn), nil)
		if err != nil {
			t.Fatalf("%.120s: %v", target, err)
		}
		defer func() { _ = res.Body.Close() }()
		body, err := io.ReadAll(res.Body)
		if err != nil {
			t.Fatal(err)
		}
		return res.StatusCode, string(body)
	}
	unknownCode, unknownBody := ask(gateway, "/api/no-such-service/x")
	if unknownCode != http.StatusNotFound {
		t.Fatalf("an unknown path answers %d, want 404", unknownCode)
	}

	for _, target := range []string{
		"/api/provisioning/backing-services?slug=x",
		"/api/provisioning/backing-services/",
		"/api/provisioning/Backing-Services?slug=x",
		"/api/provisioning/status/..%2Fbacking-services?slug=x",
		"/api/tenant/internal/tenants/ID/launch",
		"/api/tenant//internal/tenants/ID/launch",
		"/api//tenant/internal/tenants/ID/launch",
		"/api/tenant/%2Finternal/tenants/ID/launch",
		"/api/tenant/./internal/tenants/ID/launch",
		"/api/tenant/%2e/internal/tenants/ID/launch",
		"/api/tenant/%69nternal/tenants/ID/launch",
		"/api/tenant/internal./tenants/ID/launch",
		"/api/tenant/internal%20/tenants/ID/launch",
		"/api/tenant/internal;x/tenants/ID/launch",
		"/api/tenant/internal%2Ftenants/ID/launch",
		"/%61pi/tenant/internal/tenants/ID/launch",
		"/api/%74enant/internal/tenants/ID/launch",
		"/api/tenant/x%2F..%2Finternal/tenants/ID/launch",
		"/api/organizations/..%2Ftenant/internal/tenants/ID/launch",
		"/api/tenant/internal/tenants/..%2F..%2F..%2FID/launch",
		"/api/tenant/internal/tenants/ID%2F..%2F..%2F..%2F../launch",
		"/api/tenant/internal/tenants/%2E%2E%2F%2E%2E%2FID/launch",
		// encoded twice, and more often than any client does
		"/api/tenant/%2569nternal/tenants/ID/launch",
		"/api/tenant%252Finternal/tenants/ID/launch",
		"/api/tenant/internal%252Ftenants/ID/launch",
		"/api/tenant/x/%252e%252e/internal/tenants/ID/launch",
		"/api/tenant/%2525252525252569nternal/tenants/ID/launch",
		// a backslash
		"/api/tenant\\internal\\tenants/ID/launch",
		"/api/tenant/%5Cinternal/tenants/ID/launch",
		"/api/tenant/x%5C..%5Cinternal/tenants/ID/launch",
		// upper and lower case, of the prefix and of the name
		"/API/tenant/internal/tenants/ID/launch",
		"/api/Tenant/internal/tenants/ID/launch",
		"/api/tenant/Internal/tenants/ID/launch",
		"/api/tenant/INTERNAL/tenants/ID/launch",
		// a dot segment in the service part
		"/api/x/%2e%2e/tenant/internal/tenants/ID/launch",
		"/api/%2e%2e/api/tenant/internal/tenants/ID/launch",
		"/api/%2e/tenant/internal/tenants/ID/launch",
		"/api/tenant%2F%2e%2e%2Ftenant/internal/tenants/ID/launch",
		// a query string and a fragment
		"/api/tenant/internal?x=1",
		"/api/tenant/internal/tenants/ID/launch?next=/api/tenant/orgs/x",
		"/api/tenant/internal#x",
		"/api/tenant/internal/tenants/ID/launch#x",
		"/api/tenant/internal%3Fx/tenants/ID/launch",
		// longer than usual
		"/api/tenant/internal/tenants/" + strings.Repeat("a", 16<<10) + "/launch",
		"/api/tenant/" + strings.Repeat("x/%2e%2e/", 2<<10) + "internal/tenants/ID/launch",
	} {
		if code, body := ask(gateway, target); code != unknownCode || body != unknownBody {
			t.Errorf("POST %.120s: answered %d %s, want the unknown path's %d %s", target, code, body, unknownCode, unknownBody)
		}
		if got := take(); len(got) != 0 {
			t.Errorf("POST %.120s reached a service as %.200v", target, got)
		}
		if code, _ := ask(mounted, target); code < 300 || code == http.StatusBadGateway {
			t.Errorf("POST %.120s behind the mux: answered %d", target, code)
		}
		if got := take(); len(got) != 0 {
			t.Errorf("POST %.120s behind the mux reached a service as %.200v", target, got)
		}
	}
}

// The service gets the path the gateway judged, never the caller's encoding of
// it, and the token check is the one of the route that path stands on.
func TestTheJudgedPathIsForwarded(t *testing.T) {
	var got []string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = append(got, r.RequestURI)
	}))
	defer upstream.Close()
	proxy := NewProxyHandler([]Route{
		{PathPrefix: "/api/a/open/", Upstream: upstream.URL, StripPrefix: "/api", Public: true},
		{PathPrefix: "/api/a/", Upstream: upstream.URL, StripPrefix: "/api"},
	}, []byte("s"), nil)
	for _, c := range []struct {
		target, forwarded string
		code              int
	}{
		{"/api/a/open/x", "/a/open/x", http.StatusOK},
		{"/api/a/open/x/?q=%2F", "/a/open/x/?q=%2F", http.StatusOK},
		{"/api/a/open/x%20y", "/a/open/x%20y", http.StatusOK},
		{"/api/a/open/x%2Fy", "/a/open/x/y", http.StatusOK},
		{"/api/a/open/%2e%2e/open/x", "/a/open/x", http.StatusOK},
		{"/api/a/open/..%2Fclosed", "", http.StatusUnauthorized},
	} {
		got = nil
		rec := httptest.NewRecorder()
		proxy.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, c.target, nil))
		if rec.Code != c.code || strings.Join(got, " ") != c.forwarded {
			t.Errorf("GET %s: answered %d, forwarded %v, want %d and %q", c.target, rec.Code, got, c.code, c.forwarded)
		}
	}
}
