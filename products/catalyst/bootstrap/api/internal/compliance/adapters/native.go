package adapters

import "github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/compliance"

// NativeReports lists the benchmark reports of the cluster as the native
// frameworks of route R15 read them (CMP-121): per report its controls with
// their result, a control the scanner gave no count not measured. It is the
// reader the API gives the read model (compliance.ReadModel.BenchmarksFrom).
func (b Benchmark) NativeReports(cluster string) ([]compliance.NativeReport, error) {
	reports, err := b.Reports(cluster)
	if err != nil {
		return nil, err
	}
	out := make([]compliance.NativeReport, 0, len(reports))
	for _, r := range reports {
		n := compliance.NativeReport{Name: r.Name, Measured: r.Measured}
		for _, c := range r.Controls {
			n.Controls = append(n.Controls, compliance.NativeControl{ID: c.ID, Title: c.Name, Result: c.Result})
		}
		out = append(out, n)
	}
	return out, nil
}
