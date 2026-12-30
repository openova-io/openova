package provisioner

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/netip"
	"sort"
	"strings"
)

// mergeGroupOutputs merges the outputs of the provider groups of one deployment
// into the one set of outputs its callers read (resultFrom): subs[i] is the
// request of group i and outs[i] its outputs, in the order of provisioning.
//
// The primary, the load balancer and the console address are the first
// group's: the first group holds the first region, the Sovereign's control
// plane. The per-region control-plane addresses and edge addresses are the
// union of the groups', each group's keys read against its own regions
// (normalisePerRegionKeys); a region published by two groups is refused. The
// network registry is one document: the regions of every group in order, the
// smallest mtu, the region separation of the joined regions, the other fields
// of the first group (mergeRegistries).
func mergeGroupOutputs(subs []Request, outs []*tofuOutputs) (*tofuOutputs, error) {
	if len(outs) == 0 || len(outs) != len(subs) {
		return nil, fmt.Errorf("merge outputs: %d sets of outputs for %d provider groups", len(outs), len(subs))
	}
	for i, o := range outs {
		if o == nil {
			return nil, fmt.Errorf("merge outputs: %s published no outputs", groupName(i, subs[i]))
		}
	}
	merged := &tofuOutputs{
		ControlPlaneIP:        outs[0].ControlPlaneIP,
		LoadBalancerIP:        outs[0].LoadBalancerIP,
		ConsoleLoadBalancerIP: outs[0].ConsoleLoadBalancerIP,
	}
	for i, o := range outs {
		perRegion, err := unionByRegion(merged.ControlPlaneIPsPerRegion, normalisePerRegionKeys(subs[i].Regions, o.ControlPlaneIPsPerRegion))
		if err != nil {
			return nil, fmt.Errorf("merge outputs: control-plane addresses of %s: %w", groupName(i, subs[i]), err)
		}
		merged.ControlPlaneIPsPerRegion = perRegion
		edges, err := unionByRegion(merged.EdgeAddresses, o.EdgeAddresses)
		if err != nil {
			return nil, fmt.Errorf("merge outputs: edge addresses of %s: %w", groupName(i, subs[i]), err)
		}
		merged.EdgeAddresses = edges
	}
	registry, err := mergeRegistries(subs, outs)
	if err != nil {
		return nil, err
	}
	merged.NetworkRegistry = registry
	return merged, nil
}

// unionByRegion adds the entries of add to into and returns it; a region
// already in into is refused. A nil add leaves into as it is (nil stays nil,
// so a deployment whose modules publish no such output reads as before).
func unionByRegion(into, add map[string]string) (map[string]string, error) {
	if add == nil {
		return into, nil
	}
	if into == nil {
		into = make(map[string]string, len(add))
	}
	for region, address := range add {
		if _, dup := into[region]; dup {
			return nil, fmt.Errorf("region %q is published by two provider groups", region)
		}
		into[region] = address
	}
	return into, nil
}

// groupName names provider group i of a deployment in an error: its position,
// its provider and the codes of its regions.
func groupName(i int, sub Request) string {
	return fmt.Sprintf("provider group %d (%s, regions %v)", i, sub.Provider, regionCodes(sub.Regions))
}

// regionCodes returns the codes of regions, in order (regionCode).
func regionCodes(regions []RegionSpec) []string {
	codes := make([]string, 0, len(regions))
	for _, r := range regions {
		if code := strings.TrimSpace(regionCode(r)); code != "" {
			codes = append(codes, code)
		}
	}
	return codes
}

// decodeRegistry decodes the network registry a module publishes (its output
// network_registry, a JSON document), numbers kept as written.
func decodeRegistry(registry string) (map[string]any, error) {
	dec := json.NewDecoder(bytes.NewReader([]byte(registry)))
	dec.UseNumber()
	doc := map[string]any{}
	if err := dec.Decode(&doc); err != nil {
		return nil, fmt.Errorf("network registry is not a JSON document: %w", err)
	}
	return doc, nil
}

// regionsOf returns the region entries of a network registry: its list
// "regions", one entry per region of the module that published it.
func regionsOf(registry string) ([]any, error) {
	doc, err := decodeRegistry(registry)
	if err != nil {
		return nil, err
	}
	return registryRegions(doc)
}

// registryRegions returns the list "regions" of a decoded network registry.
func registryRegions(doc map[string]any) ([]any, error) {
	raw, ok := doc["regions"]
	if !ok {
		return nil, fmt.Errorf("network registry has no regions")
	}
	regions, ok := raw.([]any)
	if !ok {
		return nil, fmt.Errorf("network registry: regions is not a list")
	}
	return regions, nil
}

// mergeRegistries merges the network registries of the groups into one: the
// first group's document, with the regions of every group in order, the
// smallest mtu of them and the separation of the joined regions
// (RegionSeparation). A group that published no registry is refused: the
// groups of a deployment of several providers join through it.
func mergeRegistries(subs []Request, outs []*tofuOutputs) (string, error) {
	var merged map[string]any
	var regions []any
	var mtu json.Number
	for i, o := range outs {
		if strings.TrimSpace(o.NetworkRegistry) == "" {
			return "", fmt.Errorf("merge outputs: %s published no network registry; the groups of a deployment of several providers join through it", groupName(i, subs[i]))
		}
		doc, err := decodeRegistry(o.NetworkRegistry)
		if err != nil {
			return "", fmt.Errorf("merge outputs: %s: %w", groupName(i, subs[i]), err)
		}
		rs, err := registryRegions(doc)
		if err != nil {
			return "", fmt.Errorf("merge outputs: %s: %w", groupName(i, subs[i]), err)
		}
		regions = append(regions, rs...)
		if m, ok := doc["mtu"].(json.Number); ok && (mtu == "" || numberLess(m, mtu)) {
			mtu = m
		}
		if i == 0 {
			merged = doc
		}
	}
	merged["regions"] = regions
	merged["regionSeparation"] = RegionSeparation(regions)
	if mtu != "" {
		merged["mtu"] = mtu
	}
	if err := checkMergedRegistry(merged); err != nil {
		return "", fmt.Errorf("merge outputs: the merged network registry: %w", err)
	}
	out, err := json.Marshal(merged)
	if err != nil {
		return "", fmt.Errorf("merge outputs: encode the merged network registry: %w", err)
	}
	return string(out), nil
}

// RegionSeparation is the network registry's regionSeparation of its region
// entries, by the rule of infra/providers/PROVIDER-INTERFACE.md: "site" when
// every region has a cloudRegion of its own, "zone" when every region has a
// (cloudRegion, az) pair of its own, "none" otherwise and for fewer than two
// regions. One pair of regions in one zone makes the whole document "none":
// the value promises what holds for every two regions.
//
// The value follows from the regions alone, so every merge of the registries
// of provider groups computes it from the joined regions: a module sees only
// the regions of its own provider, and one that holds one region says "none".
func RegionSeparation(regions []any) string {
	clouds, zones := map[string]bool{}, map[[2]string]bool{}
	for _, raw := range regions {
		region, _ := raw.(map[string]any)
		cloud, _ := region["cloudRegion"].(string)
		az, _ := region["az"].(string)
		clouds[cloud] = true
		zones[[2]string{cloud, az}] = true
	}
	switch n := len(regions); {
	case n < 2:
		return "none"
	case len(clouds) == n:
		return "site"
	case len(zones) == n:
		return "zone"
	}
	return "none"
}

// numberLess reports a < b for two JSON integers; a value that is not an
// integer is never less.
func numberLess(a, b json.Number) bool {
	x, errA := a.Int64()
	y, errB := b.Int64()
	return errA == nil && errB == nil && x < y
}

// checkMergedRegistry checks the rules of the network registry that the
// merge of two groups' registries can break and no single module can see:
// every cluster ID and cluster name once, no two node, pod or service ranges
// overlapping, every pod range inside the pod supernet and no node or service
// range in it, and a mesh endpoint on every region of a Sovereign of more
// than one region. The same rules as scripts/check-network-registry.py.
func checkMergedRegistry(doc map[string]any) error {
	regions, err := registryRegions(doc)
	if err != nil {
		return err
	}
	ids := map[string]string{}
	names := map[string]string{}
	type ranged struct {
		code, field string
		prefix      netip.Prefix
	}
	var ranges []ranged
	var problems []string
	for i, raw := range regions {
		entry, ok := raw.(map[string]any)
		if !ok {
			return fmt.Errorf("region entry %d is not an object", i)
		}
		code := fmt.Sprint(entry["code"])
		if id := fmt.Sprint(entry["clusterID"]); entry["clusterID"] != nil {
			if other, dup := ids[id]; dup {
				problems = append(problems, fmt.Sprintf("cluster ID %s is held by regions %q and %q", id, other, code))
			}
			ids[id] = code
		}
		if name, ok := entry["clusterName"].(string); ok && name != "" {
			if other, dup := names[name]; dup {
				problems = append(problems, fmt.Sprintf("cluster name %q is held by regions %q and %q", name, other, code))
			}
			names[name] = code
		}
		for _, field := range []string{"nodeCIDR", "podCIDR", "serviceCIDR"} {
			s, ok := entry[field].(string)
			if !ok || s == "" {
				continue
			}
			p, err := netip.ParsePrefix(s)
			if err != nil {
				problems = append(problems, fmt.Sprintf("region %q: %s %q is not a range", code, field, s))
				continue
			}
			ranges = append(ranges, ranged{code: code, field: field, prefix: p.Masked()})
		}
		if len(regions) > 1 {
			if _, ok := entry["meshEndpoint"].(map[string]any); !ok {
				problems = append(problems, fmt.Sprintf("region %q has no mesh endpoint, and the Sovereign has %d regions", code, len(regions)))
			}
		}
	}
	for i := range ranges {
		for j := i + 1; j < len(ranges); j++ {
			if ranges[i].prefix.Overlaps(ranges[j].prefix) {
				problems = append(problems, fmt.Sprintf("%s %s of region %q overlaps %s %s of region %q",
					ranges[i].field, ranges[i].prefix, ranges[i].code, ranges[j].field, ranges[j].prefix, ranges[j].code))
			}
		}
	}
	if s, ok := doc["podSupernet"].(string); ok && s != "" {
		supernet, err := netip.ParsePrefix(s)
		if err != nil {
			problems = append(problems, fmt.Sprintf("podSupernet %q is not a range", s))
		} else {
			supernet = supernet.Masked()
			for _, r := range ranges {
				inside := supernet.Bits() <= r.prefix.Bits() && supernet.Contains(r.prefix.Addr())
				switch {
				case r.field == "podCIDR" && !inside:
					problems = append(problems, fmt.Sprintf("podCIDR %s of region %q is outside podSupernet %s", r.prefix, r.code, supernet))
				case r.field != "podCIDR" && supernet.Overlaps(r.prefix):
					problems = append(problems, fmt.Sprintf("%s %s of region %q is inside podSupernet %s", r.field, r.prefix, r.code, supernet))
				}
			}
		}
	}
	if len(problems) > 0 {
		sort.Strings(problems)
		return fmt.Errorf("%s", strings.Join(problems, "; "))
	}
	return nil
}

// peerRegistry is the value of the variable peer_registry_json of a group: the
// region entries of the network registries of the OTHER groups, as one JSON
// list, each published address one IPv4 address. An edge address, an egress
// address or a mesh-endpoint address written as a single-address range is
// written as the address; a wider range is refused (a peer rule opens one
// address, never a range). No entries is "", the variable's default.
func peerRegistry(entries []any) (string, error) {
	if len(entries) == 0 {
		return "", nil
	}
	peers := make([]any, 0, len(entries))
	for i, raw := range entries {
		entry, ok := raw.(map[string]any)
		if !ok {
			return "", fmt.Errorf("peer registry: region entry %d is not an object", i)
		}
		peer, err := peerEntry(entry)
		if err != nil {
			return "", fmt.Errorf("peer registry: region %q: %w", fmt.Sprint(entry["code"]), err)
		}
		peers = append(peers, peer)
	}
	out, err := json.Marshal(peers)
	if err != nil {
		return "", fmt.Errorf("peer registry: %w", err)
	}
	return string(out), nil
}

// peerEntry copies one region entry with its published addresses each made
// one address (singleAddress); the entry it was given is not changed.
func peerEntry(entry map[string]any) (map[string]any, error) {
	peer := make(map[string]any, len(entry))
	for k, v := range entry {
		peer[k] = v
	}
	if s, ok := entry["edgeAddress"].(string); ok {
		a, err := singleAddress(s)
		if err != nil {
			return nil, fmt.Errorf("edgeAddress: %w", err)
		}
		peer["edgeAddress"] = a
	}
	if raw, ok := entry["egressAddresses"]; ok && raw != nil {
		list, err := singleAddresses(raw)
		if err != nil {
			return nil, fmt.Errorf("egressAddresses: %w", err)
		}
		peer["egressAddresses"] = list
	}
	if raw, ok := entry["meshEndpoint"]; ok && raw != nil {
		mesh, ok := raw.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("meshEndpoint is not an object")
		}
		copied := make(map[string]any, len(mesh))
		for k, v := range mesh {
			copied[k] = v
		}
		if ips, ok := mesh["ips"]; ok && ips != nil {
			list, err := singleAddresses(ips)
			if err != nil {
				return nil, fmt.Errorf("meshEndpoint.ips: %w", err)
			}
			copied["ips"] = list
		}
		peer["meshEndpoint"] = copied
	}
	return peer, nil
}

// singleAddresses makes each address of the list raw one address.
func singleAddresses(raw any) ([]any, error) {
	list, ok := raw.([]any)
	if !ok {
		return nil, fmt.Errorf("is not a list")
	}
	out := make([]any, 0, len(list))
	for _, v := range list {
		s, ok := v.(string)
		if !ok || strings.TrimSpace(s) == "" {
			return nil, fmt.Errorf("holds %v, not an address", v)
		}
		a, err := singleAddress(s)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, nil
}

// singleAddress returns s as one IPv4 address, the only form the module
// contract's peer_registry_json admits (infra/providers/_contract/contract.json
// and each module's validation: single IPv4 addresses, never a range): an
// address as it is, a /32 as its address. A wider range, an IPv6 address or a
// value that is not an address is refused. An empty s stays empty.
func singleAddress(s string) (string, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return "", nil
	}
	var a netip.Addr
	if strings.Contains(s, "/") {
		p, err := netip.ParsePrefix(s)
		if err != nil {
			return "", fmt.Errorf("%q is not an address", s)
		}
		if p.Bits() != p.Addr().BitLen() {
			return "", fmt.Errorf("%q is a range, not one address", s)
		}
		a = p.Addr()
	} else {
		parsed, err := netip.ParseAddr(s)
		if err != nil {
			return "", fmt.Errorf("%q is not an address", s)
		}
		a = parsed
	}
	if !a.Is4() {
		return "", fmt.Errorf("%q is not an IPv4 address", s)
	}
	return a.String(), nil
}
