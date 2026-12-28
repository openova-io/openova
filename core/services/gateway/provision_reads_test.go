package main

import (
	"net/http"
	"testing"
)

// The two reads of a provision ask for a sign-in; the readiness probe, which is
// asked before the customer has a session, does not.
func TestProvisionReadsAskForASignIn(t *testing.T) {
	f := newFront(t, nil)
	for _, target := range []string{"/api/provisioning/status/p-1", "/api/provisioning/tenant/t-1"} {
		if rec := f.ask(http.MethodGet, target, false); rec.Code != http.StatusUnauthorized || len(f.got) != 0 {
			t.Errorf("GET %s without a token: answered %d and reached %v, want 401 and nothing", target, rec.Code, f.got)
		}
		if rec := f.ask(http.MethodGet, target, true); rec.Code == http.StatusUnauthorized || len(f.got) != 1 {
			t.Errorf("GET %s with a token: answered %d and reached %v, want the service's own answer", target, rec.Code, f.got)
		}
	}
	if rec := f.ask(http.MethodGet, "/api/provisioning/console-ready", false); rec.Code != http.StatusOK || len(f.got) != 1 {
		t.Errorf("GET console-ready without a token: answered %d and reached %v, want 200 and the service", rec.Code, f.got)
	}
}
