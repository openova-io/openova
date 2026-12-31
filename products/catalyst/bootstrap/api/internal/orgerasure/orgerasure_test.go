package orgerasure

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-chi/chi/v5"
)

// Each console route reaches exactly its own billing route; an id cannot
// leave the path segment it stands in.
func TestRoutesForwardToBilling(t *testing.T) {
	var got string
	e := &Routes{Forward: func(w http.ResponseWriter, _ *http.Request, method, path string) {
		got = method + " " + path
		w.WriteHeader(http.StatusOK)
	}}
	r := chi.NewRouter()
	r.Get("/erasure-settings", e.GetSettings)
	r.Put("/erasure-settings", e.PutSettings)
	r.Post("/erasures", e.Request)
	r.Get("/erasures/{id}", e.Report)
	for _, c := range []struct{ method, path, want string }{
		{"GET", "/erasure-settings", "GET /api/billing/admin/erasure-settings"},
		{"PUT", "/erasure-settings", "PUT /api/billing/admin/erasure-settings"},
		{"POST", "/erasures", "POST /api/billing/admin/erasures"},
		{"GET", "/erasures/e-1", "GET /api/billing/admin/erasures/e-1"},
		{"GET", "/erasures/a%3Fb", "GET /api/billing/admin/erasures/a%3Fb"},
	} {
		got = ""
		r.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(c.method, c.path, nil))
		if got != c.want {
			t.Errorf("%s %s reached %q, want %q", c.method, c.path, got, c.want)
		}
	}
}
