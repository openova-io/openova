package orgpayback

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-chi/chi/v5"
)

// The console route reaches exactly billing's own route; an id cannot leave the
// path segment it stands in.
func TestPayBackForwardsToBilling(t *testing.T) {
	var got string
	p := &Routes{Forward: func(_ http.ResponseWriter, _ *http.Request, method, path string) { got = method + " " + path }}
	r := chi.NewRouter()
	r.Post("/orders/{id}/pay-back", p.PayBack)
	r.Get("/orders/{id}/pay-back", p.Look)
	for path, want := range map[string]string{
		"/orders/o-1/pay-back":   " /api/billing/admin/orders/o-1/pay-back",
		"/orders/a%3Fb/pay-back": " /api/billing/admin/orders/a%3Fb/pay-back",
	} {
		for _, method := range []string{http.MethodGet, http.MethodPost} {
			got = ""
			r.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(method, path, nil))
			if got != method+want {
				t.Errorf("%s %s reached %q, want %q", method, path, got, method+want)
			}
		}
	}
}
