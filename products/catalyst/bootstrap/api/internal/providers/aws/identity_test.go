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

// TestProbeKeyAnswers: 200 is a live key; InvalidClientTokenId is a dead one,
// and so is SignatureDoesNotMatch from a service whose clock agrees; every
// other answer, or none, leaves the state of the key not known with no value of
// the key in the error.
func TestProbeKeyAnswers(t *testing.T) {
	fault := func(code string) string {
		return `<ErrorResponse xmlns="https://sts.amazonaws.com/doc/2011-06-15/"><Error><Type>Sender</Type><Code>` + code +
			`</Code><Message>recorded fixture-access</Message></Error><RequestId>r</RequestId></ErrorResponse>`
	}
	const sameClock, wrongClock, noClock = "Mon, 01 Dec 2025 08:00:03 GMT", "Mon, 01 Dec 2025 08:20:00 GMT", ""
	for _, tc := range []struct {
		name     string
		status   int
		body     string
		date     string
		accepted bool
		known    bool
	}{
		{"live", http.StatusOK, "<GetCallerIdentityResponse/>", sameClock, true, true},
		{"deleted or inactive", http.StatusForbidden, fault("InvalidClientTokenId"), noClock, false, true},
		{"a wrong secret", http.StatusForbidden, fault("SignatureDoesNotMatch"), sameClock, false, true},
		{"a wrong clock", http.StatusForbidden, fault("SignatureDoesNotMatch"), wrongClock, false, false},
		{"a wrong secret or clock", http.StatusForbidden, fault("SignatureDoesNotMatch"), noClock, false, false},
		{"a wrong secret without status 403", http.StatusBadRequest, fault("SignatureDoesNotMatch"), sameClock, false, false},
		{"403 that is no answer of the service", http.StatusForbidden, "<html>InvalidClientTokenId", sameClock, false, false},
		{"throttled", http.StatusBadRequest, fault("Throttling"), sameClock, false, false},
		{"5xx", http.StatusServiceUnavailable, fault("InvalidClientTokenId"), sameClock, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Query().Get("Action") != "GetCallerIdentity" || r.Header.Get("Authorization") == "" {
					t.Errorf("the probe sent %s %s", r.Method, r.URL)
				}
				w.Header()["Date"] = []string{tc.date}
				if tc.date == noClock {
					w.Header()["Date"] = nil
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
