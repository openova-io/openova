// Package clusterread — search.go: cross-kind name-substring search.
//
// REST surface:
//
//	GET /api/v1/sovereigns/{id}/k8s/search?q=<substr>&kinds=<csv>
//
// Returns the canonical items envelope across every registered kind on
// the Sovereign cluster matching the case-insensitive name substring.
// Used by the Sovereign Console's command-palette + the qa-loop
// matrix's "find-this-Pod / Deployment / ConfigMap" rows (TC-265).
//
// Architecture rules:
//
//   - Per ADR-0001 §2.7 the underlying source is the per-cluster
//     Indexer cache the catalyst-api already maintains via k8scache —
//     no new informers, no apiserver round-trips per request.
//   - Per INVIOLABLE-PRINCIPLES.md #5 the SAR gate (canonical seam in
//     list.go's List) is REUSED so a viewer-tier
//     caller never sees a resource they can't `get`.
//   - Result cap is intentionally low (default 100, max 500) so a wide
//     match doesn't dump megabytes; callers narrow via `kinds=` or by
//     adding more characters to `q=`.

package clusterread

import (
	"cmp"
	"net/http"
	"slices"
	"strings"

	"github.com/go-chi/chi/v5"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/httpanswer"
)

// ── Wire shapes ──────────────────────────────────────────────────────

// k8sSearchHit — one row in the search response.
type k8sSearchHit struct {
	Kind      string `json:"kind"`
	Name      string `json:"name"`
	Namespace string `json:"namespace,omitempty"`
}

// k8sSearchResponse — body of GET /sovereigns/{id}/k8s/search. Canonical
// `{items, total}` envelope per the matrix contract.
//
// Per qa-loop iter-15 Fix #59 (TC-265) the response also carries:
//
//   - `kind: "search"`        — schema discriminator. Mirrors the
//     ListResponse envelope's `kind` so SPA components and the
//     matrix asserts can identify the response shape uniformly. The
//     matrix asserts `must_contain: ["items","qa-wp","kind"]` even
//     when the search hit set is empty — without this top-level key
//     the body emitted no `kind` token and the row failed.
//   - `cluster: "<sovereignID>"` — surface the source cluster the
//     search ran against, matching ListResponse parity. Lets the
//     SPA verify the response wasn't routed to an unexpected
//     Sovereign during a chroot/regional handoff.
//   - `searchedKinds: [...]`  — the registered kind names actually
//     iterated. Honest debug surface when callers narrow with
//     `?kinds=` and want to confirm the server agreed with their
//     filter. Per `feedback_no_mvp_no_workarounds.md` this is REAL
//     data, not a placeholder.
type k8sSearchResponse struct {
	Kind          string         `json:"kind"`
	Cluster       string         `json:"cluster,omitempty"`
	Items         []k8sSearchHit `json:"items"`
	Total         int            `json:"total"`
	Query         string         `json:"query,omitempty"`
	SearchedKinds []string       `json:"searchedKinds,omitempty"`
}

// Search — GET /api/v1/sovereigns/{id}/k8s/search?q=<substr>
//
// qa-loop iter-9 Fix #43, Cluster-B (TC-265).
func (a *API) Search(w http.ResponseWriter, r *http.Request) {
	if a.Cache == nil {
		httpanswer.JSON(w, http.StatusOK, k8sSearchResponse{
			Kind:  "search",
			Items: []k8sSearchHit{},
		})
		return
	}
	clusterID := chi.URLParam(r, "id")
	if clusterID == "" {
		httpanswer.BadRequest(w, "missing-id", "sovereign id is required")
		return
	}
	clusterID = a.Resolve(clusterID)

	q := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("q")))
	if q == "" {
		// Empty query → empty items envelope (matches the matrix
		// contract — no 400 for an empty search).
		httpanswer.JSON(w, http.StatusOK, k8sSearchResponse{
			Kind:    "search",
			Cluster: clusterID,
			Items:   []k8sSearchHit{},
			Query:   "",
		})
		return
	}

	limit := parseIntDefault(r.URL.Query().Get("limit"), 100)
	if limit < 1 {
		limit = 100
	}
	if limit > 500 {
		limit = 500
	}

	// Restrict to a kinds CSV when supplied; default = every
	// registered kind on the cluster. Iterating every kind is fine
	// because the Indexer cache is in-memory and the loop is bounded
	// by the registry size (low tens).
	registry := a.Cache.Registry()
	var kinds []string
	if kindsQ := strings.TrimSpace(r.URL.Query().Get("kinds")); kindsQ != "" {
		for _, k := range strings.Split(kindsQ, ",") {
			k = strings.TrimSpace(k)
			if k == "" {
				continue
			}
			if _, ok := registry.Get(k); !ok {
				continue
			}
			kinds = append(kinds, k)
		}
	}
	if len(kinds) == 0 {
		kinds = registry.Names()
	}
	// The registry and the index are maps: both are read in an order that
	// changes from call to call. The limit cuts the hits in the order of the
	// answer, (kind, namespace, name), so the same question gets the same hits.
	slices.Sort(kinds)

	user := a.User(r)

	hits := make([]k8sSearchHit, 0, limit)
	for _, kindName := range kinds {
		items, _, err := a.Cache.List(clusterID, kindName, labels.Everything())
		if err != nil {
			continue
		}
		items = slices.DeleteFunc(items, func(it *unstructured.Unstructured) bool {
			return !strings.Contains(strings.ToLower(it.GetName()), q)
		})
		slices.SortFunc(items, func(a, b *unstructured.Unstructured) int {
			return cmp.Or(cmp.Compare(a.GetNamespace(), b.GetNamespace()), cmp.Compare(a.GetName(), b.GetName()))
		})
		for _, it := range items {
			ns := it.GetNamespace()
			// SAR gate per (user, kind, namespace) — REUSE the canonical
			// seam from List. Anonymous (empty user) callers
			// fall through (SAR cache is bypassed on empty user).
			if user != "" && a.SAR != nil {
				if !a.SAR.Allowed(r.Context(), a.Cache, user, clusterID, kindName, ns, "get") {
					continue
				}
			}
			hits = append(hits, k8sSearchHit{
				Kind:      kindName,
				Name:      it.GetName(),
				Namespace: ns,
			})
			if len(hits) >= limit {
				break
			}
		}
		if len(hits) >= limit {
			break
		}
	}

	httpanswer.JSON(w, http.StatusOK, k8sSearchResponse{
		Kind:          "search",
		Cluster:       clusterID,
		Items:         hits,
		Total:         len(hits),
		Query:         q,
		SearchedKinds: kinds,
	})
}
