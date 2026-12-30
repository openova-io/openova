package middleware

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// A storefront on another origin asks first whether it may send the header; a
// browser drops the checkout request when the answer does not name it.
func TestCORS_PreflightAllowsTheIdempotencyKey(t *testing.T) {
	h := CORS("https://shop.example")(http.NotFoundHandler())
	r := httptest.NewRequest(http.MethodOptions, "/billing/checkout", nil)
	r.Header.Set("Origin", "https://shop.example")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != http.StatusNoContent {
		t.Fatalf("status %d, want 204", w.Code)
	}
	for _, name := range strings.Split(w.Header().Get("Access-Control-Allow-Headers"), ",") {
		if strings.TrimSpace(name) == "Idempotency-Key" {
			return
		}
	}
	t.Errorf("allowed headers %q do not name Idempotency-Key", w.Header().Get("Access-Control-Allow-Headers"))
}
