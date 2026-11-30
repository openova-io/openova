// Package handler — compliance_runtime.go: Wave-2 Family-E (#1583/Family-E)
// runtime-security compliance aggregator.
//
// The runtime surface the Sovereign Console needs and the matrix asserts
// (C11-008):
//
//	GET /api/v1/sovereigns/{id}/compliance/falco
//	    — runtime alerts emitted by the falco-system DaemonSet. Source
//	      is the Falco gRPC outputs queue (one event per kernel syscall
//	      that matched a Falco rule); we aggregate the last ~500 events
//	      from the per-Pod /var/log/falco/events.txt tail and present
//	      them as a structured JSON feed so the FalcoAlertsPage doesn't
//	      have to scrape container logs.
//
// The two request-time routes of the scanner's reports (sbom and
// sbom/summary) are deleted (CMP-091): the reports are informer kinds of
// the cache, judged by rule V and listed by route R12 of package
// compliance.
//
// Per docs/INVIOLABLE-PRINCIPLES.md #4 (never hardcode), every URL +
// page-size + Falco-priority threshold is parameterised; no literal
// hostnames, no embedded sample data.
//
// Per the same architecture: when the relevant CRDs (Falco rules) are
// not yet installed the handler returns an empty envelope rather than a
// 5xx, so the UI can render a "not installed" hint without retry storms.
package handler

import (
	"context"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
)

// ── Wire shapes ──────────────────────────────────────────────────────

// FalcoEvent is one runtime alert as the UI's FalcoAlertsPage
// consumes it. Mirrors the Falco JSON output envelope but flattened
// for table rendering.
type FalcoEvent struct {
	Time      string            `json:"time"`
	Priority  string            `json:"priority"` // EMERGENCY / ALERT / CRITICAL / ERROR / WARNING / NOTICE / INFO / DEBUG
	Rule      string            `json:"rule"`
	Output    string            `json:"output"`
	Source    string            `json:"source,omitempty"`
	Namespace string            `json:"namespace,omitempty"`
	Pod       string            `json:"pod,omitempty"`
	Container string            `json:"container,omitempty"`
	Tags      []string          `json:"tags,omitempty"`
	Fields    map[string]string `json:"fields,omitempty"`
	Hostname  string            `json:"hostname,omitempty"`
}

// FalcoEventsResponse is the GET /compliance/falco envelope.
type FalcoEventsResponse struct {
	Items     []FalcoEvent `json:"items"`
	Total     int          `json:"total"`
	Installed bool         `json:"installed"` // true when the falco DaemonSet exists in the cluster
	Source    string       `json:"source"`    // "daemonset-logs" | "grpc-stream" | "empty"
	UpdatedAt string       `json:"updatedAt"`
}

// ── Handlers ─────────────────────────────────────────────────────────

// HandleComplianceFalco — GET /api/v1/sovereigns/{id}/compliance/falco
//
// Returns the most recent Falco runtime alerts as a structured feed.
// When the falco-system DaemonSet is not installed the envelope's
// `installed:false` lets the UI render a one-line "not deployed yet"
// state instead of a generic error.
//
// Source-of-truth order (each falls back to the next when its
// precondition is not met):
//
//  1. Falcosidekick → events.k8s.io v1 Events sink. When bp-falco
//     installs falcosidekick with `--set config.k8saudit.outputs.k8s_events=true`
//     each Falco match is mirrored as a Kubernetes Event with
//     `reportingController=falco`. The compliance handler queries
//     events with that selector and projects them onto FalcoEvent.
//  2. Falco DaemonSet exists but no events have landed yet → return
//     `installed:true, items:[]` so the UI shows the empty-state
//     "Falco running — no alerts yet on this window."
//  3. Falco not installed → `installed:false`.
//
// Per docs/INVIOLABLE-PRINCIPLES.md #2 we never seed synthetic events
// — empty means empty. The richer log-tailing collector ships under
// follow-up issue tracked in the PR body.
//
// Query params:
//   - limit  (int, default 200, max 1000) — page size cap
//   - prio   (csv string, optional) — comma-separated priorities
//     to include (EMERGENCY..DEBUG); defaults to CRITICAL+ERROR+WARNING.
func (h *Handler) HandleComplianceFalco(w http.ResponseWriter, r *http.Request) {
	clusterID := chi.URLParam(r, "id")
	if clusterID == "" {
		http.Error(w, "missing sovereign id", http.StatusBadRequest)
		return
	}
	clusterID = h.resolveChrootClusterID(clusterID)

	limit := parsePositiveIntQuery(r, "limit", 200, 1000)
	prioFilter := parsePrioritiesQuery(r.URL.Query().Get("prio"))

	resp := FalcoEventsResponse{
		Items:     []FalcoEvent{},
		Total:     0,
		Installed: false,
		Source:    "empty",
		UpdatedAt: time.Now().UTC().Format(time.RFC3339),
	}

	dep, ok := h.lookupDeploymentForInfra(clusterID)
	if !ok {
		writeJSON(w, http.StatusOK, resp)
		return
	}

	dyn, err := h.sovereignDynamicClient(dep)
	if err != nil || dyn == nil {
		writeJSON(w, http.StatusOK, resp)
		return
	}
	_, _, installed := listFalcoPods(r.Context(), dyn)
	resp.Installed = installed
	if !installed {
		writeJSON(w, http.StatusOK, resp)
		return
	}
	// When Falco is installed, look for Falcosidekick → k8s Events.
	resp.Source = "k8s-events"
	events := listFalcoK8sEvents(r.Context(), dyn, limit)
	for _, ev := range events {
		if len(prioFilter) > 0 {
			if _, want := prioFilter[strings.ToUpper(ev.Priority)]; !want {
				continue
			}
		}
		resp.Items = append(resp.Items, ev)
	}
	sort.Slice(resp.Items, func(i, j int) bool { return resp.Items[i].Time > resp.Items[j].Time })
	if len(resp.Items) > limit {
		resp.Items = resp.Items[:limit]
	}
	resp.Total = len(resp.Items)
	writeJSON(w, http.StatusOK, resp)
}

// listFalcoK8sEvents reads Kubernetes Events written by falcosidekick.
// Falcosidekick's k8s-events sink writes events with
// `reportingController=falcosidekick` and `type` set to the Falco
// priority. Returns up to `limit` events; on any error returns nil
// so the caller can surface installed:true + empty list.
func listFalcoK8sEvents(ctx context.Context, dyn dynamic.Interface, limit int) []FalcoEvent {
	if dyn == nil {
		return nil
	}
	gvr := schema.GroupVersionResource{Group: "events.k8s.io", Version: "v1", Resource: "events"}
	list, err := dyn.Resource(gvr).Namespace("").List(ctx, metav1.ListOptions{
		FieldSelector: "reportingController=falcosidekick",
		Limit:         int64(limit),
	})
	if err != nil || list == nil {
		// FieldSelector may not be indexed; do an unfiltered list capped
		// at limit*4 and filter client-side.
		list, err = dyn.Resource(gvr).Namespace("").List(ctx, metav1.ListOptions{
			Limit: int64(limit * 4),
		})
		if err != nil || list == nil {
			return nil
		}
	}
	out := make([]FalcoEvent, 0, len(list.Items))
	for i := range list.Items {
		it := &list.Items[i]
		reporter, _, _ := unstructured.NestedString(it.Object, "reportingController")
		if reporter != "" && !strings.Contains(strings.ToLower(reporter), "falco") {
			continue
		}
		note, _, _ := unstructured.NestedString(it.Object, "note")
		reason, _, _ := unstructured.NestedString(it.Object, "reason")
		typ, _, _ := unstructured.NestedString(it.Object, "type")
		whenStr, _, _ := unstructured.NestedString(it.Object, "eventTime")
		if whenStr == "" {
			whenStr, _, _ = unstructured.NestedString(it.Object, "deprecatedFirstTimestamp")
		}
		ev := FalcoEvent{
			Time:     whenStr,
			Priority: strings.ToUpper(typ),
			Rule:     reason,
			Output:   note,
			Source:   "falcosidekick",
		}
		// Try to surface k8s context from involvedObject.
		ns, _, _ := unstructured.NestedString(it.Object, "regarding", "namespace")
		name, _, _ := unstructured.NestedString(it.Object, "regarding", "name")
		kind, _, _ := unstructured.NestedString(it.Object, "regarding", "kind")
		ev.Namespace = ns
		if strings.EqualFold(kind, "Pod") {
			ev.Pod = name
		}
		if ev.Rule == "" && ev.Output == "" {
			continue
		}
		out = append(out, ev)
	}
	return out
}

// ── Helpers ──────────────────────────────────────────────────────────

func parsePositiveIntQuery(r *http.Request, key string, def, max int) int {
	v := r.URL.Query().Get(key)
	if v == "" {
		return def
	}
	n, err := strconv.Atoi(v)
	if err != nil || n <= 0 {
		return def
	}
	if n > max {
		return max
	}
	return n
}

func parsePrioritiesQuery(raw string) map[string]struct{} {
	if raw == "" {
		return map[string]struct{}{
			"EMERGENCY": {}, "ALERT": {}, "CRITICAL": {}, "ERROR": {}, "WARNING": {},
		}
	}
	out := map[string]struct{}{}
	for _, s := range strings.Split(raw, ",") {
		s = strings.ToUpper(strings.TrimSpace(s))
		if s == "" {
			continue
		}
		out[s] = struct{}{}
	}
	return out
}

// HandleCompliancePolicyByName — GET /api/v1/sovereigns/{id}/compliance/policies/{name}
//
// Returns the row GET /compliance/policies lists for that name, from the
// aggregator only (policy objects, reports, the weights of the last ingest):
// nothing is read from the cluster per request. 404 + `{"error": "policy
// not found"}` for a name the aggregator does not hold (or saw deleted).
func (h *Handler) HandleCompliancePolicyByName(w http.ResponseWriter, r *http.Request) {
	if h.compliance == nil {
		http.Error(w, "compliance handler not wired", http.StatusServiceUnavailable)
		return
	}
	clusterID := chi.URLParam(r, "id")
	if clusterID == "" {
		http.Error(w, "missing sovereign id", http.StatusBadRequest)
		return
	}
	name := strings.TrimSpace(chi.URLParam(r, "name"))
	if name == "" {
		http.Error(w, "missing policy name", http.StatusBadRequest)
		return
	}
	clusterID = h.resolveChrootClusterID(clusterID)

	for _, view := range h.compliance.policiesFor(r.Context(), clusterID) {
		if view.Name == name {
			writeJSON(w, http.StatusOK, view)
			return
		}
	}
	writeJSON(w, http.StatusNotFound, map[string]string{"error": "policy not found"})
}

// listFalcoPods returns the names + namespace of the Falco DaemonSet
// Pods. Returns (nil, "", false) when the falco-system namespace
// doesn't exist (Falco not installed).
func listFalcoPods(ctx context.Context, dyn dynamic.Interface) ([]string, string, bool) {
	// Look for the DaemonSet first in canonical `falco-system` then
	// `falco` then `security` (chart author's choice may vary).
	candidates := []string{"falco-system", "falco", "security"}
	for _, ns := range candidates {
		podGVR := schema.GroupVersionResource{Version: "v1", Resource: "pods"}
		list, err := dyn.Resource(podGVR).Namespace(ns).List(ctx, metav1.ListOptions{
			LabelSelector: "app.kubernetes.io/name=falco",
		})
		if err != nil || len(list.Items) == 0 {
			continue
		}
		names := make([]string, 0, len(list.Items))
		for i := range list.Items {
			names = append(names, list.Items[i].GetName())
		}
		return names, ns, true
	}
	return nil, "", false
}
