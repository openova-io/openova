package hetzner

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"
)

const probeToken = "probe-token-0123456789abcdef0123456789abcdef0123456789abcdef0123"

// TestProbeKeyAnswers: 200 accepted, 401 rejected, any other answer and no
// answer not known.
func TestProbeKeyAnswers(t *testing.T) {
	cases := []struct {
		name     string
		status   int
		accepted bool
		known    bool
	}{
		{"200: accepted", 200, true, true},
		{"401: rejected", 401, false, true},
		{"403: not known", 403, false, false},
		{"429, a rate limit: not known", 429, false, false},
		{"500: not known", 500, false, false},
		{"503: not known", 503, false, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var auth, method string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				auth, method = r.Header.Get("Authorization"), r.Method
				w.WriteHeader(c.status)
			}))
			defer srv.Close()
			orig := probeURL
			probeURL = srv.URL + "/v1/servers?per_page=1"
			defer func() { probeURL = orig }()
			ok, err := New().ProbeKey(context.Background(), providers.ProviderCreds{Raw: map[string]string{"hcloud_token": probeToken}})
			if ok != c.accepted || (err == nil) != c.known {
				t.Fatalf("accepted %v, error %v; want accepted %v, known %v", ok, err, c.accepted, c.known)
			}
			if err != nil && strings.Contains(err.Error(), probeToken) {
				t.Fatalf("the error holds the token: %v", err)
			}
			if method != http.MethodGet || auth != "Bearer "+probeToken {
				t.Fatalf("the probe sent %s with %q", method, auth)
			}
		})
	}
}

// TestProbeKeyNotKnownWithoutAnswer: no answer and no token are not known.
func TestProbeKeyNotKnownWithoutAnswer(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(200) }))
	url := srv.URL
	srv.Close()
	orig := probeURL
	probeURL = url
	defer func() { probeURL = orig }()
	for name, creds := range map[string]map[string]string{"no answer": {"hcloud_token": probeToken}, "no token": {}} {
		ok, err := New().ProbeKey(context.Background(), providers.ProviderCreds{Raw: creds})
		if ok || err == nil {
			t.Errorf("%s: accepted %v, error %v; want not known", name, ok, err)
		}
		if err != nil && strings.Contains(err.Error(), probeToken) {
			t.Errorf("%s: the error holds the token: %v", name, err)
		}
	}
}

// TestNoIdentityManager: the token is made in the cloud's console only.
func TestNoIdentityManager(t *testing.T) {
	cp, err := providers.Get(Name)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := cp.(providers.IdentityManager); ok {
		t.Fatal("the adapter implements IdentityManager")
	}
	if _, ok := cp.(providers.KeyProber); !ok {
		t.Fatal("the adapter does not implement KeyProber")
	}
}
