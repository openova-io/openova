package pdm

// set_ns_test.go — SOV-330: the request the parent sends to the pool-domain
// manager to set a pool domain's name servers at its registrar.

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestSetNameServersPostsTheDomainTheTokenAndTheNameServers(t *testing.T) {
	t.Setenv("CATALYST_PDM_BASIC_AUTH_USER", "")
	var method, path, body string
	status := http.StatusOK
	var delay time.Duration
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		method, path, body = r.Method, r.URL.Path, string(raw)
		time.Sleep(delay)
		w.WriteHeader(status)
		_, _ = w.Write([]byte(`{"error":"invalid-token"}`))
	}))
	defer srv.Close()
	c := New(srv.URL)
	if err := c.SetNameServers(context.Background(), "dynadot", "omani.homes", "key:secret", []string{"ns1.t1.omani.works"}, ""); err != nil {
		t.Fatalf("SetNameServers: %v", err)
	}
	if method != http.MethodPost || path != "/api/v1/registrar/dynadot/set-ns" {
		t.Errorf("request %s %s, want POST /api/v1/registrar/dynadot/set-ns", method, path)
	}
	if want := `{"domain":"omani.homes","nameservers":["ns1.t1.omani.works"],"token":"key:secret"}`; body != want {
		t.Errorf("body %s, want %s", body, want)
	}
	// With the address of the name server the host is registered there first (issue #900).
	if err := c.SetNameServers(context.Background(), "dynadot", "omani.homes", "key:secret", []string{"ns1.t1.omani.works"}, "203.0.113.1"); err != nil {
		t.Fatalf("SetNameServers with glue: %v", err)
	}
	if want := `{"domain":"omani.homes","glueIP":"203.0.113.1","nameservers":["ns1.t1.omani.works"],"token":"key:secret"}`; body != want {
		t.Errorf("body %s, want %s", body, want)
	}
	status = http.StatusUnprocessableEntity
	err := c.SetNameServers(context.Background(), "dynadot", "omani.homes", "key:secret", []string{"ns1.t1.omani.works"}, "")
	if err == nil || !strings.Contains(err.Error(), "status 422") {
		t.Fatalf("a 422 answer: %v, want an error naming the status", err)
	}
	// The registrar registers each host first: a set-ns waits longer than the client's own timeout (set short here).
	status, delay, c.HTTP.Timeout = http.StatusOK, 200*time.Millisecond, 50*time.Millisecond
	if err := c.SetNameServers(context.Background(), "dynadot", "omani.homes", "key:secret", []string{"ns1.t1.omani.works"}, ""); err != nil {
		t.Fatalf("a set-ns slower than the client's timeout: %v", err)
	}
}
