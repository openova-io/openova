package adapters

import (
	"errors"
	"sort"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/compliance"
)

// kindClusterComplianceReport is the informer kind of the scanner's benchmark reports.
const kindClusterComplianceReport = "clustercompliancereport"

// BenchmarkControl is one control of a benchmark report with its result:
// pass when the scanner counted no failure of it, fail when it counted one or
// more, not-measured when it gave no count (a control the scanner does not
// assess).
type BenchmarkControl struct {
	ID, Name, Severity string
	Result             compliance.Result
	Failures           int
}

// BenchmarkReport is one ClusterComplianceReport and its controls. Measured
// is false while the report has no summary of its controls
// (status.summaryReport.controlCheck): its controls are then not known, which
// never reads as every control passing.
type BenchmarkReport struct {
	Name     string
	Measured bool
	Controls []BenchmarkControl
}

// Benchmark reads the scanner's benchmark reports from the informer store:
// per report, the list of its controls with their result. It feeds no
// workload score: it is no compliance.Adapter and gives no finding; the
// native frameworks of the model (CMP-121) read it.
type Benchmark struct {
	Store compliance.Lister
}

// Reports returns every benchmark report of the cluster that the store holds,
// in name order; an error when the store cannot list them.
func (b Benchmark) Reports(cluster string) ([]BenchmarkReport, error) {
	if b.Store == nil {
		return nil, errors.New("benchmark reports: no informer store")
	}
	items, _, err := b.Store.List(cluster, kindClusterComplianceReport, nil)
	if err != nil {
		return nil, err
	}
	out := make([]BenchmarkReport, 0, len(items))
	for _, it := range items {
		out = append(out, BenchmarkOf(it))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// BenchmarkOf reads the controls of one benchmark report from its summary.
func BenchmarkOf(report *unstructured.Unstructured) BenchmarkReport {
	out := BenchmarkReport{Name: report.GetName()}
	items, _, _ := unstructured.NestedFieldNoCopy(report.Object, "status", "summaryReport", "controlCheck")
	list, measured := items.([]any)
	out.Measured = measured
	for _, it := range list {
		m, ok := it.(map[string]any)
		if !ok {
			continue
		}
		s := func(k string) string { v, _ := m[k].(string); return v }
		c := BenchmarkControl{ID: s("id"), Name: s("name"), Severity: strings.ToLower(s("severity")), Result: compliance.NotMeasured}
		var counted bool
		switch n := m["totalFail"].(type) {
		case int64:
			c.Failures, counted = int(n), true
		case int:
			c.Failures, counted = n, true
		case float64:
			c.Failures, counted = int(n), true
		}
		if counted && c.Failures == 0 {
			c.Result = compliance.Pass
		} else if counted {
			c.Result = compliance.Fail
		}
		out.Controls = append(out.Controls, c)
	}
	return out
}
