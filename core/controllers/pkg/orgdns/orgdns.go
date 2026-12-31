// Package orgdns names the DNS record sets the platform writes for an
// Organization's public hostname: `console.<label>.<parent>`,
// `*.<label>.<parent>` and the four Application hosts `wordpress`, `openclaw`,
// `mail` and `keycloak` under it. The organization-controller is their one
// writer (tenant_dns.go, the DNS step, CTL-202):
// into the pool zone the parent's PowerDNS serves, or, on a Sovereign whose
// Organization names are local (SOV-330), into the zone of its own PowerDNS
// that LocalZone names; the engine of the parent deletes the central ones when
// it wipes the Sovereign that holds the Organization
// (products/catalyst/bootstrap/api/internal/handler/wipe_org_dns.go). Both
// compute the names here, so the writer and the wipe cannot drift.
package orgdns

import "strings"

// Org is the part of an Organization's spec the record-set names depend on.
type Org struct {
	Slug         string // spec.slug
	Kind         string // spec.kind ("customer" or "internal")
	SovereignRef string // spec.sovereignRef (the FQDN of the hosting Sovereign)
	ParentDomain string // spec.tenantPublic.parentDomain
	Subdomain    string // spec.tenantPublic.subdomain (defaults to spec.slug)
}

// Prefixes are the leftmost labels of the record sets written for every
// Organization, in write order. The four Application hosts were written only
// by the console pipeline of catalyst-api until CTL-202 moved its DNS step into
// the controller; they point where the wildcard points, and the wipe releases
// them with the other two.
var Prefixes = []string{"console", "*", "wordpress", "openclaw", "mail", "keycloak"}

// Parent returns the parent domain an Organization's hosts live under and the
// zones, in order, its records may be written into:
//
//   - spec.tenantPublic.parentDomain when set: that one zone;
//   - otherwise, for an internal Organization whose sovereignRef has at least
//     three labels: the Sovereign FQDN, then its parent (the writer picks the
//     first zone the PowerDNS server holds);
//   - otherwise "" and no zones: the Organization has no record sets of its own.
func Parent(o Org) (parent string, zones []string) {
	parent = strings.TrimSpace(o.ParentDomain)
	if parent != "" {
		return parent, []string{parent}
	}
	if !strings.EqualFold(strings.TrimSpace(o.Kind), "internal") {
		return "", nil
	}
	sov := strings.ToLower(strings.TrimSpace(o.SovereignRef))
	if strings.Count(sov, ".") < 2 {
		return "", nil
	}
	return sov, []string{sov, sov[strings.Index(sov, ".")+1:]}
}

// Label returns the leftmost label of the Organization's hosts:
// spec.tenantPublic.subdomain, or spec.slug when that is empty.
func Label(o Org) string {
	if s := strings.TrimSpace(o.Subdomain); s != "" {
		return s
	}
	return strings.TrimSpace(o.Slug)
}

// Domain returns the domain the Organization's names lie below,
// `<label>.<parent>` in lower case, "" when it has none. Two Organizations with
// one domain name the same record sets.
func Domain(o Org) string {
	parent, _ := Parent(o)
	label := Label(o)
	if parent == "" || label == "" {
		return ""
	}
	return strings.ToLower(label + "." + strings.TrimRight(parent, "."))
}

// Name returns the fully-qualified record-set name `<prefix>.<label>.<parent>.`
// (PowerDNS API convention: trailing dot).
func Name(prefix, label, parent string) string {
	return prefix + "." + label + "." + strings.TrimRight(parent, ".") + "."
}

// RecordSetNames returns the names of the record sets written for the
// Organization, one per Prefixes entry, in write order. Nil when the
// Organization has no parent domain or no label.
func RecordSetNames(o Org) []string {
	parent, _ := Parent(o)
	label := Label(o)
	if parent == "" || label == "" {
		return nil
	}
	names := make([]string, 0, len(Prefixes))
	for _, prefix := range Prefixes {
		names = append(names, Name(prefix, label, parent))
	}
	return names
}

// LocalZone returns the zone of the Sovereign's own PowerDNS that holds the
// Organization's record sets when its names are local (SOV-330): the pool
// zone of a customer Organization, the Sovereign's own zone for an internal
// one (the first zone of Parent). "" when the Organization has none.
func LocalZone(o Org) string {
	if _, zones := Parent(o); len(zones) > 0 {
		return zones[0]
	}
	return ""
}
