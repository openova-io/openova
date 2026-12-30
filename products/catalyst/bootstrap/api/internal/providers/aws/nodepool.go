// nodepool.go — the node pool template of this pack (CLD-203): the limits of
// a worker pool the sovereign-admin adds or scales by a commit. They are the
// validations of the variables flavor and replicas of the module
// infra/providers/aws/day2/nodepool.
package aws

import (
	"regexp"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"
)

var _ providers.NodePoolTemplate = (*Provider)(nil)

// poolFlavor is the shape of an EC2 instance type: a family of lower-case
// letters, digits and dashes, a dot, then a size, such as m7i.xlarge or
// u-6tb1.metal. A flavor of another cloud, such as m7n.xlarge.8, is not one.
var poolFlavor = regexp.MustCompile(`^[a-z][a-z0-9-]*\.[a-z0-9]+$`)

// NodePoolLimits: any EC2 instance type, up to the bound of the NodePool
// definition.
func (*Provider) NodePoolLimits() providers.NodePoolLimits {
	return providers.NodePoolLimits{
		FlavorRule:    "an EC2 instance type, such as m7i.xlarge",
		FlavorPattern: poolFlavor,
		MaxReplicas:   providers.MaxNodePoolReplicas,
	}
}
