// nodes.go: providers.NodeCounter of this adapter.

package aws

import "github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"

var _ providers.NodeCounter = (*Provider)(nil)

// RegionNodes implements providers.NodeCounter: the module builds one
// control-plane machine in a region that names its size, and exactly the
// workers asked for, so none stays none.
func (p *Provider) RegionNodes(code, controlPlaneSize string, workers int) (string, int) {
	if controlPlaneSize != "" {
		workers++
	}
	return p.RegionLabel(code, ""), workers
}
