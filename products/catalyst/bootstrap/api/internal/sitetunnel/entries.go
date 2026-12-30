package sitetunnel

import "github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/provisioner"

// EntriesOf takes the engine's registry entries over in the site tunnel's
// shape. The conversion lives here, beside the wiring, so the engine package
// does not import the wiring package (the provider-identity binary builds from
// the engine package alone). No entries (a deployment of one provider, or no
// registry recorded yet) give none, so the wiring makes no call.
func EntriesOf(regs []provisioner.RegistryEntry) []Entry {
	if regs == nil {
		return nil
	}
	out := make([]Entry, 0, len(regs))
	for _, r := range regs {
		e := Entry{Group: r.Group, ClusterName: r.ClusterName, NodeCIDR: r.NodeCIDR, PodCIDR: r.PodCIDR, MeshPort: r.MeshEndpoint.Port}
		if t := r.SiteTunnel; t != nil {
			e.SiteTunnel = &Tunnel{Endpoint: t.Endpoint, GatewayAddress: t.GatewayAddress, TunnelAddress: t.TunnelAddress, ListenPort: t.Port}
		}
		out = append(out, e)
	}
	return out
}
