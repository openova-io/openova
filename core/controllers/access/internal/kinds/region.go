package kinds

import (
	"fmt"
	"regexp"
	"strings"

	accessv1 "github.com/openova-io/openova/core/controllers/access/api/v1alpha1"
)

// Owns reports whether the controller of region serves the target: a target
// that names no region is served in every region, one that names a region only
// there (ACC-250). A session of a target is only ever made in the region of
// the target's pod.
func Owns(t *accessv1.AccessTarget, region string) bool {
	return t.Spec.Region == "" || t.Spec.Region == region
}

// Regions is where the broker of each region of the Sovereign is reached:
// the host of the region's sign-on gate, guacamole-<region>.<sovereign FQDN>.
// Hosts is empty on a single-region Sovereign.
type Regions struct {
	Self  string            // the region of this controller
	Hosts map[string]string // region id → host of that region's broker
}

// Own is the host of this region's broker, or "" when none is configured.
func (r Regions) Own() string { return r.Hosts[r.Self] }

// Elsewhere tells whether the target is another region's, and if so the host
// of the broker that serves it ("" when that region's host is not known).
func (r Regions) Elsewhere(t *accessv1.AccessTarget) (host string, other bool) {
	if Owns(t, r.Self) {
		return "", false
	}
	return r.Hosts[t.Spec.Region], true
}

var label = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`)

// dnsLabel is a DNS label of at most 63 characters, the bound of the target's
// spec.region too.
func dnsLabel(s string) bool { return len(s) <= 63 && label.MatchString(s) }

// ParseHosts reads "<region>=<host>,<region>=<host>" into a map; "" is none.
// A region is a DNS label and a host a name of DNS labels; a region named
// twice is an error.
func ParseHosts(s string) (map[string]string, error) {
	hosts := map[string]string{}
	if strings.TrimSpace(s) == "" {
		return hosts, nil
	}
	for _, pair := range strings.Split(s, ",") {
		region, host, ok := strings.Cut(strings.TrimSpace(pair), "=")
		if !ok || !dnsLabel(region) || !hostName(host) {
			return nil, fmt.Errorf("%q is not <region>=<host>", pair)
		}
		if _, twice := hosts[region]; twice {
			return nil, fmt.Errorf("the region %s is named twice", region)
		}
		hosts[region] = host
	}
	return hosts, nil
}

func hostName(h string) bool {
	parts := strings.Split(h, ".")
	if len(h) > 253 || len(parts) < 2 {
		return false
	}
	for _, p := range parts {
		if !dnsLabel(p) {
			return false
		}
	}
	return true
}
