package aws

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"
)

// TestProbeKeyAnswers: 200 is a live key, InvalidClientTokenId alone is a dead
// one, and every other answer, or none, leaves the state of the key not known
// with no value of the key in the error.
func TestProbeKeyAnswers(t *testing.T) {
	fault := func(code string) string {
		return `<ErrorResponse xmlns="https://sts.amazonaws.com/doc/2011-06-15/"><Error><Type>Sender</Type><Code>` + code +
			`</Code><Message>recorded fixture-access</Message></Error><RequestId>r</RequestId></ErrorResponse>`
	}
	for _, tc := range []struct {
		name     string
		status   int
		body     string
		accepted bool
		known    bool
	}{
		{"live", http.StatusOK, "<GetCallerIdentityResponse/>", true, true},
		{"deleted or inactive", http.StatusForbidden, fault("InvalidClientTokenId"), false, true},
		{"a wrong clock or secret", http.StatusForbidden, fault("SignatureDoesNotMatch"), false, false},
		{"403 that is no answer of the service", http.StatusForbidden, "<html>InvalidClientTokenId", false, false},
		{"throttled", http.StatusBadRequest, fault("Throttling"), false, false},
		{"5xx", http.StatusServiceUnavailable, fault("InvalidClientTokenId"), false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Query().Get("Action") != "GetCallerIdentity" || r.Header.Get("Authorization") == "" {
					t.Errorf("the probe sent %s %s", r.Method, r.URL)
				}
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()
			p := New()
			p.client = srv.Client()
			p.sts = func() string { return srv.URL }
			p.now = func() time.Time { return time.Date(2025, 12, 1, 8, 0, 0, 0, time.UTC) }
			accepted, err := p.ProbeKey(context.Background(), fixtureCreds())
			if accepted != tc.accepted || (err == nil) != tc.known {
				t.Fatalf("accepted %v, err %v", accepted, err)
			}
			if err != nil && strings.Contains(err.Error(), "fixture-access") {
				t.Fatalf("the error holds the key: %v", err)
			}
		})
	}

	p := New()
	p.sts = func() string { return "http://127.0.0.1:0" }
	if accepted, err := p.ProbeKey(context.Background(), fixtureCreds()); accepted || err == nil {
		t.Fatalf("no answer: accepted %v, err %v", accepted, err)
	}
	if accepted, err := p.ProbeKey(context.Background(), providers.ProviderCreds{}); accepted || err == nil {
		t.Fatalf("no key: accepted %v, err %v", accepted, err)
	}
	cp, err := providers.Get(Name)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := cp.(providers.KeyProber); !ok {
		t.Fatal("the registered adapter does not implement KeyProber")
	}
	if _, ok := cp.(providers.IdentityManager); ok {
		t.Fatal("the adapter claims to mint keys")
	}
}
