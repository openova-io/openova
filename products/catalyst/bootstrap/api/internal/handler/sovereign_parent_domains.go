// Package handler — sovereign_parent_domains.go: the parent domains the
// Organization create pipeline accepts (epic #825 / MD-3 #828).
//
// The HTTP surface (`GET /api/v1/sovereign/parent-domains`) is owned by
// `parent_domains.go` (issue #829). This file provides:
//
//  1. LoadOrganizationParentDomainsFromEnv — startup wiring helper that
//     seeds OrganizationDeps.ParentDomains from CATALYST_ORG_POOL_DOMAINS.
//
//  2. ParentDomainsForOrgCreate — runtime adapter over the adopted
//     deployment's parent domains.
package handler

import (
	"os"
	"strings"
)

// LoadOrganizationParentDomainsFromEnv returns the parent domains the chart
// hands this Sovereign in CATALYST_ORG_POOL_DOMAINS (comma-separated FQDNs;
// `<fqdn>:primary` marks a primary, the default role is org-pool): the pool
// zones its parent recorded for it, or its own domain when it writes its
// Organization names itself (global.orgDNS=local).
//
// There is no set in the code: a pool domain this Sovereign was not given is
// one its DNS does not serve. Unset yields only the implicit primary
// (CATALYST_OTECH_FQDN), and poolDomainsForOrgCreate then goes on to the
// adopted deployment's entries and the Sovereign's own domain.
func LoadOrganizationParentDomainsFromEnv() []OrganizationParentDomain {
	raw := strings.TrimSpace(os.Getenv("CATALYST_ORG_POOL_DOMAINS"))
	if raw == "" {
		if otech := strings.TrimSpace(os.Getenv("CATALYST_OTECH_FQDN")); otech != "" {
			return []OrganizationParentDomain{{Name: strings.ToLower(otech), Role: "primary", NSFlipReady: true}}
		}
		return nil
	}
	out := []OrganizationParentDomain{}
	for _, entry := range strings.Split(raw, ",") {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		role := "org-pool"
		name := entry
		if strings.Contains(entry, ":") {
			parts := strings.SplitN(entry, ":", 2)
			name = strings.TrimSpace(parts[0])
			r := strings.ToLower(strings.TrimSpace(parts[1]))
			if r == "primary" || r == "org-pool" {
				role = r
			}
		}
		out = append(out, OrganizationParentDomain{
			Name: strings.ToLower(name), Role: role, NSFlipReady: true,
		})
	}
	return out
}

// ParentDomainsForOrgCreate composes the live parent-domain pool the
// Organization tenant create handler validates against. The runtime source of
// truth is the adopted Deployment's Request.ParentDomains slice
// (issue #837 — replaces the legacy in-memory globalParentDomainStore
// the admin handler used to seed) merged with the implicit primary
// domain (lookupPrimaryDomain).
//
// Returned entries are normalised to OrganizationParentDomain so the
// create handler's existing FindParentDomain / PoolDomains paths work
// uniformly across sources.
//
// NOTE: this method intentionally does NOT fold the env seed into its
// output. The env seed is wired exactly once at startup (via
// LoadOrganizationParentDomainsFromEnv → OrganizationDeps.ParentDomains) so
// OrganizationDeps remains the single startup-time seed. The runtime
// adapter only adds entries the operator has changed *after* startup
// (admin-persisted entries on the adopted deployment + adopted
// primary). This preserves the back-compat behaviour from #804 where
// a single-domain Sovereign with no admin entries falls back to
// OTECHFQDN as the implicit org-pool parent.
func (h *Handler) ParentDomainsForOrgCreate() []OrganizationParentDomain {
	live := listParentDomainsFromActive(h.activeDeployment())
	out := make([]OrganizationParentDomain, 0, len(live)+1)
	seen := map[string]struct{}{}
	for _, p := range live {
		// Persisted entries surface as FlipStatusReady from
		// listParentDomainsFromActive (issue #837 — the durable
		// record IS the proof the pipeline succeeded).
		ready := p.FlipStatus == FlipStatusReady ||
			p.FlipStatus == FlipStatusFlipped
		out = append(out, OrganizationParentDomain{
			Name:        strings.ToLower(p.Name),
			Role:        string(p.Role),
			NSFlipReady: ready,
		})
		seen[strings.ToLower(p.Name)] = struct{}{}
	}
	if primary := h.lookupPrimaryDomain(); primary != "" {
		key := strings.ToLower(primary)
		if _, ok := seen[key]; !ok {
			out = append(out, OrganizationParentDomain{
				Name: key, Role: "primary", NSFlipReady: true,
			})
		}
	}
	return out
}
