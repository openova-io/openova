// nodepool.go — the node pool template of this pack (SOV-710): the limits of
// a worker pool the sovereign-admin adds or scales by a commit. They are the
// validations of the variables flavor and replicas of the module
// infra/providers/local/day2/nodepool.
package local

import "github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"

var _ providers.NodePoolTemplate = (*Provider)(nil)

// poolFlavors are the flavors of the pack's profile the module accepts.
var poolFlavors = []string{"small", "medium"}

// maxPoolReplicas: the pack gives a pool one block of 16 addresses of its
// region's subnet.
const maxPoolReplicas = 16

// NodePoolLimits: small or medium, up to 16 nodes.
func (*Provider) NodePoolLimits() providers.NodePoolLimits {
	return providers.NodePoolLimits{
		Flavors:     append([]string(nil), poolFlavors...),
		FlavorRule:  "small or medium",
		MaxReplicas: maxPoolReplicas,
	}
}
