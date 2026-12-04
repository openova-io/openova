// pool_domains.go — the Sovereign's served org-pool TLD set (#4999, Refs #3376).
//
// Mirrors core/services/tenant/handlers/pool_domains.go (the two services are
// separate Go modules, so the tiny served-pool helper is duplicated the same way
// resolveOrgParentDomain already is). resolveOrgParentDomain uses this to HONOR
// the customer's funnel-selected pool TLD when the Sovereign serves that zone,
// instead of the pre-#4999 #4421 band-aid that dropped every non-primary pick.
package handlers

import (
	"os"
	"strings"
)

// PoolDomainsFromEnv reads the operator-overridable served-pool set from
// TENANT_POOL_DOMAINS (comma-separated FQDNs). Empty → nil: no pick but the
// Sovereign's apps pool (TENANT_PARENT_DOMAIN) is served.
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

// normalizePoolZone lowercases, trims, and strips any leading dot.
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
