// region_label.go: providers.RegionLabeler of this adapter.

package local

import "github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"

var _ providers.RegionLabeler = (*Provider)(nil)

// RegionLabel implements providers.RegionLabeler: the module labels a region
// by its code.
func (p *Provider) RegionLabel(code, _ string) string { return providers.RegionLabelOf("local", code) }
