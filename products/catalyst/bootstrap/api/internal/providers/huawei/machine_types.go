package huawei

import "github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"

var _ providers.MachineTyper = (*Provider)(nil)

// MachineTypes implements providers.MachineTyper.
func (p *Provider) MachineTypes() []string {
	return []string{"huaweicloud_cce_node_pool", "huaweicloud_compute_instance"}
}
