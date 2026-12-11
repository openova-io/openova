// front_door.go — the FrontDoorReconciler of the Huawei adapter.
//
// The cloud controller that runs inside a Sovereign calls ReconcileFrontDoor
// once per door on every change of the node set: it converges the members of
// the door's load balancer pools to the nodes it lists, at the host ports of
// the gateway (gateway 443/80, console 8443/8080; never a node port).
package huawei

import (
	"context"
	"fmt"
	"maps"
	"strings"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"
)

var _ providers.FrontDoorReconciler = (*Provider)(nil)

// ReconcileFrontDoor converges the pools of the door's load balancer to
// in.PrimaryIPs and in.PeerIPs. It is strict: a load balancer that is absent
// is an error wrapping providers.ErrNoFrontDoor, and a failed pool, member or
// health monitor call, or a load balancer with no pool of the door, fails the
// call after the other pools ran. With in.PeerIPs nil the sweep keeps the
// cross-VPC members, which are the nodes of the other regions.
// in.CloudRegion, when set, is the region of the call; in.Creds is not changed.
func (p *Provider) ReconcileFrontDoor(ctx context.Context, in providers.FrontDoorInput) (int, error) {
	var elbSuffix, httpsSuffix, httpSuffix string
	switch in.Door {
	case "gateway":
		elbSuffix, httpsSuffix, httpSuffix = gatewayELBNameSuffix, gatewayPoolHTTPSSuffix, gatewayPoolHTTPSuffix
	case "console":
		elbSuffix, httpsSuffix, httpSuffix = consoleELBNameSuffix, consolePoolHTTPSSuffix, consolePoolHTTPSuffix
	default:
		return 0, fmt.Errorf("front door %q is not gateway or console", in.Door)
	}
	creds := in.Creds
	if region := strings.TrimSpace(in.CloudRegion); region != "" {
		raw := maps.Clone(in.Creds.Raw)
		if raw == nil {
			raw = map[string]string{}
		}
		raw["region"] = region
		creds = providers.ProviderCreds{Raw: raw}
	}
	mode := elbMode{absentIsError: true, keepPeerMembers: in.PeerIPs == nil, strict: true}
	return p.reconcileELBMembers(ctx, creds, in.SovereignFQDN, elbSuffix, httpsSuffix, httpSuffix,
		in.PrimaryIPs, in.PeerIPs, in.HTTPSPort, in.HTTPPort, in.SweepStale, mode, in.Progress)
}
