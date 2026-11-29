package main

import (
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

// The readiness probe of the organizations Pod reads /healthz. While the
// service waits for the Organization stream the Pod must be not Ready (503),
// and Ready (200 "ok") once both subscribers are bound.
func TestHealthzIsNotReadyUntilTheStreamIsBound(t *testing.T) {
	var ready atomic.Bool
	probe := func() *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		readyz(&ready)(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
		return rec
	}
	if rec := probe(); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("before the bind: /healthz answered %d, want 503", rec.Code)
	}
	ready.Store(true)
	if rec := probe(); rec.Code != http.StatusOK || rec.Body.String() != "ok" {
		t.Fatalf("after the bind: /healthz answered %d %q, want 200 ok", rec.Code, rec.Body.String())
	}
}
