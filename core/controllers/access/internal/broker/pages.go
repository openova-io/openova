package broker

import (
	"io/fs"
	"net/http"
	"strings"
)

// pagePolicy lets the client page load nothing but its own files and talk to
// nothing but this host (its routes and its tunnel): no script of another
// host runs on it.
const pagePolicy = "default-src 'none'; script-src 'self'; connect-src 'self'; img-src 'self' data: blob:; style-src 'self' 'unsafe-inline'; " +
	"base-uri 'none'; form-action 'none'; frame-ancestors 'none'"

// Page serves GET /connect, the client page, /replay/<uid>, the player page
// of a recording, and /connect/<file>, their scripts, from files embedded in
// the binary (core/controllers/access/web).
func Page(files fs.FS) http.Handler {
	static := http.StripPrefix("/connect", http.FileServer(http.FS(files)))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", pagePolicy)
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("Cache-Control", "no-store")
		if r.URL.Path == "/connect" {
			r = r.Clone(r.Context())
			r.URL.Path = "/connect/"
		}
		if strings.HasPrefix(r.URL.Path, "/replay/") {
			r = r.Clone(r.Context())
			r.URL.Path = "/connect/replay.html"
		}
		static.ServeHTTP(w, r)
	})
}
