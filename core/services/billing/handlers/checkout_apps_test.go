package handlers

import (
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/openova-io/openova/core/services/shared/orgapps"
)

// The order carries at most as many applications as an Organization may name,
// and only those the tenant service finds in the catalog. A refused order
// writes nothing.
func TestCheckout_JudgesTheApplications(t *testing.T) {
	order := func(n int) checkoutRequest {
		req := xlFor("org-a")
		for i := range n {
			req.Apps = append(req.Apps, fmt.Sprintf("app-%d", i))
		}
		return req
	}
	t.Run("one above the limit", func(t *testing.T) {
		s := newKeyShop(t)
		rec := s.post("k1", order(orgapps.Max+1))
		if rec.Code != http.StatusUnprocessableEntity || !strings.Contains(rec.Body.String(), orgapps.TooMany()) {
			t.Errorf("answer %d %s, want 422 that names the limit", rec.Code, rec.Body)
		}
		s.debited(0)
	})
	t.Run("at the limit", func(t *testing.T) {
		s := newKeyShop(t)
		var asked []string
		s.status["org-a"] = func(w http.ResponseWriter, r *http.Request) {
			if apps := r.URL.Query()["app"]; apps != nil {
				asked = apps
			}
			answers(http.StatusOK, `{"subdomain":"acme","status":"pending_payment"}`)(w, r)
		}
		if rec := s.post("k1", order(orgapps.Max)); rec.Code != http.StatusOK {
			t.Errorf("answer %d %s, want 200", rec.Code, rec.Body)
		}
		if !slices.Equal(asked, order(orgapps.Max).Apps) {
			t.Errorf("asked about %d applications, want all of the order", len(asked))
		}
		s.debited(1)
	})
	t.Run("one the catalog does not hold", func(t *testing.T) {
		s := newKeyShop(t)
		s.status["org-a"] = answers(http.StatusOK, `{"subdomain":"acme","status":"pending_payment","apps_refusal":"The application \"app-0\" is not in the catalog."}`)
		rec := s.post("k1", order(1))
		if rec.Code != http.StatusUnprocessableEntity || !strings.Contains(rec.Body.String(), "is not in the catalog. Nothing was charged now.") {
			t.Errorf("answer %d %s, want 422 in plain words", rec.Code, rec.Body)
		}
		s.debited(0)
	})
}
