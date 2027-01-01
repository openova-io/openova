package main

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
)

// TestRouteTable_OrganizationCallsReachTheTenantService sends every call the
// per-Organization console makes about an Organization
// (core/console/src/lib/organization-calls.json) through the real route table.
// The tenant service receives exactly the method and path of that file, with
// /api stripped; no other service receives anything, and without a token the
// gateway answers 401 itself. The tenant service's own test drives its router
// with the same file, so the three cannot part unseen.
func TestRouteTable_OrganizationCallsReachTheTenantService(t *testing.T) {
	raw, err := os.ReadFile("../../console/src/lib/organization-calls.json")
	if err != nil {
		t.Fatal(err)
	}
	var calls []struct{ Call, Method, Path string }
	if err := json.Unmarshal(raw, &calls); err != nil {
		t.Fatal(err)
	}
	if len(calls) == 0 {
		t.Fatal("organization-calls.json lists no call")
	}

	arrived := make(chan string, 2)
	tenant := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		arrived <- r.Method + " " + r.URL.Path
	}))
	defer tenant.Close()
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("%s %s reached another service than tenant", r.Method, r.URL.Path)
	}))
	defer other.Close()

	secret := []byte("route-table-secret")
	u := upstreams{
		auth: other.URL, catalog: other.URL, tenant: tenant.URL, provisioning: other.URL,
		billing: other.URL, domain: other.URL, notification: other.URL,
	}
	mux := newMux(NewProxyHandler(apiRoutes(u), secret, nil, nil), http.NotFoundHandler(), NewRateLimiter(nil, 1, 1, 1, nil), "*")
	srv := httptest.NewServer(mux)
	defer srv.Close()

	enc := base64.RawURLEncoding
	claims, err := json.Marshal(map[string]any{"sub": "u-owner", "exp": time.Now().Add(time.Hour).Unix()})
	if err != nil {
		t.Fatal(err)
	}
	unsigned := enc.EncodeToString([]byte(`{"alg":"HS256","typ":"JWT"}`)) + "." + enc.EncodeToString(claims)
	mac := hmac.New(sha256.New, secret)
	mac.Write([]byte(unsigned))
	bearer := "Bearer " + unsigned + "." + enc.EncodeToString(mac.Sum(nil))

	for _, c := range calls {
		t.Run(c.Call, func(t *testing.T) {
			ask := func(authorization string) int {
				req, err := http.NewRequest(c.Method, srv.URL+"/api"+c.Path, strings.NewReader("{}"))
				if err != nil {
					t.Fatal(err)
				}
				if authorization != "" {
					req.Header.Set("Authorization", authorization)
				}
				res, err := http.DefaultClient.Do(req)
				if err != nil {
					t.Fatal(err)
				}
				_ = res.Body.Close()
				return res.StatusCode
			}
			if code := ask(""); code != http.StatusUnauthorized {
				t.Errorf("without a token: %d, want 401", code)
			}
			if code := ask(bearer); code != http.StatusOK {
				t.Errorf("signed in: %d, want the tenant service's 200", code)
			}
			select {
			case got := <-arrived:
				if want := c.Method + " " + c.Path; got != want {
					t.Errorf("the tenant service received %q, want %q", got, want)
				}
			default:
				t.Error("nothing reached the tenant service")
			}
			if len(arrived) != 0 {
				t.Errorf("the tenant service also received %q", <-arrived)
			}
		})
	}
}
