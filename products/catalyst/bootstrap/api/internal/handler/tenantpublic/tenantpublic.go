// Package tenantpublic builds spec.tenantPublic of the Organization the
// Organization funnel commits (CTL-208). An Organization under a parent zone
// carries parentDomain and subdomain, which switch on the console route the
// organization-controller renders. An Organization on its own domain also
// carries ownDomain and ownDomainTargets: the controller renders the console
// certificate of the own domain and reports the CNAME check from them.
package tenantpublic

import "strings"

// Spec returns spec.tenantPublic, or nil when the Organization has neither a
// parent zone nor an own domain. ownDomain counts only when byo is true: a
// domain left on a free-subdomain record is not an own domain. The targets
// are lowercased and trimmed; empties and repeats are dropped, order is kept.
func Spec(parentDomain, subdomain string, byo bool, ownDomain string, targets []string) map[string]any {
	out := map[string]any{}
	if parentDomain = strings.ToLower(strings.TrimSpace(parentDomain)); parentDomain != "" {
		out["parentDomain"] = parentDomain
		out["subdomain"] = subdomain
	}
	if ownDomain = strings.ToLower(strings.TrimSpace(ownDomain)); byo && ownDomain != "" {
		out["ownDomain"] = ownDomain
		list := make([]any, 0, len(targets))
		seen := map[string]bool{}
		for _, t := range targets {
			if t = strings.ToLower(strings.TrimSpace(t)); t != "" && !seen[t] {
				seen[t] = true
				list = append(list, t)
			}
		}
		if len(list) > 0 {
			out["ownDomainTargets"] = list
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// Targets lists the names console.<own domain> may be a CNAME to: the
// Sovereign's own name, then the name of each parent domain of the pool
// (#828 §C). The pipeline's DNS step hands this list to ValidateBYOCNAME and
// the Organization carries it, so the controller checks what the funnel did.
func Targets[D any](sovereignFQDN string, pool []D, name func(D) string) []string {
	out := make([]string, 0, len(pool)+1)
	out = append(out, sovereignFQDN)
	for _, p := range pool {
		out = append(out, name(p))
	}
	return out
}
