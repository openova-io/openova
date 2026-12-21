package provisioner

import (
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"
)

// ProviderGroup is the set of regions of a request that one provider builds:
// Provider is its lower-case name and RegionIdx the positions in
// Request.Regions of its regions, in their order. A request without regions
// has one group whose RegionIdx is empty.
type ProviderGroup struct {
	Provider  string
	RegionIdx []int
}

// providerName is the canonical form of a provider name: trimmed, lower case.
func providerName(name string) string {
	return strings.ToLower(strings.TrimSpace(name))
}

// mixedProviders reports whether two entries of regions name different
// providers. An entry that names none counts for no provider.
func mixedProviders(regions []RegionSpec) bool {
	name := ""
	for _, rs := range regions {
		p := providerName(rs.Provider)
		if p == "" {
			continue
		}
		if name != "" && p != name {
			return true
		}
		name = p
	}
	return false
}

// firstRegionsProvider is the first provider an entry of regions names, in
// canonical form, or "" when none names one.
func firstRegionsProvider(regions []RegionSpec) string {
	for _, rs := range regions {
		if p := providerName(rs.Provider); p != "" {
			return p
		}
	}
	return ""
}

// ProviderGroups derives the provider groups of r from its regions. A request
// whose regions name at most one provider has exactly one group, the provider
// ResolveProvider returns, holding every region: the meaning such a request
// has always had. A request whose regions name more than one provider has one
// group per provider, in the order the providers first appear: group 0 holds
// Regions[0], and a group's regions need not be next to each other. An entry
// that names no provider joins group 0.
func ProviderGroups(r *Request) []ProviderGroup {
	if !mixedProviders(r.Regions) {
		g := ProviderGroup{Provider: ResolveProvider(r)}
		for i := range r.Regions {
			g.RegionIdx = append(g.RegionIdx, i)
		}
		return []ProviderGroup{g}
	}
	first := firstRegionsProvider(r.Regions)
	var groups []ProviderGroup
	for i, rs := range r.Regions {
		p := providerName(rs.Provider)
		if p == "" {
			p = first
		}
		k := slices.IndexFunc(groups, func(g ProviderGroup) bool { return g.Provider == p })
		if k < 0 {
			groups = append(groups, ProviderGroup{Provider: p})
			k = len(groups) - 1
		}
		groups[k].RegionIdx = append(groups[k].RegionIdx, i)
	}
	return groups
}

// homeProvider is the provider of group 0, the group that holds Regions[0]:
// the provider Request.Provider names after Validate, and the one Credentials
// and Installation belong to.
func homeProvider(r *Request) string {
	return ProviderGroups(r)[0].Provider
}

// GroupWorkdirKey is the key of the working directory of group g: group 0,
// which holds Regions[0], keeps the key of the whole request (workdirKey), so
// a one-provider deployment keeps the directory it has today; any other group
// takes the sibling key "<key>~r<i>", i being the position in Regions of the
// group's first region.
func (r Request) GroupWorkdirKey(g ProviderGroup) string {
	if len(g.RegionIdx) == 0 || g.RegionIdx[0] == 0 {
		return r.workdirKey()
	}
	return r.workdirKey() + "~r" + strconv.Itoa(g.RegionIdx[0])
}

// credentialsByProviderEntry returns the entry of CredentialsByProvider whose
// key is provider p in canonical form, and whether there is one.
func (r *Request) credentialsByProviderEntry(p string) (map[string]string, bool) {
	for name, creds := range r.CredentialsByProvider {
		if providerName(name) == p {
			return creds, true
		}
	}
	return nil, false
}

// CredentialsFor returns a copy of the credentials of provider p. For the home
// provider (homeProvider) that is Credentials, overlaid with the entry of
// CredentialsByProvider for it when there is one: the server stamps the
// operator's own keys into Credentials, so the home provider always sees them.
// For any other provider it is its entry of CredentialsByProvider; a provider
// with no entry is refused by name.
func (r *Request) CredentialsFor(p string) (map[string]string, error) {
	p = providerName(p)
	entry, named := r.credentialsByProviderEntry(p)
	if p != "" && p == homeProvider(r) {
		creds := maps.Clone(r.Credentials)
		if named && creds == nil {
			creds = map[string]string{}
		}
		maps.Copy(creds, entry)
		return creds, nil
	}
	if !named {
		return nil, &providers.FieldError{Field: "credentialsByProvider." + p, Message: "required: the regions of provider " + strconv.Quote(p) + " need its credentials"}
	}
	return maps.Clone(entry), nil
}

// refuseMixedProviders refuses, by name, a request whose regions use more than
// one provider. Groups of different providers are not enabled yet.
func refuseMixedProviders(r *Request) error {
	groups := ProviderGroups(r)
	if len(groups) < 2 {
		return nil
	}
	names := make([]string, 0, len(groups))
	for _, g := range groups {
		names = append(names, strconv.Quote(g.Provider))
	}
	return &providers.FieldError{Field: "regions", Message: "use more than one provider (" + strings.Join(names, ", ") + "); not enabled"}
}

// foldCredentialsByProvider checks CredentialsByProvider against the groups of
// r and folds the entry of the home provider into Credentials, so the rest of
// the engine reads one map for it, as it always has. An entry whose provider
// no region uses, and a provider named twice, are refused by name. An empty
// CredentialsByProvider changes nothing.
func foldCredentialsByProvider(r *Request) error {
	if len(r.CredentialsByProvider) == 0 {
		return nil
	}
	used := map[string]bool{}
	for _, g := range ProviderGroups(r) {
		used[g.Provider] = true
	}
	seen := map[string]bool{}
	for _, name := range slices.Sorted(maps.Keys(r.CredentialsByProvider)) {
		p := providerName(name)
		if seen[p] {
			return &providers.FieldError{Field: "credentialsByProvider." + p, Message: "names the provider twice"}
		}
		seen[p] = true
		if !used[p] {
			return &providers.FieldError{Field: "credentialsByProvider." + p, Message: "no region uses provider " + strconv.Quote(p)}
		}
	}
	home := homeProvider(r)
	if _, named := r.credentialsByProviderEntry(home); !named {
		return nil
	}
	creds, err := r.CredentialsFor(home)
	if err != nil {
		return err
	}
	r.Credentials = creds
	rest := map[string]map[string]string{}
	for name, entry := range r.CredentialsByProvider {
		if providerName(name) != home {
			rest[name] = entry
		}
	}
	r.CredentialsByProvider = nil
	if len(rest) > 0 {
		r.CredentialsByProvider = rest
	}
	return nil
}

// groupRequest is the request group g of r builds: a copy of r with the
// regions of g, the provider of g and the credentials of g (CredentialsFor).
// The installation applies to the home provider only; any other group reads
// its provider's own profile. An explicit storage class applies only when the
// request has one group; otherwise each group takes its provider's default.
// The copy shares no region and no credential map with r.
func (r *Request) groupRequest(g ProviderGroup, groups int) (Request, error) {
	sub := *r
	creds, err := r.CredentialsFor(g.Provider)
	if err != nil {
		return Request{}, err
	}
	sub.Credentials = creds
	sub.CredentialsByProvider = nil
	sub.Provider = g.Provider
	sub.Regions = nil
	for _, i := range g.RegionIdx {
		sub.Regions = append(sub.Regions, r.Regions[i])
	}
	if g.Provider != homeProvider(r) {
		sub.Installation = ""
	}
	if groups > 1 {
		sub.StorageClass = ""
	}
	return sub, nil
}

// normalizeGroups runs normalizeOne on the request of every group of r, each
// with its own provider's adapter, and copies the sizes and worker counts it
// sets back into the regions of r. r.Provider becomes the provider of group 0
// and the legacy singular fields mirror Regions[0].
func (r *Request) normalizeGroups(groups []ProviderGroup) error {
	for _, g := range groups {
		sub, err := r.groupRequest(g, len(groups))
		if err != nil {
			return err
		}
		if err := sub.normalizeOne(); err != nil {
			return fmt.Errorf("provider %q: %w", g.Provider, err)
		}
		for j, i := range g.RegionIdx {
			r.Regions[i].ControlPlaneSize = sub.Regions[j].ControlPlaneSize
			r.Regions[i].WorkerSize = sub.Regions[j].WorkerSize
			r.Regions[i].WorkerCount = sub.Regions[j].WorkerCount
		}
	}
	r.Provider = groups[0].Provider
	r.ControlPlaneSize = r.Regions[0].ControlPlaneSize
	r.WorkerSize = r.Regions[0].WorkerSize
	r.WorkerCount = r.Regions[0].WorkerCount
	return nil
}
