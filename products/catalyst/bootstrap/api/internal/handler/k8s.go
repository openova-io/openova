// Package handler — k8s.go: REST + SSE surface for the K8s data
// plane (issue openova-io/openova#321).
//
// Routes:
//
//	GET /api/v1/sovereigns/{id}/k8s/stream?kinds= — multiplexed SSE
//	GET /api/v1/sovereigns/{id}/k8s/sync          — per-kind sync map
//
// Architecture, per ADR-0001 §5: the handler reads the in-process
// Indexer owned by the k8scache.Factory, never the apiserver
// directly. Every response is gated by SubjectAccessReview against
// the SOVEREIGN cluster's apiserver — the user identity flows from
// the catalyst-api's auth middleware.
//
// Per docs/INVIOLABLE-PRINCIPLES.md:
//
//	#1 (waterfall) — the full pagination + label/field selector +
//	   SAR gating + stale-cache header lands at first cut. No
//	   "for now" subset.
//	#3 (event-driven) — the SSE handler subscribes to the Factory's
//	   in-memory channel; no time.Tick anywhere.
//	#4 (never hardcode) — the user header name + SAR TTL come from
//	   env vars (see Handler.K8sUserHeader). Default header is
//	   X-Forwarded-User, populated by the OAuth proxy upstream.
//
// The other reads of a cluster are answered by internal/clusterread; which
// cluster a request may read is internal/clusterscope's answer.
package handler

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"k8s.io/apimachinery/pkg/labels"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/clusterread"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/clusterscope"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/k8scache"
)

// HandleK8sStream — GET /api/v1/sovereigns/{id}/k8s/stream
//
// Server-Sent Events. Multiplexes events from the kinds listed in
// ?kinds=pod,deployment,... (default: every kind in the registry).
// Each event is a JSON document on a single SSE `data:` line:
//
//	{type: "ADDED"|"MODIFIED"|"DELETED", kind, object: {...}, at: "..."}
//
// SAR gating: per-event filter. The handler maintains a per-(user,
// kind, namespace) decision cache (sarCache) so a busy stream
// doesn't hammer the apiserver. The cache TTL is 30s.
func (h *Handler) HandleK8sStream(w http.ResponseWriter, r *http.Request) {
	if h.k8sCache == nil {
		http.Error(w, "k8scache disabled", http.StatusServiceUnavailable)
		return
	}
	clusterID := chi.URLParam(r, "id")
	if clusterID == "" {
		http.Error(w, "missing sovereign id", http.StatusBadRequest)
		return
	}
	clusterID = h.resolveChrootClusterID(clusterID)
	if !h.k8sCacheHasCluster(clusterID) {
		http.Error(w, fmt.Sprintf("sovereign %q not registered", clusterID), http.StatusNotFound)
		return
	}

	// Multi-region fan-out (TBD-E6 / C3-010): if the Sovereign has
	// secondary kubeconfigs registered, accept SSE events from every
	// registered cluster so /cloud?view=list&kind=nodes renders all
	// 3 region nodes on a 3-region Sovereign (not just the primary's
	// 1). Single-cluster Sovereigns keep the primary-only filter.
	//
	// #3987 — scope to THIS deployment's clusters (primary + its
	// "<primary>-<region>" secondaries), NOT the whole process cache, so
	// the mothership SSE stream for one deployment never delivers a
	// sibling (or stale wiped) deployment's events.
	allowedClusters := map[string]struct{}{}
	for _, cid := range h.deploymentScopedClusterIDs(clusterID) {
		allowedClusters[cid] = struct{}{}
	}

	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming not supported", http.StatusInternalServerError)
		return
	}

	// Resolve kinds filter.
	kindsParam := r.URL.Query().Get("kinds")
	kindsFilter := map[string]struct{}{}
	if kindsParam != "" {
		for _, k := range strings.Split(kindsParam, ",") {
			c := k8scache.CanonicalKindName(k)
			if c == "" {
				continue
			}
			if _, ok := h.k8sCache.Registry().Get(c); !ok {
				http.Error(w, fmt.Sprintf("unknown kind %q", c), http.StatusBadRequest)
				return
			}
			kindsFilter[c] = struct{}{}
		}
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no") // disable nginx buffer

	user := h.k8sUser(r)
	ch, unsub := h.k8sCache.Subscribe(user, kindsFilter)
	defer unsub()

	// Send a comment so EventSource fires "open" — useful for client
	// reconnect logic.
	_, _ = fmt.Fprintf(w, ": connected cluster=%s kinds=%s\n\n", clusterID, kindsParam)
	flusher.Flush()

	enc := json.NewEncoder(w)

	// Emit an immediate "ready" `data:` snapshot frame on connect so
	// probes / EventSource consumers see a wire event without waiting
	// for the next watch event or the 15s heartbeat. The ready frame is
	// idempotent — UI clients filter `type:"ready"` and treat it as a
	// connection ack; consumers that just listen for any `data:` line
	// (smoke tests, probes) get one immediately.
	readyKinds := make([]string, 0, len(kindsFilter))
	for k := range kindsFilter {
		readyKinds = append(readyKinds, k)
	}
	sort.Strings(readyKinds)
	if _, err := w.Write([]byte("data: ")); err != nil {
		return
	}
	if err := enc.Encode(map[string]interface{}{
		"type":    "ready",
		"cluster": clusterID,
		"kinds":   readyKinds,
		"at":      time.Now().UTC(),
	}); err != nil {
		return
	}
	if _, err := w.Write([]byte("\n")); err != nil {
		return
	}
	flusher.Flush()

	// Initial-state snapshot — on connect, optionally emit a synthetic
	// ADDED for every object currently in the Indexer for the
	// requested kinds. Triggered by ?initialState=1; off by default
	// because the UI typically seeds via the REST list endpoint.
	if r.URL.Query().Get("initialState") == "1" {
		// Fan out the initial snapshot across every registered cluster
		// (TBD-E6) so a freshly-opened K8sListPage sees rows from all
		// regions on connect, before live events flow.
		for cid := range allowedClusters {
			if err := h.streamInitialState(r.Context(), w, flusher, cid, kindsFilter, user); err != nil {
				return
			}
		}
	}

	// Heartbeat + main loop.
	pingT := time.NewTicker(15 * time.Second)
	defer pingT.Stop()

	for {
		select {
		case <-r.Context().Done():
			return
		case <-pingT.C:
			if _, err := fmt.Fprintf(w, ": ping %d\n\n", time.Now().Unix()); err != nil {
				return
			}
			flusher.Flush()
		case ev, ok := <-ch:
			if !ok {
				return
			}
			// Wrong cluster is filtered at the dispatch level by
			// kind/empty filter; cluster filter applied here. With
			// TBD-E6 fan-out we accept any cluster that's registered
			// on this Sovereign's k8sCache, not just the resolved
			// primary — so multi-region rows flow through.
			if _, allowed := allowedClusters[ev.Cluster]; !allowed {
				continue
			}
			if user != "" && h.sarCache != nil {
				ns := ""
				if ev.Object != nil {
					ns = ev.Object.GetNamespace()
				}
				if !h.sarCache.Allowed(r.Context(), h.k8sCache, user, ev.Cluster, ev.Kind, ns, "get") {
					continue
				}
			}
			if _, err := w.Write([]byte("data: ")); err != nil {
				return
			}
			if err := enc.Encode(ev); err != nil {
				return
			}
			// json.Encoder appends a newline; SSE requires "\n\n"
			// frame separator so we add a second newline.
			if _, err := w.Write([]byte("\n")); err != nil {
				return
			}
			flusher.Flush()
		}
	}
}

// streamInitialState emits a synthetic ADDED for each cached object
// at SSE-open time. Used for "snapshot then stream" UX.
func (h *Handler) streamInitialState(ctx context.Context, w http.ResponseWriter, flusher http.Flusher, clusterID string, kindsFilter map[string]struct{}, user string) error {
	enc := json.NewEncoder(w)
	registry := h.k8sCache.Registry()
	kinds := registry.All()
	sort.Slice(kinds, func(i, j int) bool { return kinds[i].Name < kinds[j].Name })
	for _, k := range kinds {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}
		if len(kindsFilter) > 0 {
			if _, ok := kindsFilter[k.Name]; !ok {
				continue
			}
		}
		items, _, err := h.k8sCache.List(clusterID, k.Name, labels.Everything())
		if err != nil {
			continue
		}
		for _, it := range items {
			if user != "" && h.sarCache != nil {
				if !h.sarCache.Allowed(ctx, h.k8sCache, user, clusterID, k.Name, it.GetNamespace(), "get") {
					continue
				}
			}
			ev := k8scache.Event{
				Cluster: clusterID,
				Kind:    k.Name,
				Type:    k8scache.EventAdded,
				Object:  it,
				At:      time.Now(),
			}
			if _, err := w.Write([]byte("data: ")); err != nil {
				return err
			}
			if err := enc.Encode(ev); err != nil {
				return err
			}
			if _, err := w.Write([]byte("\n")); err != nil {
				return err
			}
		}
	}
	flusher.Flush()
	return nil
}

// HandleK8sSync — GET /api/v1/sovereigns/{id}/k8s/sync
//
// Returns the per-kind HasSynced map for one cluster. Used by the
// /healthz handler and exposed publicly for operator debugging.
func (h *Handler) HandleK8sSync(w http.ResponseWriter, r *http.Request) {
	if h.k8sCache == nil {
		http.Error(w, "k8scache disabled", http.StatusServiceUnavailable)
		return
	}
	clusterID := chi.URLParam(r, "id")
	clusterID = h.resolveChrootClusterID(clusterID)
	all := h.k8sCache.Synced()
	resp, ok := all[clusterID]
	if !ok {
		http.Error(w, fmt.Sprintf("sovereign %q not registered", clusterID), http.StatusNotFound)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"cluster": clusterID,
		"synced":  resp,
	})
}

// scope is the clusters of the cache as a request sees them.
func (h *Handler) scope() clusterscope.Scope {
	return clusterscope.Scope{Cache: h.k8sCache, SAR: h.sarCache, UserHeader: h.k8sUserHeader}
}

func (h *Handler) k8sCacheHasCluster(id string) bool { return h.scope().Has(id) }

func (h *Handler) deploymentScopedClusterIDs(resolvedID string) []string {
	return h.scope().DeploymentClusters(resolvedID)
}

func (h *Handler) resolveChrootClusterID(clusterID string) string {
	return h.scope().Resolve(clusterID)
}

func chrootClusterID(f *k8scache.Factory, clusterID string) string {
	return clusterscope.Resolve(f, clusterID)
}

func (h *Handler) k8sUser(r *http.Request) string { return h.scope().User(r) }

// clusterReads answers the reads of the cluster resources.
func (h *Handler) clusterReads() *clusterread.API {
	return &clusterread.API{Scope: h.scope(), Log: h.log, MimirURL: h.mimirURL, MimirHTTP: h.mimirHTTPClient}
}

func (h *Handler) HandleK8sList(w http.ResponseWriter, r *http.Request) { h.clusterReads().List(w, r) }

func (h *Handler) HandleK8sEventsForResource(w http.ResponseWriter, r *http.Request) {
	h.clusterReads().Events(w, r)
}

func (h *Handler) HandleK8sLogs(w http.ResponseWriter, r *http.Request) { h.clusterReads().Logs(w, r) }

func (h *Handler) HandleK8sResourceGet(w http.ResponseWriter, r *http.Request) {
	h.clusterReads().Get(w, r)
}

func (h *Handler) HandleK8sResourceMetrics(w http.ResponseWriter, r *http.Request) {
	h.clusterReads().Metrics(w, r)
}

func (h *Handler) HandleK8sResourceTree(w http.ResponseWriter, r *http.Request) {
	h.clusterReads().Tree(w, r)
}

func (h *Handler) HandleK8sSearch(w http.ResponseWriter, r *http.Request) {
	h.clusterReads().Search(w, r)
}
