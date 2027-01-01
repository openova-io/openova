// metrics_unknown_test.go — CTL-617: a resource whose figures no
// source gave is "unavailable", never zero CPU and zero bytes measured now.
package clusterread

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func metricsObj(kind, name string, extra map[string]any) *unstructured.Unstructured {
	o := map[string]any{"kind": kind, "metadata": map[string]any{"namespace": "default", "name": name}}
	for k, v := range extra {
		o[k] = v
	}
	return &unstructured.Unstructured{Object: o}
}

func usageOf(cpu, memory string) []any {
	return []any{map[string]any{"name": "c", "usage": map[string]any{"cpu": cpu, "memory": memory}}}
}

func TestK8sResourceMetrics_WithoutPodMetricsNothingIsMeasured(t *testing.T) {
	t.Setenv("CATALYST_MIMIR_URL", "")
	rig := newResourceRig(t)
	defer rig.stop()
	for _, kind := range []string{"pod", "deployment", "replicaset", "configmap"} {
		rec := httptest.NewRecorder()
		rig.router().ServeHTTP(rec, httptest.NewRequest(http.MethodGet,
			"/api/v1/sovereigns/alpha/k8s/metrics/"+kind+"/default/wp", nil))
		var got metricsResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil || rec.Code != http.StatusOK {
			t.Fatalf("%s: %d %s (%v)", kind, rec.Code, rec.Body.String(), err)
		}
		if got.Source != "unavailable" || len(got.Current) != 0 || len(got.Series) != 0 {
			t.Errorf("%s: figures without a source: %s", kind, rec.Body.String())
		}
	}
}

func TestPodMetricsTotals_NoUsageIsNotZero(t *testing.T) {
	for name, pm := range map[string]*unstructured.Unstructured{
		"no object":     nil,
		"no containers": metricsObj("PodMetrics", "a", nil),
		"no usage":      metricsObj("PodMetrics", "a", map[string]any{"containers": []any{map[string]any{"name": "c"}}}),
	} {
		if out, ok := podMetricsTotals(pm); ok || out != nil {
			t.Errorf("%s: got %v, want not measured", name, out)
		}
	}
}

func TestWorkloadMetricsTotals_SaysHowManyPodsWereMeasured(t *testing.T) {
	owned := []*unstructured.Unstructured{
		metricsObj("ReplicaSet", "wp-1", nil), metricsObj("Pod", "a", nil), metricsObj("Pod", "b", nil), metricsObj("Pod", "c", nil),
	}
	if out, ok := workloadMetricsTotals(owned, nil); ok {
		t.Errorf("no PodMetrics: got %v, want not measured", out)
	}
	out, ok := workloadMetricsTotals(owned, []*unstructured.Unstructured{
		metricsObj("PodMetrics", "a", map[string]any{"containers": usageOf("10m", "1Mi"), "timestamp": "2026-01-01T00:00:20Z"}),
		metricsObj("PodMetrics", "b", map[string]any{"containers": usageOf("5m", "1Mi"), "timestamp": "2026-01-01T00:00:10Z"}),
	})
	if !ok || out["podCount"] != 3 || out["measuredPods"] != 2 || out["cpuMilli"] != int64(15) ||
		out["memBytes"] != int64(2<<20) || out["timestamp"] != "2026-01-01T00:00:10Z" {
		t.Errorf("got %v, want 15m and 2Mi over 2 of 3 pods at the older time", out)
	}
}
