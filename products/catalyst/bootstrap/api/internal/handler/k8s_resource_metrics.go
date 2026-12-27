// Package handler — k8s_resource_metrics.go: EPIC-4 Slice R5 (#1099)
// per-resource metrics endpoint.
//
// REST surface added by this slice:
//
//	GET /api/v1/sovereigns/{id}/k8s/metrics/{kind}/{ns}/{name}?window=1h
//
// Reads from `metrics.k8s.io/v1beta1` (kube-state-metrics + metrics-server)
// for the focused resource. Roll-ups for Deployment / StatefulSet sum
// metrics across owned Pods.
//
// For the `pod` kind we prefer Grafana Mimir (bp-mimir, bootstrap-kit
// slot 23) as the upstream — a single `query_range` yields a 5-minute,
// 5-second-step sparkline (60 buckets) instead of the single point
// metrics-server returns. Mimir scrapes every Pod via Alloy, so the
// PromQL `rate(container_cpu_usage_seconds_total[1m])` +
// `container_memory_working_set_bytes` pair is sufficient to drive a
// real time-series. When mimir isn't wired (CATALYST_MIMIR_URL empty)
// or the upstream query fails, the handler degrades gracefully to the
// metrics-server single-point shape so existing FE consumers keep
// rendering. See k8s_resource_metrics_mimir.go for the client.
//
// The wire response bundles a "current" snapshot + a "series" sparkline
// frame so the UI can render a sparkline without a second round-trip.
// On the metrics-server fallback path the series collapses to a single
// frame populated from the in-process k8scache (PodMetrics is already
// a registered watch target — see kinds.go) so no additional scrape
// work happens here.
//
// Architecture rules:
//
//   - ADR-0001 §5: PodMetrics is watched via the same dynamicinformer
//     factory; the handler reads from the in-process Indexer (List()),
//     never directly from `metrics.k8s.io`.
//   - INVIOLABLE-PRINCIPLES.md #4 (never hardcode): the GVR comes from
//     the Registry; no hardcoded apiserver URLs.
package handler

import (
	"fmt"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// metricsResponse is the wire shape returned to the UI.
type metricsResponse struct {
	Kind      string                 `json:"kind"`
	Namespace string                 `json:"namespace,omitempty"`
	Name      string                 `json:"name"`
	// Current — point-in-time CPU / memory totals (across owned Pods
	// for workload kinds).
	Current map[string]any `json:"current"`
	// Series — sparkline samples. 60-bucket 5-minute window on the
	// mimir-backed Pod path; single-frame on the metrics-server
	// fallback path (and on Deployment/StatefulSet roll-ups).
	Series []map[string]any `json:"series"`
	// Source — "mimir" (bp-mimir query-frontend, preferred for Pod
	// kind), "metrics.k8s.io" (metrics-server single-point fallback),
	// or "unavailable" when neither gave a figure for this resource;
	// Current and Series are then empty. The UI surfaces a friendly
	// empty state on "unavailable".
	Source string `json:"source"`
}

// HandleK8sResourceMetrics — GET
//
//	/api/v1/sovereigns/{id}/k8s/metrics/{kind}/{ns}/{name}?window=1h
//
// Returns CPU / memory / disk for the focused resource. For
// Deployment / StatefulSet / DaemonSet the values are summed over the
// owned Pods (PodMetrics indexer + ownerReferences walk).
func (h *Handler) HandleK8sResourceMetrics(w http.ResponseWriter, r *http.Request) {
	if h.k8sCache == nil {
		http.Error(w, "k8scache disabled", http.StatusServiceUnavailable)
		return
	}
	clusterID := chi.URLParam(r, "id")
	kindName := chi.URLParam(r, "kind")
	ns := chi.URLParam(r, "ns")
	name := chi.URLParam(r, "name")
	if clusterID == "" || kindName == "" || name == "" {
		http.Error(w, "missing path parameters", http.StatusBadRequest)
		return
	}
	if ns == "_" {
		ns = ""
	}
	clusterID = h.resolveChrootClusterID(clusterID)
	resolvedKind, ok := h.k8sCache.Registry().Get(kindName)
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]any{
			"error":          "unknown-kind",
			"kind":           kindName,
			"availableKinds": h.k8sCache.Registry().Names(),
		})
		return
	}
	// Use the canonical singular name for the workload-kind switch
	// below — qa-loop iter-7 Fix #34 vocab widening: the matrix asserts
	// `/k8s/metrics/pods/...` (plural) and the previous code path fell
	// through to `default → source: unavailable` for every plural URL.
	kindName = resolvedKind.Name

	// Nothing is measured until a source below gives figures: the answer
	// starts without any and says so (CTL-617).
	resp := metricsResponse{
		Kind:      kindName,
		Namespace: ns,
		Name:      name,
		Source:    "unavailable",
		Current:   map[string]any{},
		Series:    []map[string]any{},
	}

	// For Pod kind, prefer mimir (5-min, 5s-step sparkline). Mimir
	// is the bp-mimir (slot 23) Prometheus-compatible store fed by
	// Alloy — it scrapes cAdvisor for every Pod, so a single
	// query_range yields a real time-series instead of the single
	// point metrics-server returns. Fall back to metrics-server
	// when mimir isn't wired (CATALYST_MIMIR_URL empty / bp-mimir
	// disabled) OR the upstream query fails. See
	// k8s_resource_metrics_mimir.go for the client.
	if strings.EqualFold(kindName, "pod") {
		if series, ferr := h.fetchPodSparkline(r.Context(), ns, name); ferr == nil && len(series) > 0 {
			resp.Source = "mimir"
			last := series[len(series)-1]
			resp.Current = map[string]any{
				"cpu":       last.CPU,
				"memory":    last.Memory,
				"cpuMilli":  last.CPUMilli,
				"memBytes":  last.MemBytes,
				"timestamp": last.Timestamp,
			}
			resp.Series = make([]map[string]any, 0, len(series))
			for _, b := range series {
				resp.Series = append(resp.Series, map[string]any{
					"cpu":       b.CPU,
					"memory":    b.Memory,
					"cpuMilli":  b.CPUMilli,
					"memBytes":  b.MemBytes,
					"timestamp": b.Timestamp,
				})
			}
			writeJSON(w, http.StatusOK, resp)
			return
		}
		// fall through — metrics-server fallback below.
	}

	// PodMetrics is registered as kind "podmetrics" (see kinds.go).
	pmItems, _, err := h.k8sCache.List(clusterID, "podmetrics", nil)
	if err != nil {
		// PodMetrics indexer absent → source stays "unavailable" so the UI
		// renders a friendly empty state. NOT an error: clusters without
		// metrics-server are a real (if degraded) condition.
		writeJSON(w, http.StatusOK, resp)
		return
	}

	// Any other kind (Node included: its NodeMetrics are not in the default
	// registry) has no source and stays "unavailable".
	var current map[string]any
	measured := false
	switch strings.ToLower(kindName) {
	case "pod":
		// Single Pod — find the matching PodMetrics by (ns,name).
		current, measured = podMetricsTotals(findPodMetrics(pmItems, ns, name))
	case "deployment", "statefulset", "daemonset", "replicaset":
		// Workload — walk owned Pods via the indexer.
		owned, oerr := h.k8sCache.GetResourcesByOwner(clusterID, kindName, ns, name)
		if oerr != nil {
			http.Error(w, "read the owned pods: "+oerr.Error(), http.StatusInternalServerError)
			return
		}
		// For Deployment we need a 2-hop walk (Deployment → ReplicaSet → Pod).
		if strings.EqualFold(kindName, "deployment") {
			for _, rs := range owned {
				pods, perr := h.k8sCache.GetResourcesByOwner(clusterID, "replicaset", ns, rs.GetName())
				if perr != nil {
					http.Error(w, "read the owned pods: "+perr.Error(), http.StatusInternalServerError)
					return
				}
				owned = append(owned, pods...)
			}
		}
		current, measured = workloadMetricsTotals(owned, pmItems)
	}
	if measured {
		resp.Source = "metrics.k8s.io"
		resp.Current = current
		resp.Series = append(resp.Series, current)
	}

	writeJSON(w, http.StatusOK, resp)
}

// workloadMetricsTotals sums the figures of the Pods among owned. podCount is
// the number of Pods, measuredPods the number of those the sum covers; the
// timestamp is the oldest of theirs. Returns false when no Pod has a figure.
func workloadMetricsTotals(owned, pmItems []*unstructured.Unstructured) (map[string]any, bool) {
	var totalCPU, totalMem int64
	pods, measuredPods, oldest := 0, 0, ""
	seen := map[string]bool{}
	for _, p := range owned {
		key := p.GetNamespace() + "/" + p.GetName()
		if p.GetKind() != "Pod" || seen[key] {
			continue
		}
		seen[key] = true
		pods++
		totals, ok := podMetricsTotals(findPodMetrics(pmItems, p.GetNamespace(), p.GetName()))
		if !ok {
			continue
		}
		measuredPods++
		totalCPU += totals["cpuMilli"].(int64)
		totalMem += totals["memBytes"].(int64)
		// RFC 3339 in UTC, as the metrics API writes it, sorts as text.
		if ts, _ := totals["timestamp"].(string); ts != "" && (oldest == "" || ts < oldest) {
			oldest = ts
		}
	}
	if measuredPods == 0 {
		return nil, false
	}
	out := metricsFrame(totalCPU, totalMem, oldest)
	out["podCount"] = pods
	out["measuredPods"] = measuredPods
	return out, true
}

// metricsFrame is one sample: the figures, the same as Kubernetes quantities,
// and the time of the measurement when its source gave one.
func metricsFrame(cpuMilli, memBytes int64, timestamp string) map[string]any {
	out := map[string]any{
		"cpuMilli": cpuMilli,
		"memBytes": memBytes,
		"cpu":      formatCPUMilli(cpuMilli),
		"memory":   formatMemBytes(memBytes),
	}
	if timestamp != "" {
		out["timestamp"] = timestamp
	}
	return out
}

// findPodMetrics finds the PodMetrics matching (ns, name) in the
// indexer slice. PodMetrics objects mirror the Pod's metadata so a
// straightforward (namespace, name) match works.
func findPodMetrics(items []*unstructured.Unstructured, ns, name string) *unstructured.Unstructured {
	for _, it := range items {
		if it.GetName() == name && it.GetNamespace() == ns {
			return it
		}
	}
	return nil
}

// podMetricsTotals sums per-container CPU + memory from a PodMetrics
// object into a metricsFrame. Returns false when there is no object or it
// carries no CPU or no memory figure: that is not a usage of zero.
//
// PodMetrics shape (metrics.k8s.io/v1beta1):
//
//	{
//	  containers: [
//	    { name: "...", usage: { cpu: "12m", memory: "256Mi" } },
//	  ],
//	  timestamp: "...",
//	  window: "30s",
//	}
func podMetricsTotals(pm *unstructured.Unstructured) (map[string]any, bool) {
	if pm == nil {
		return nil, false
	}
	containers, _, _ := unstructured.NestedSlice(pm.Object, "containers")
	var totalCPU, totalMem int64
	hasCPU, hasMem := false, false
	for _, c := range containers {
		cm, _ := c.(map[string]any)
		usage, _ := cm["usage"].(map[string]any)
		if cpu, ok := usage["cpu"].(string); ok {
			totalCPU += parseCPUMilli(cpu)
			hasCPU = true
		}
		if mem, ok := usage["memory"].(string); ok {
			totalMem += parseMemBytes(mem)
			hasMem = true
		}
	}
	if !hasCPU || !hasMem {
		return nil, false
	}
	ts, _, _ := unstructured.NestedString(pm.Object, "timestamp")
	return metricsFrame(totalCPU, totalMem, ts), true
}

// formatCPUMilli formats a milliCPU integer back into the canonical
// Kubernetes quantity string (`123m`). Used by podMetricsTotals to
// emit the `cpu` key in the response payload.
func formatCPUMilli(v int64) string {
	return fmt.Sprintf("%dm", v)
}

// formatMemBytes formats a byte count into a kubectl-style binary
// quantity (`256Mi`, `1Gi`). Snaps to the nearest power-of-two suffix
// at or below the value; falls back to bare bytes when smaller than
// 1Ki.
func formatMemBytes(v int64) string {
	if v < (1 << 10) {
		return fmt.Sprintf("%d", v)
	}
	for _, s := range []struct {
		suffix string
		mult   int64
	}{
		{"Ti", 1 << 40},
		{"Gi", 1 << 30},
		{"Mi", 1 << 20},
		{"Ki", 1 << 10},
	} {
		if v >= s.mult {
			return fmt.Sprintf("%d%s", v/s.mult, s.suffix)
		}
	}
	return fmt.Sprintf("%d", v)
}

// parseCPUMilli parses a Kubernetes CPU quantity into milliCPU.
// Supports the common shapes ("12m", "0.5", "2", "100n").
func parseCPUMilli(s string) int64 {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0
	}
	if strings.HasSuffix(s, "n") {
		// nanoCPU → milliCPU = / 1_000_000
		v := parseInt64(strings.TrimSuffix(s, "n"))
		return v / 1_000_000
	}
	if strings.HasSuffix(s, "u") {
		v := parseInt64(strings.TrimSuffix(s, "u"))
		return v / 1_000
	}
	if strings.HasSuffix(s, "m") {
		return parseInt64(strings.TrimSuffix(s, "m"))
	}
	// Whole or fractional cores → multiply by 1000.
	if v, err := parseFloat64(s); err == nil {
		return int64(v * 1000)
	}
	return 0
}

// parseMemBytes parses a Kubernetes memory quantity into bytes.
// Supports binary (Ki, Mi, Gi, Ti) and decimal (k, M, G, T) suffixes.
func parseMemBytes(s string) int64 {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0
	}
	mult := int64(1)
	for suffix, m := range map[string]int64{
		"Ki": 1 << 10, "Mi": 1 << 20, "Gi": 1 << 30, "Ti": 1 << 40,
		"k": 1000, "M": 1_000_000, "G": 1_000_000_000, "T": 1_000_000_000_000,
	} {
		if strings.HasSuffix(s, suffix) {
			s = strings.TrimSuffix(s, suffix)
			mult = m
			break
		}
	}
	v := parseInt64(s)
	return v * mult
}

func parseInt64(s string) int64 {
	v := int64(0)
	for _, ch := range s {
		if ch < '0' || ch > '9' {
			return v
		}
		v = v*10 + int64(ch-'0')
	}
	return v
}

func parseFloat64(s string) (float64, error) {
	// Tiny float parser sufficient for K8s quantities like "0.5" / "2".
	parts := strings.SplitN(s, ".", 2)
	intPart := float64(parseInt64(parts[0]))
	if len(parts) == 1 {
		return intPart, nil
	}
	fracStr := parts[1]
	frac := float64(parseInt64(fracStr))
	denom := float64(1)
	for range fracStr {
		denom *= 10
	}
	return intPart + frac/denom, nil
}
