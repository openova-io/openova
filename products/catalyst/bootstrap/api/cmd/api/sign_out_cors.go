package main

import (
	"net/http"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/auth"
)

// signOutPath is the route that ends the session of the control plane.
const signOutPath = "/api/v1/auth/session"

// signOutCORS lets the pages beside the console (the storefront, the admin page,
// see auth.OwnPage) end the console's session of the same browser, and nothing
// else: only the sign-out of this one route is opened to them. Every other
// request, also one of a foreign page, goes on to the general rule unchanged.
func signOutCORS(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		origin := r.Header.Get("Origin")
		preflight := r.Method == http.MethodOptions && r.Header.Get("Access-Control-Request-Method") == http.MethodDelete
		if r.URL.Path != signOutPath || (r.Method != http.MethodDelete && !preflight) || !auth.OwnPage(r, origin) {
			next.ServeHTTP(w, r)
			return
		}
		if preflight {
			allowSignOut(w.Header(), origin)
			w.Header().Set("Access-Control-Allow-Methods", http.MethodDelete)
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(&signOutAnswerWriter{ResponseWriter: w, origin: origin}, r)
	})
}

func allowSignOut(header http.Header, origin string) {
	header.Set("Access-Control-Allow-Origin", origin)
	header.Set("Access-Control-Allow-Credentials", "true")
	header.Add("Vary", "Origin")
}

// signOutAnswerWriter states the admitted page last, over what the general rule
// further in has written for its own origin.
type signOutAnswerWriter struct {
	http.ResponseWriter
	origin string
	stated bool
}

func (w *signOutAnswerWriter) WriteHeader(code int) {
	if !w.stated {
		w.stated = true
		allowSignOut(w.Header(), w.origin)
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *signOutAnswerWriter) Write(b []byte) (int, error) {
	if !w.stated {
		w.WriteHeader(http.StatusOK)
	}
	return w.ResponseWriter.Write(b)
}
