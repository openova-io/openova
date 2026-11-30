package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/openova-io/openova/core/services/shared/middleware"
)

// The debit port's bearer is a ServiceAccount token, not a session JWT: the
// session check must let POST /billing/metering/record through to the
// handler (which runs the TokenReview) and keep guarding every other path.
func TestBillingHandler_DebitPortBypassesTheSessionCheck(t *testing.T) {
	reached := ""
	routes := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reached = r.Method + " " + r.URL.Path
		w.WriteHeader(http.StatusTeapot)
	})
	h := billingHandler(routes, middleware.JWTAuth([]byte("session-secret")))
	cases := []struct {
		method, path string
		code         int
		reached      string
	}{
		{http.MethodPost, "/billing/metering/record", http.StatusTeapot, "POST /billing/metering/record"},
		{http.MethodGet, "/billing/metering/record", http.StatusUnauthorized, ""},
		{http.MethodPost, "/billing/checkout", http.StatusUnauthorized, ""},
		{http.MethodPost, "/billing/quote", http.StatusTeapot, "POST /billing/quote"},
	}
	for _, c := range cases {
		reached = ""
		r := httptest.NewRequest(c.method, c.path, strings.NewReader("{}"))
		r.Header.Set("Authorization", "Bearer eyJhbGciOiJSUzI1NiJ9.service-account.token")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != c.code || reached != c.reached {
			t.Errorf("%s %s: %d, reached %q; want %d, reached %q", c.method, c.path, w.Code, reached, c.code, c.reached)
		}
	}
}
