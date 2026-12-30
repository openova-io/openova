package main

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/valkey-io/valkey-go"
)

// callerRig is the gateway as main mounts it, over the real route table, on a
// real connection that counts as a trusted proxy's, in front of one service
// that keeps the last request it got.
type callerRig struct {
	url    string
	secret []byte
	got    *http.Request
	seen   int
}

func newCallerRig(t *testing.T, rpm, redeemLimit int) *callerRig {
	t.Helper()
	rig := &callerRig{secret: []byte("caller-secret")}
	service := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		rig.got = r
		rig.seen++
	}))
	t.Cleanup(service.Close)
	client, err := valkey.NewClient(valkey.ClientOption{
		InitAddress: []string{countingValkey(t)}, DisableCache: true, ForceSingleClient: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(client.Close)
	trusted := parseTrustedProxies("127.0.0.0/8")
	u := service.URL
	proxy := NewProxyHandler(apiRoutes(upstreams{
		auth: u, catalog: u, tenant: u, provisioning: u, billing: u, domain: u, notification: u,
	}), rig.secret, trusted)
	gateway := httptest.NewServer(newMux(proxy, http.NotFoundHandler(), NewRateLimiter(client, rpm, redeemLimit, 3600, trusted), "*"))
	t.Cleanup(gateway.Close)
	rig.url = gateway.URL
	return rig
}

// ask sends a request that the platform's gateway received from address. claims
// nil means no token. It returns the answer's status.
func (rig *callerRig) ask(t *testing.T, path, address string, claims jwt.MapClaims, header map[string]string) int {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, rig.url+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	for name, value := range header {
		req.Header.Set(name, value)
	}
	req.Header.Set("X-Forwarded-For", address)
	if claims != nil {
		claims["exp"] = time.Now().Add(time.Hour).Unix()
		token, err := jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString(rig.secret)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rig.got = nil
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = res.Body.Close()
	return res.StatusCode
}

// A service reads the identity and the address that the gateway established, or
// none, whatever the caller wrote.
func TestOnlyTheGatewaySaysWhoTheCallerIs(t *testing.T) {
	const address = "203.0.113.7"
	claimed := map[string]string{"X-User-ID": "claimed", "X-User-Role": "claimed", "X-User-Email": "claimed"}
	named := map[string]string{"Connection": "X-User-ID, X-User-Role, X-Forwarded-For"}
	both := map[string]string{"X-User-ID": "claimed", "Connection": "x-user-id, x-user-role, x-forwarded-for"}
	rig := newCallerRig(t, 600, 0)
	for _, c := range []struct {
		name, path string
		claims     jwt.MapClaims
		id, role   string
	}{
		{"public route", "/api/auth/magic-link", nil, "", ""},
		{"public route with a token", "/api/billing/quote", jwt.MapClaims{"sub": "u-1", "role": "member"}, "", ""},
		{"token route", "/api/tenant/orgs", jwt.MapClaims{"sub": "u-1", "role": "member"}, "u-1", "member"},
		{"token without a role", "/api/tenant/orgs", jwt.MapClaims{"sub": "u-1"}, "u-1", ""},
		{"token without a subject", "/api/tenant/orgs", jwt.MapClaims{"role": "member"}, "", "member"},
	} {
		for kind, header := range map[string]map[string]string{"plain": nil, "claimed": claimed, "named": named, "both": both} {
			if status := rig.ask(t, c.path, address, c.claims, header); status != http.StatusOK || rig.got == nil {
				t.Fatalf("%s, %s: answered %d", c.name, kind, status)
			}
			h := rig.got.Header
			if h.Get("X-User-ID") != c.id || h.Get("X-User-Role") != c.role || h.Get("X-User-Email") != "" {
				t.Errorf("%s, %s: the service got id %q, role %q, email %q, want %q, %q and none", c.name, kind,
					h.Get("X-User-ID"), h.Get("X-User-Role"), h.Get("X-User-Email"), c.id, c.role)
			}
			if got := h.Values("X-Forwarded-For"); len(got) != 1 || got[0] != address+", 127.0.0.1" {
				t.Errorf("%s, %s: the service got the chain %q, want the caller %q, then the peer", c.name, kind, got, address)
			}
		}
	}
}

// The rest of a request arrives as it was sent.
func TestTheProxyKeepsTheRequest(t *testing.T) {
	rig := newCallerRig(t, 600, 0)
	rig.ask(t, "/api/billing/quote?a=1&b=2", "203.0.113.7", nil, map[string]string{"Accept-Language": "ar", "Connection": "X-Own", "X-Own": "1"})
	r := rig.got
	if r == nil {
		t.Fatal("the service got nothing")
	}
	if r.RequestURI != "/billing/quote?a=1&b=2" || "http://"+r.Host != rig.url || r.Header.Get("Accept-Language") != "ar" ||
		r.Header.Get("X-Request-ID") == "" || r.Header.Get("X-Own") != "" {
		t.Errorf("the service got %s, host %s, %v", r.RequestURI, r.Host, r.Header)
	}
}

// Each limit counts one caller over every route it holds for, and another
// caller for itself.
func TestTheLimitsHoldOnEveryRoute(t *testing.T) {
	signed := func() jwt.MapClaims { return jwt.MapClaims{"sub": "u-1", "role": "member"} }
	for _, c := range []struct {
		name        string
		rpm, redeem int
		paths       []string
	}{
		{"voucher", 600, 5, []string{"/api/billing/vouchers/redeem-preview", "/api/billing/checkout", "/api/billing/purchase"}},
		{"general", 5, 0, []string{"/api/auth/magic-link", "/api/catalog/apps", "/api/tenant/orgs", "/api/billing/offer", "/api/domain/check"}},
	} {
		// Each path alone, then all in turn.
		sets := [][]string{c.paths}
		for _, p := range c.paths {
			sets = append(sets, []string{p})
		}
		for _, paths := range sets {
			// A new minute would start the general count again.
			if left := 60 - time.Now().Second(); c.redeem == 0 && left < 5 {
				time.Sleep(time.Duration(left) * time.Second)
			}
			rig := newCallerRig(t, c.rpm, c.redeem)
			last := 0
			for i := range 20 {
				last = rig.ask(t, paths[i%len(paths)], "203.0.113.7", signed(), map[string]string{"Connection": "X-Forwarded-For"})
			}
			if rig.seen != 5 || last != http.StatusTooManyRequests {
				t.Errorf("%s limit, %v: %d requests arrived, last answer %d, want 5 and 429", c.name, paths, rig.seen, last)
			}
			if status := rig.ask(t, paths[0], "203.0.113.8", signed(), nil); status != http.StatusOK {
				t.Errorf("%s limit, %v: another caller got %d", c.name, paths, status)
			}
		}
	}
	// The price of a cart and the balance try no code.
	rig := newCallerRig(t, 600, 5)
	for range 20 {
		if status := rig.ask(t, "/api/billing/quote", "203.0.113.7", nil, nil); status != http.StatusOK {
			t.Fatalf("a quote got %d", status)
		}
	}
}
