// One Organization per name (CTL-824). The domain of an Organization's names
// follows from its spec (orgdns.Domain), so two Organizations with the same
// subdomain name the same record sets. The custom resource sees one object at a
// time and cannot refuse the second, so the DNS step does:
//
//   - a record set that carries the mark of another Organization is never
//     written over and never deleted, whatever the spec says;
//   - an Organization none of whose marks stands at its names writes nothing
//     while an older Organization has the same domain.
//
// So of two Organizations that have the same domain already, the one whose
// marks stand keeps the names; where no mark stands yet, the older one gets
// them. The other one has DNSReady False with a reason that names the holder,
// and is tried again with the interval of a degraded step.
package controller

import (
	"context"
	"fmt"
	"sort"
	"strings"

	orgapi "github.com/openova-io/openova/core/controllers/organization/internal/orgapi"
	"github.com/openova-io/openova/core/controllers/pkg/orgdns"
)

// sameDomain returns the names of the other Organizations whose names lie below
// the domain of org, and the oldest of them that is older than org, "" for none.
func (r *Reconciler) sameDomain(ctx context.Context, org *orgapi.Organization) (others []string, older string, err error) {
	domain := orgdns.Domain(tenantDNSOrg(org))
	if r.Client == nil || domain == "" {
		return nil, "", nil
	}
	var orgs orgapi.OrganizationList
	if err := r.List(ctx, &orgs); err != nil {
		return nil, "", fmt.Errorf("list the Organizations that may have the domain %s too: %w", domain, err)
	}
	before := func(a, b *orgapi.Organization) bool {
		if !a.CreationTimestamp.Equal(&b.CreationTimestamp) {
			return a.CreationTimestamp.Before(&b.CreationTimestamp)
		}
		return a.Name < b.Name
	}
	first := org
	for i := range orgs.Items {
		other := &orgs.Items[i]
		if other.Name == org.Name || orgdns.Domain(tenantDNSOrg(other)) != domain {
			continue
		}
		others = append(others, other.Name)
		if before(other, first) {
			first, older = other, other.Name
		}
	}
	sort.Strings(others)
	return others, older, nil
}

// heldNames says which of the names, those of the DNS step of the Organization
// with this mark, another writer holds: foreign are the A and LUA record sets
// with the mark of another Organization; unclaimed are the failover records no
// DNS item of this Organization claims and that the step does not delete. own
// says whether a set with this mark stands at one of them.
func heldNames(mark string, names []string, items itemNames, held zoneSets) (foreign, unclaimed []string, own bool) {
	for _, name := range names {
		for _, kind := range []string{"A", "LUA"} {
			set, stands := held[zoneKey(kind, name)]
			switch {
			case !stands:
			case set.owner != "" && set.owner != mark:
				foreign = append(foreign, set.label(mark))
			case set.failover() && !items.claimedBy(mark, name) && !(set.owner == mark && items.released[canonicalName(name)]):
				unclaimed = append(unclaimed, set.label(mark))
			}
			own = own || stands && set.owner == mark
		}
	}
	return foreign, unclaimed, own
}

// heldReason is the reason and the message of DNSReady for names another writer
// holds, "" for none.
func heldReason(foreign, unclaimed []string) (reason, message string) {
	switch {
	case len(foreign) > 0:
		return dnsReasonNameHeld, "not written, another Organization holds: " + strings.Join(append(foreign, unclaimed...), ", ")
	case len(unclaimed) > 0:
		return dnsReasonFailoverHeld, "not written, a failover record stands that no DNS item of this Organization claims or released: " + strings.Join(unclaimed, ", ")
	}
	return "", ""
}
