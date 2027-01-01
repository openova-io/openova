// nodes.go: providers.NodeCounter of this adapter.

package huawei

import "github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"

var _ providers.NodeCounter = (*Provider)(nil)

const (
	// controlPlaneMachines is the default of the module's variable
	// huawei_control_plane_count.
	controlPlaneMachines = 1
	// workersWhenNone is the number of workers the module builds in a region
	// that asks for none.
	workersWhenNone = 3
)

// RegionNodes implements providers.NodeCounter: the module builds its
// control-plane machines in every region, whatever size the region names.
func (p *Provider) RegionNodes(code, _ string, workers int) (string, int) {
	if workers <= 0 {
		workers = workersWhenNone
	}
	return p.RegionLabel(code, ""), controlPlaneMachines + workers
}
