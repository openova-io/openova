// Package treemap answers the two treemaps of the console: what one Sovereign's
// clusters run and what it uses, and the Sovereigns of the fleet.
package treemap

import (
	"context"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/clusterscope"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"
)

// API is what the treemaps need of the installation.
type API struct {
	clusterscope.Scope
	// Regions gives the declared regions and the domain of a deployment, and
	// whether the deployment is known.
	Regions func(depID string) (regions []provisioner.RegionSpec, fqdn string, known bool)
	// Sovereigns lists the Sovereigns of the fleet.
	Sovereigns func(ctx context.Context) []Sovereign
}

// Sovereign is what the fleet's treemap shows of one Sovereign.
type Sovereign struct {
	ID, FQDN  string
	Health    string // green | yellow | red | unknown
	CreatedAt string // RFC 3339, empty when unknown
}
