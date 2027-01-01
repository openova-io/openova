// dashboard_test.go — what the handler tests share of the treemaps. Their own
// tests lie in internal/treemap.
package handler

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/k8scache"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/treemap"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/treemap/treemaptest"
)

func quietHandlerLogger() *slog.Logger {
	return slog.New(slog.NewJSONHandler(io.Discard, &slog.HandlerOptions{Level: slog.LevelError}))
}

var dashFixtureClients = treemaptest.Clients

// newDashHandlerWithCache wires a Handler with a started k8scache factory that
// holds the one cluster clusterID with objs.
func newDashHandlerWithCache(t *testing.T, clusterID string, objs ...*unstructured.Unstructured) *Handler {
	t.Helper()
	h := NewWithPDM(quietHandlerLogger(), &fakePDM{})
	h.SetK8sCache(treemaptest.Cache(t, clusterID, objs...), k8scache.NewSARCache(), "X-Forwarded-User")
	return h
}

func dashGet(t *testing.T, h *Handler, qs string) treemap.Response {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/dashboard/treemap?"+qs, nil)
	rec := httptest.NewRecorder()
	h.GetDashboardTreemap(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status: got %d want 200; body=%s", rec.Code, rec.Body.String())
	}
	var out treemap.Response
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode: %v", err)
	}
	return out
}
