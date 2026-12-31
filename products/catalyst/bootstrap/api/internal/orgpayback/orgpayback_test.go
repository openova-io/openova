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
	for path, want := range map[string]string{
		"/orders/o-1/pay-back":   "POST /api/billing/admin/orders/o-1/pay-back",
		"/orders/a%3Fb/pay-back": "POST /api/billing/admin/orders/a%3Fb/pay-back",
	} {
		got = ""
		r.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, path, nil))
		if got != want {
			t.Errorf("%s reached %q, want %q", path, got, want)
		}
	}
}
