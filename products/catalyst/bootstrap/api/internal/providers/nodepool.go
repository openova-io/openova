// nodepool.go — the optional capability NodePoolTemplate: the limits of a
// worker pool that a Sovereign's sovereign-admin adds or scales by a commit
// (SOV-710). Each pack that offers a node pool template states its own
// limits in its own folder; the pool routes ask the registry by the
// deployment's pack and know no pack's name.
package providers

import "regexp"

// MaxNodePoolReplicas is the bound of the NodePool definition: no pack lets a
// pool hold more nodes than this.
const MaxNodePoolReplicas = 100

// MaxNodePoolFlavorLength is the bound of spec.flavor in the NodePool
// definition: a longer flavor would be committed and then refused by the API
// server.
const MaxNodePoolFlavorLength = 63

// NodePoolTemplate is an optional capability: the pack renders a node pool
// from a file of the fleet repository. A caller reaches it with
// As[NodePoolTemplate](name); a pack without it offers no node pool template.
type NodePoolTemplate interface {
	NodePoolLimits() NodePoolLimits
}

// NodePoolLimits are the values a pool file may hold on one pack.
type NodePoolLimits struct {
	// Flavors, when not empty, is the full list of flavors the pack offers.
	Flavors []string
	// FlavorRule says in words which flavor the pack accepts.
	FlavorRule string
	// FlavorPattern judges a flavor when Flavors is empty.
	FlavorPattern *regexp.Regexp
	// MaxReplicas is the largest node count of one pool.
	MaxReplicas int
}

// AcceptsFlavor reports whether the pack offers flavor f: one of Flavors
// when the list is set, else a match of FlavorPattern of at most
// MaxNodePoolFlavorLength characters. A limit with neither accepts no flavor.
func (l NodePoolLimits) AcceptsFlavor(f string) bool {
	if len(l.Flavors) > 0 {
		for _, v := range l.Flavors {
			if v == f {
				return true
			}
		}
		return false
	}
	return len(f) <= MaxNodePoolFlavorLength && l.FlavorPattern != nil && l.FlavorPattern.MatchString(f)
}
