package v1alpha1

import (
	"fmt"
	"net/netip"
)

// ReasonNetworkCIDRRefused is the reason of Ready false on a SourceProvider
// whose networkCIDRs hold an item CheckNetworkCIDR refuses.
const ReasonNetworkCIDRRefused = "NetworkCIDRRefused"

// MinIPv4NetworkPrefix is the shortest IPv4 prefix an item of
// SourceProviderSpec.NetworkCIDRs may have. A shorter one, 0.0.0.0/0 among
// them, opens most of the address space to the Pods that hold the source's
// login.
const MinIPv4NetworkPrefix = 8

// RefusedNetworkRanges are the ranges an item of SourceProviderSpec.NetworkCIDRs
// may not overlap: an item is refused when it is one of them, contains one or
// falls within one. ::/0 is refused because it contains both IPv6 ranges.
//
// This is the one list. The item rule of networkCIDRs in the definition says
// the same in CEL, and TestNetworkCIDRRuleIsTheGoList compares the rule with
// NetworkCIDRRule, which is written from this list.
var RefusedNetworkRanges = []netip.Prefix{
	netip.MustParsePrefix("127.0.0.0/8"),    // IPv4 loopback
	netip.MustParsePrefix("::1/128"),        // IPv6 loopback
	netip.MustParsePrefix("169.254.0.0/16"), // IPv4 link-local, which holds the cloud's metadata address
	netip.MustParsePrefix("fe80::/10"),      // IPv6 link-local
}

// NetworkCIDRRule is the CEL rule the definition holds for each item of
// networkCIDRs, written from MinIPv4NetworkPrefix and RefusedNetworkRanges.
// Two ranges overlap exactly when one contains the first address of the
// other, so the rule tests containsIP both ways (containsCIDR of the cidr
// library compares the second range unmasked).
func NetworkCIDRRule() string {
	rule := fmt.Sprintf("isCIDR(self) && (cidr(self).ip().family() != 4 || cidr(self).prefixLength() >= %d)", MinIPv4NetworkPrefix)
	for _, r := range RefusedNetworkRanges {
		rule += fmt.Sprintf(" && !cidr(self).containsIP(ip('%s')) && !cidr('%s').containsIP(cidr(self).ip())", r.Addr(), r)
	}
	return rule
}

// CheckNetworkCIDR returns why an item of SourceProviderSpec.NetworkCIDRs is
// refused, or nil. It refuses what the definition's rule refuses, so a range
// stored before that rule, or written past it, still opens no egress.
func CheckNetworkCIDR(s string) error {
	p, err := netip.ParsePrefix(s)
	if err != nil {
		return fmt.Errorf("%q is not a range: %w", s, err)
	}
	if p.Addr().Is4In6() {
		return fmt.Errorf("%q is an IPv4-mapped IPv6 range; write it as IPv4", s)
	}
	if p.Addr().Is4() && p.Bits() < MinIPv4NetworkPrefix {
		return fmt.Errorf("%q is shorter than /%d", s, MinIPv4NetworkPrefix)
	}
	for _, r := range RefusedNetworkRanges {
		if p.Overlaps(r) {
			return fmt.Errorf("%q overlaps %s", s, r)
		}
	}
	return nil
}

// CheckNetworkCIDRs returns why the first refused item of NetworkCIDRs is
// refused, or nil when every item is accepted.
func CheckNetworkCIDRs(cidrs []string) error {
	for _, s := range cidrs {
		if err := CheckNetworkCIDR(s); err != nil {
			return err
		}
	}
	return nil
}
