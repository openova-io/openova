// pool_domains.go — the Sovereign's served org-pool TLD set (#4999, Refs #3376).
//
// The marketplace funnel offers a pool-TLD choice on /addons
// (.omani.homes / .omani.rest / .omani.trade / .omani.works). Before #4999 the
// backend DROPPED that choice — resolveOrgParentDomain forced the single
// Sovereign-wide apps pool (TENANT_PARENT_DOMAIN) to win (the #4421 band-aid),
// so "two Orgs on two different TLDs" (Pillar-1) could never hold. This file
// carries the served-pool set that lets resolveOrgParentDomain HONOR the pick
// when the Sovereign actually serves that zone.
package handlers

import (
	"os"
	"strings"
)

// PoolDomainsFromEnv reads the operator-overridable served-pool set from
// TENANT_POOL_DOMAINS (comma-separated FQDNs). Empty → nil: no pick but the
// Sovereign's apps pool (TENANT_PARENT_DOMAIN) is served. Wired onto the Handler
// in main.go so the set is data-driven (Inviolable Principle #4).
func PoolDomainsFromEnv() []string {
	raw := strings.TrimSpace(os.Getenv("TENANT_POOL_DOMAINS"))
	if raw == "" {
		return nil
	}
	out := []string{}
	for _, p := range strings.Split(raw, ",") {
		if z := normalizePoolZone(p); z != "" {
			out = append(out, z)
		}
	}
	return out
}

// normalizePoolZone lowercases, trims, and strips any leading dot so
// ".Omani.Rest" and "omani.rest" compare equal.
func normalizePoolZone(z string) string {
	return strings.ToLower(strings.TrimPrefix(strings.TrimSpace(z), "."))
}

// isServedPoolDomain reports whether tld is a pool zone this Sovereign serves:
// one of the configured set. An Organization pool domain is given whole to one
// Sovereign (SOV-330), so no set of pool domains is served by every Sovereign
// and an empty configured set serves none: resolveOrgParentDomain then falls
// back to the apps pool.
func isServedPoolDomain(tld string, configured []string) bool {
	tld = normalizePoolZone(tld)
	if tld == "" {
		return false
	}
	for _, z := range configured {
		if normalizePoolZone(z) == tld {
			return true
		}
	}
	return false
}
