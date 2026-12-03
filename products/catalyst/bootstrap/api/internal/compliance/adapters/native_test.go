package adapters

import (
	"reflect"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/compliance"
)

// TestNativeReports: the benchmark reports reach route R15 with each control's
// id, title and result; a control with no count is not measured, never a pass;
// a report with no summary is not measured; a store that cannot list gives its
// error, not an empty list (CMP-121).
func TestNativeReports(t *testing.T) {
	cis := &unstructured.Unstructured{Object: map[string]any{"metadata": map[string]any{"name": "k8s-cis-1.23"},
		"status": map[string]any{"summaryReport": map[string]any{"controlCheck": []any{
			map[string]any{"id": "5.1.1", "name": "Minimize the cluster-admin role", "severity": "HIGH", "totalFail": int64(2)},
			map[string]any{"id": "5.2.2", "name": "No privileged containers", "severity": "HIGH", "totalFail": int64(0)},
			map[string]any{"id": "5.4.1", "name": "Prefer secrets as files", "severity": "MEDIUM"}}}}}}
	pss := &unstructured.Unstructured{Object: map[string]any{"metadata": map[string]any{"name": "k8s-pss-restricted-0.1"}}}
	got, err := Benchmark{Store: store{kindClusterComplianceReport: {pss, cis}}}.NativeReports("c")
	want := []compliance.NativeReport{
		{Name: "k8s-cis-1.23", Measured: true, Controls: []compliance.NativeControl{
			{ID: "5.1.1", Title: "Minimize the cluster-admin role", Result: compliance.Fail},
			{ID: "5.2.2", Title: "No privileged containers", Result: compliance.Pass},
			{ID: "5.4.1", Title: "Prefer secrets as files", Result: compliance.NotMeasured}}},
		{Name: "k8s-pss-restricted-0.1", Measured: false},
	}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("native reports %+v %v, want %+v", got, err, want)
	}
	if got, err := (Benchmark{Store: store{}}).NativeReports("c"); err == nil || got != nil {
		t.Fatalf("a store without the kind: %v %v, want its error", got, err)
	}
}
