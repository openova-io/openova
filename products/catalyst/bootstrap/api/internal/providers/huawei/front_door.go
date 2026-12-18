// front_door.go — the FrontDoorReconciler of the Huawei adapter.
//
// The cloud controller that runs inside a Sovereign calls ReconcileFrontDoor
// once per door on every change of the node set: it converges the members of
// the door's load balancer pools to the nodes it lists, at the host ports of
// the gateway (gateway 443/80 and dnsdist's 53 on its two name-server pools,
// console 8443/8080; never a node port).
package huawei

import (
	"context"
	"fmt"
	"maps"
	"net"
	"strings"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"
)

var _ providers.FrontDoorReconciler = (*Provider)(nil)

// ReconcileFrontDoor converges the pools of the door's load balancer in the
// caller's region to in.PrimaryIPs and in.PeerIPs. The load balancer and its
// pools are found by their exact names (frontDoorNames). It is strict: a load
// balancer that is absent is an error wrapping providers.ErrNoFrontDoor, and a
// failed pool, member or health monitor call, or a load balancer with no pool
// of the door, fails the call after the other pools ran. With in.PeerIPs
// empty the pools end with exactly in.PrimaryIPs; with in.PeerIPs nil the
// sweep keeps the cross-VPC members.
// in.CloudRegion, when set, is the region of the call; in.Creds is not changed.
func (p *Provider) ReconcileFrontDoor(ctx context.Context, in providers.FrontDoorInput) (int, error) {
	names, err := frontDoorNames(in.SovereignFQDN, in.DeploymentID, in.RegionKey, in.PrimaryRegionKey, in.Door)
	if err != nil {
		return 0, err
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
	if network := strings.TrimSpace(in.OwnNetwork); network != "" && in.PeerIPs == nil {
		_, own, err := net.ParseCIDR(network)
		if err != nil {
			return 0, fmt.Errorf("front door %q: the region's node network %q is not a CIDR: %w", in.Door, network, err)
		}
		mode.ownNetwork = own
	}
	return p.reconcileELBMembers(ctx, creds, in.SovereignFQDN, names,
		in.PrimaryIPs, in.PeerIPs, in.HTTPSPort, in.HTTPPort, in.DNSPort, in.SweepStale, mode, in.Progress)
}
