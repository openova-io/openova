// Package clusterregistry reads the cluster identifiers of a Blueprint
// topology (spec.topology.perTopology.<bcp>.placement.clusters[]) and of a
// placement target as a REGION: the identifier is the region's position in
// the placement (A = the first region, B = the second).
//
// An identifier is written as its region alone (`A`). The old form
// `<prefix>-<region>` (`rtz-A`), whose prefix (`mgmt`, `dmz` or `rtz`) names
// a retired tier, is still READ: an object stored before NET-227 stripped the
// prefix from the Blueprint data carries it. The prefix carries no meaning:
// no identifier is resolved through it and no release is placed by it.
//
// ADR-0015 D1: every per-region HelmRelease is committed to its OWN region's
// Git path and applied by that region's own Flux, so an identifier is always
// read in the region that applies it and never selects a kubeconfig.
//
// The package is pure data + pure functions: no K8s client, no I/O.
//
// Refs #3375 (DoD-4) · NET-223 · NET-227.
package clusterregistry

import (
	"fmt"
	"strings"
)

// legacyPrefixes are the retired tier names an identifier stored before
// NET-227 may still carry in front of its region letter.
var legacyPrefixes = []string{"mgmt", "dmz", "rtz"}

// releasePrefix is the prefix of the cluster half of the name a first install
// of a per-cluster HelmRelease gets (`<app>-rtz-a`): the controller wrote
// every identifier it derived as `rtz-<region>` before NET-227, and the
// per-Organization Blueprints named their clusters `rtz-A`/`rtz-B`.
// ReleaseToken puts it back in front of a bare region.
const releasePrefix = "rtz"

// Region is the region letter of a cluster identifier. "A" is the FIRST
// region of a placement, "B" is the SECOND region.
type Region string

const (
	// RegionA — the first region (primary in active-hot-standby rows).
	RegionA Region = "A"
	// RegionB — the second region (standby in active-hot-standby rows).
	RegionB Region = "B"
)

// KnownRegions is the LOCKED region set of a canonical identifier. A larger
// fleet would extend this with C/D… in a future ADR.
func KnownRegions() []Region { return []Region{RegionA, RegionB} }

// IsKnownRegion reports whether r is one of the canonical regions.
func IsKnownRegion(r Region) bool {
	switch r {
	case RegionA, RegionB:
		return true
	}
	return false
}

// ClusterID is a parsed cluster identifier: its region, nothing else.
type ClusterID struct {
	Region Region
}

// String renders the wire form: the region alone (e.g. "A"), the only form
// the identifier pattern of the Blueprint kind
// (products/catalyst/chart/crds/blueprint.yaml) admits since NET-227.
func (c ClusterID) String() string {
	return string(c.Region)
}

// Parse reads the region of a cluster identifier: `<region>`, or the old
// form `<prefix>-<region>` with a retired tier name as the prefix. The region
// is upper-cased on parse, so "rtz-b", "rtz-B" and "b" resolve identically.
//
// Returns an error for an unknown prefix, an unknown region or a malformed
// string — the caller surfaces this as Ready=False reason=Invalid (same shape
// as the topology resolver).
func Parse(id string) (ClusterID, error) {
	region, err := regionPart(id)
	if err != nil {
		return ClusterID{}, err
	}
	r := Region(region)
	if !IsKnownRegion(r) {
		return ClusterID{}, fmt.Errorf("clusterregistry: %q has unknown region %q (want one of %v)", strings.TrimSpace(id), r, KnownRegions())
	}
	return ClusterID{Region: r}, nil
}

// IsCanonical reports whether id parses to a known region.
func IsCanonical(id string) bool {
	_, err := Parse(id)
	return err == nil
}

// Position reads the region letter of id as a zero-based position (`A` = 0,
// `B` = 1, … `Z` = 25) — the position in a region registry that may hold more
// regions than KnownRegions. false when id is not `<letter>` or
// `<prefix>-<letter>`.
func Position(id string) (int, bool) {
	region, err := regionPart(id)
	if err != nil || len(region) != 1 || region[0] < 'A' || region[0] > 'Z' {
		return 0, false
	}
	return int(region[0] - 'A'), true
}

// ReleaseToken is the cluster half of the name a FIRST install of a
// per-cluster HelmRelease gets (render.HRNameFor composes `<app>-<token>`).
// A bare region letter, one upper-case letter as the identifier pattern writes
// it (`A`, the form the data takes since NET-227), gets the prefix `rtz-`
// back (`rtz-A`). Anything else — an identifier in the old prefixed form, as
// a stored object still carries it, or a cluster name outside the registry
// such as `x` — is returned unchanged. A release that already exists keeps
// the name it has, whatever this token says (render.FanoutInputs.Existing).
func ReleaseToken(id string) string {
	if len(id) != 1 || id[0] < 'A' || id[0] > 'Z' {
		return id
	}
	return releasePrefix + "-" + id
}

// ReleaseTokens are the cluster halves a release in the region of id may
// carry: `rtz-<L>`, `mgmt-<L>` and `dmz-<L>` in that order, L the region
// letter of id (Position). Before NET-227 the fan-out named a release after
// the identifier of its cluster, and the Blueprint data named a region with
// any of the three retired prefixes, so an existing release of the region may
// carry any of them. ok is false when id has no region letter.
func ReleaseTokens(id string) ([]string, bool) {
	p, ok := Position(id)
	if !ok {
		return nil, false
	}
	l := string(rune('A' + p))
	return []string{releasePrefix + "-" + l, "mgmt-" + l, "dmz-" + l}, true
}

// regionPart returns the upper-cased region part of `<region>` or
// `<prefix>-<region>`.
func regionPart(id string) (string, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return "", fmt.Errorf("clusterregistry: empty cluster ID")
	}
	region := id
	if i := strings.LastIndex(id, "-"); i >= 0 {
		if i == len(id)-1 || !isLegacyPrefix(id[:i]) {
			return "", fmt.Errorf("clusterregistry: %q is not <region> or <prefix>-<region> (prefix one of %v)", id, legacyPrefixes)
		}
		region = id[i+1:]
	}
	return strings.ToUpper(region), nil
}

func isLegacyPrefix(p string) bool {
	for _, l := range legacyPrefixes {
		if p == l {
			return true
		}
	}
	return false
}
