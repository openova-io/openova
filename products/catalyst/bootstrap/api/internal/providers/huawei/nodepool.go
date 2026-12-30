// nodepool.go — the node pool template of this pack (SOV-710): the limits of
// a worker pool the sovereign-admin adds or scales by a commit. They are the
// validations of the variables flavor and replicas of the module
// infra/providers/huawei/day2/nodepool.
package huawei

import (
	"regexp"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"
)

var _ providers.NodePoolTemplate = (*Provider)(nil)

// poolFlavor is the shape of a flavor identifier of the cloud: lower-case
// letters and digits in dot-separated parts, such as m7n.xlarge.8.
var poolFlavor = regexp.MustCompile(`^[a-z0-9]+(\.[a-z0-9]+)+$`)

// NodePoolLimits: any flavor identifier of the cloud, up to the bound of the
// NodePool definition.
func (*Provider) NodePoolLimits() providers.NodePoolLimits {
	return providers.NodePoolLimits{
		FlavorRule:    "a flavor of the cloud, such as m7n.xlarge.8",
		FlavorPattern: poolFlavor,
		MaxReplicas:   providers.MaxNodePoolReplicas,
	}
}
