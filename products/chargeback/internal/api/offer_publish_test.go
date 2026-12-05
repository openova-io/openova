package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/openova-io/openova/products/chargeback/internal/metrics"
	"github.com/openova-io/openova/products/chargeback/internal/offerpub"
)

// countingPublisher counts the publications the chain starts.
type countingPublisher struct{ calls int }

func (c *countingPublisher) PublishIfChanged(context.Context) (offerpub.Result, error) {
	c.calls++
	return offerpub.Result{}, nil
}

// TestChain_PublishesTheOfferAfterAWrite: the chain publishes once after a
// write answered 2xx on the routes of the features, the feature groups and
// the price books, before it returns, and after nothing else.
func TestChain_PublishesTheOfferAfterAWrite(t *testing.T) {
	for _, tc := range []struct {
		method, path string
		status       int
		want         int
	}{
		{"PATCH", "/api/v1/pricebooks/b1/items/plan.s", 200, 1},
		{"PUT", "/api/v1/pricebooks/b1/packages/plan.s/settings", 200, 1},
		{"PUT", "/api/v1/pricebooks/b1/packages/plan.s/features/f1", 204, 1},
		{"POST", "/api/v1/pricebooks", 201, 1},
		{"POST", "/api/v1/features", 201, 1},
		{"DELETE", "/api/v1/features/f1", 204, 1},
		{"PUT", "/api/v1/feature-groups/resilience", 200, 1},
		{"GET", "/api/v1/pricebooks/b1", 200, 0},
		{"HEAD", "/api/v1/features", 200, 0},
		{"PATCH", "/api/v1/pricebooks/b1/items/plan.s", 400, 0},
		{"PATCH", "/api/v1/pricebooks/b1/items/plan.s", 403, 0},
		{"PUT", "/api/v1/pricebooks/b1/items", 500, 0},
		{"POST", "/api/v1/customers", 201, 0},
		{"PUT", "/api/v1/icons/i1", 200, 0},
	} {
		pub := &countingPublisher{}
		h := &Handler{Deps: Deps{Offer: pub, Metrics: metrics.New(), Now: time.Now}}
		srv := h.chain(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(tc.status)
			if pub.calls != 0 {
				t.Errorf("%s %s: published before the handler ran", tc.method, tc.path)
			}
		}))
		srv.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(tc.method, tc.path, nil))
		if pub.calls != tc.want {
			t.Errorf("%s %s answered %d: %d publications, want %d", tc.method, tc.path, tc.status, pub.calls, tc.want)
		}
	}
	// With the bus off (no publisher) a write publishes nothing and fails nothing.
	h := &Handler{Deps: Deps{Metrics: metrics.New(), Now: time.Now}}
	rec := httptest.NewRecorder()
	h.chain(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(200) })).ServeHTTP(rec, httptest.NewRequest("PATCH", "/api/v1/pricebooks/b1/items/plan.s", nil))
	if rec.Code != 200 {
		t.Fatalf("with no publisher the write answered %d", rec.Code)
	}
}
