package handler

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/auth"
)

// adminRequest is httptest.NewRequest with the session of a sovereign-admin
// that names no mailbox, for the tests that act on a record without an owner or
// let the parent fill its own credentials (package parentadmission). A test may
// still put other claims, or none, over these.
func adminRequest(method, target string, body io.Reader) *http.Request {
	return withAdmin(httptest.NewRequest(method, target, body))
}

func withAdmin(req *http.Request) *http.Request {
	return req.WithContext(context.WithValue(req.Context(), auth.ClaimsKey, &auth.Claims{Tier: "owner"}))
}

// adminSession is withAdmin as a middleware, for tests that serve over HTTP.
func adminSession(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		next.ServeHTTP(w, withAdmin(r))
	})
}
