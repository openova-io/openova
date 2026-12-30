package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/productdoor"
)

// TestProductDoorHasTwoRoutes: the door serves its two routes and no third,
// and without a token of its own account neither does anything. With no rights
// file, the default, that is the answer to everybody.
func TestProductDoorHasTwoRoutes(t *testing.T) {
	t.Setenv(productdoor.RightsEnv, "")
	router := buildRouter(goldenDeps())
	const product = "/api/v1/internal/organizations/{org}/products/{product}"
	wanted := map[string]bool{
		"PUT " + product + "/credentials/{name}": true,
		"POST " + product + "/items":             true,
	}
	got := 0
	err := chi.Walk(router, func(method, route string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		if strings.Contains(route, "/products/{product}") {
			got++
			if !wanted[method+" "+route] {
				t.Errorf("a third right of the door: %s %s", method, route)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if got != len(wanted) {
		t.Errorf("the door has %d routes, want %d", got, len(wanted))
	}
	for route := range wanted {
		method, path, _ := strings.Cut(route, " ")
		path = strings.NewReplacer("{org}", "acme", "{product}", "shop", "{name}", "shop").Replace(path)
		for _, token := range []string{"", "Bearer t"} {
			req := httptest.NewRequest(method, path, strings.NewReader("{}"))
			if token != "" {
				req.Header.Set("Authorization", token)
			}
			w := httptest.NewRecorder()
			router.ServeHTTP(w, req)
			if w.Code != http.StatusUnauthorized {
				t.Errorf("%s %s with token %q = %d %s, want 401", method, path, token, w.Code, w.Body)
			}
		}
	}
}
