package clusterread

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/treemap/treemaptest"
)

// A search that matches more than its limit answers the first hits in the order
// (kind, namespace, name), the same ones each time it is asked.
func TestSearch_ALimitGivesTheSameSelectionEachTime(t *testing.T) {
	pod := func(ns, name string) treemaptest.PodSpec { return treemaptest.PodSpec{Namespace: ns, Name: name} }
	f := treemaptest.Cache(t, "alpha",
		treemaptest.Pod(pod("b", "shop-1")), treemaptest.Pod(pod("a", "shop-3")),
		treemaptest.Pod(pod("a", "shop-2")), treemaptest.Pod(pod("b", "other")),
		treemaptest.Pod(pod("c", "shop-0")), treemaptest.Pod(pod("a", "SHOP-1")),
		treemaptest.NamespaceOrg("shop", ""), treemaptest.NamespaceOrg("shop-b", ""),
	)
	r := chi.NewRouter()
	r.Get("/api/v1/sovereigns/{id}/k8s/search", newAPI(f).Search)

	for _, c := range []struct {
		name, query string
		want        []k8sSearchHit
	}{
		{"every kind", "q=shop&limit=1", []k8sSearchHit{{Kind: "namespace", Name: "shop"}}},
		{"the limit falls inside the second kind", "q=shop&limit=4", []k8sSearchHit{
			{Kind: "namespace", Name: "shop"}, {Kind: "namespace", Name: "shop-b"},
			{Kind: "pod", Namespace: "a", Name: "SHOP-1"}, {Kind: "pod", Namespace: "a", Name: "shop-2"}}},
		{"one kind", "q=shop&limit=4&kinds=pod", []k8sSearchHit{
			{Kind: "pod", Namespace: "a", Name: "SHOP-1"}, {Kind: "pod", Namespace: "a", Name: "shop-2"},
			{Kind: "pod", Namespace: "a", Name: "shop-3"}, {Kind: "pod", Namespace: "b", Name: "shop-1"}}},
		{"named kinds in another order", "q=shop&limit=1&kinds=pod,namespace", []k8sSearchHit{{Kind: "namespace", Name: "shop"}}},
	} {
		t.Run(c.name, func(t *testing.T) {
			for i := range 20 {
				w := httptest.NewRecorder()
				r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/v1/sovereigns/alpha/k8s/search?"+c.query, nil))
				var got k8sSearchResponse
				if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil || w.Code != http.StatusOK {
					t.Fatalf("answer %d: status %d, %v: %s", i+1, w.Code, err, w.Body)
				}
				if !slices.Equal(got.Items, c.want) {
					t.Fatalf("answer %d: %v, want %v", i+1, got.Items, c.want)
				}
			}
		})
	}
}
