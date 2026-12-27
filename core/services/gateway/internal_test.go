package main

import (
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
	} {
		rec := ask(http.MethodGet, target, token)
		if got := take(); rec.Code != http.StatusOK || len(got) != 1 || got[0] != want {
			t.Errorf("GET %s: answered %d and reached %v, want 200 and %s", target, rec.Code, got, want)
		}
	}
}
