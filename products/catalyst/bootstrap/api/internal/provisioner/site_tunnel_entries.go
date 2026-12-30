package provisioner

import (
	"encoding/json"
	"strings"
)

// RegistryEntry is one region of the merged network registry, in the
// contract's field names (PROVIDER-INTERFACE.md, regions[]), with the provider
// group of the request region whose code it carries. The parent's wiring
// takes it over in its own shape; this package does not import the wiring.
type RegistryEntry struct {
	Group        string              `json:"-"` // provider group; empty when the code names no region of the request
	Code         string              `json:"code"`
	ClusterName  string              `json:"clusterName"`
	ClusterID    int                 `json:"clusterID,omitempty"` // 0: the pack publishes no id for the region
	NodeCIDR     string              `json:"nodeCIDR"`
	PodCIDR      string              `json:"podCIDR"`
	MeshEndpoint RegistryEndpoint    `json:"meshEndpoint"`
	SiteTunnel   *RegistrySiteTunnel `json:"siteTunnel"` // nil: the pack declares no site tunnel for the region
}

// RegistryEndpoint is the port of a region's mesh endpoint.
type RegistryEndpoint struct {
	Port int `json:"port"`
}

// RegistrySiteTunnel is a region's siteTunnel values exactly as the pack
// outputs them.
type RegistrySiteTunnel struct {
	Endpoint       string `json:"endpoint"`
	Port           int    `json:"port"`
	GatewayAddress string `json:"gatewayAddress"`
	TunnelAddress  string `json:"tunnelAddress"`
}

// RegistryEntries is the hand-over to the parent's site tunnel: one entry per
// region of the network registry the engine merged from every provider
// group's outputs (r.NetworkRegistry), with the group of the request region
// whose code it carries. A deployment of one provider, a nil result or an
// empty or unreadable registry gives nil: the parent then wires no tunnel. A
// registry region whose code names no region of the request has no group, so
// it takes no part in a tunnel.
func (r *Result) RegistryEntries(req Request) []RegistryEntry {
	groups := ProviderGroups(&req)
	if r == nil || len(groups) < 2 || strings.TrimSpace(r.NetworkRegistry) == "" {
		return nil
	}
	var reg struct {
		Regions []RegistryEntry `json:"regions"`
	}
	if err := json.Unmarshal([]byte(r.NetworkRegistry), &reg); err != nil {
		return nil
	}
	groupOf := map[string]string{}
	for _, g := range groups {
		for _, i := range g.RegionIdx {
			if i >= 0 && i < len(req.Regions) {
				groupOf[strings.TrimSpace(regionCode(req.Regions[i]))] = g.Provider
			}
		}
	}
	entries := make([]RegistryEntry, 0, len(reg.Regions))
	for _, e := range reg.Regions {
		e.Group = groupOf[strings.TrimSpace(e.Code)]
		entries = append(entries, e)
	}
	return entries
}

// SiteTunnelGap says why the parent wires no site tunnel between the provider
// groups of req, empty when nothing is missing or req has one group: the
// registry is absent or unreadable, or a group publishes no site tunnel.
func (r *Result) SiteTunnelGap(req Request) string {
	groups := ProviderGroups(&req)
	if len(groups) < 2 {
		return ""
	}
	if r == nil || strings.TrimSpace(r.NetworkRegistry) == "" {
		return "the deployment holds no network registry"
	}
	entries := r.RegistryEntries(req)
	if len(entries) == 0 {
		return "the network registry names no region or cannot be read"
	}
	with := map[string]bool{}
	for _, e := range entries {
		with[e.Group] = with[e.Group] || e.SiteTunnel != nil
	}
	for _, g := range groups {
		if !with[g.Provider] {
			return "the provider group " + g.Provider + " publishes no site tunnel for a region of the request"
		}
	}
	return ""
}

// EntryOfRegion is the entry of entries whose code is the code of the request
// region rs (its Code, else its cloud region), the one the pack of rs's group
// published for it. false when no entry carries that code.
func EntryOfRegion(entries []RegistryEntry, rs RegionSpec) (RegistryEntry, bool) {
	code := strings.TrimSpace(regionCode(rs))
	for _, e := range entries {
		if code != "" && strings.TrimSpace(e.Code) == code {
			return e, true
		}
	}
	return RegistryEntry{}, false
}
