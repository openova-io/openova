// object_store.go: the object store outside the server that its owner may name.

package givenserver

import (
	"context"
	"net"
	"net/netip"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/providers"
)

var storeFields = []string{fieldEndpoint, fieldRegion, fieldBucket, fieldAccessKey, fieldSecretKey}

var (
	// endpointForm is what the module takes (object_storage_endpoint in
	// infra/providers/given-server/variables.tf).
	endpointForm = regexp.MustCompile(`^https://([A-Za-z0-9.-]+)(?::([0-9]{1,5}))?$`)
	// numberForm is the last part of no name. Some resolvers read a host that
	// ends with one as an IPv4 address in another writing.
	numberForm = regexp.MustCompile(`^(0x[0-9a-f]*|[0-9]+)$`)
)

// outsideStore is where a store outside the server answers.
type outsideStore struct{ host, port string }

// namedStore reads the five fields of the object store: nil when the owner gave
// none of them. A store that is named in part is refused on the missing field.
func namedStore(creds providers.ProviderCreds) (*outsideStore, error) {
	get := func(k string) string { return strings.TrimSpace(creds.Get(k)) }
	missing := slices.DeleteFunc(slices.Clone(storeFields), func(k string) bool { return get(k) != "" })
	if len(missing) == len(storeFields) {
		return nil, nil
	}
	if len(missing) > 0 {
		return nil, bad(missing[0], "is missing: an object store outside the server needs its address, region, bucket, access key and secret key")
	}
	m := endpointForm.FindStringSubmatch(get(fieldEndpoint))
	if m == nil {
		return nil, bad(fieldEndpoint, "is not an https address without a path")
	}
	o := &outsideStore{host: strings.TrimSuffix(strings.ToLower(m[1]), "."), port: m[2]}
	labels := strings.Split(o.host, ".")
	if _, err := netip.ParseAddr(o.host); err != nil && (slices.Contains(labels, "") || numberForm.MatchString(labels[len(labels)-1])) {
		return nil, bad(fieldEndpoint, "names neither a host nor an IPv4 address")
	}
	return o, nil
}

// wholeStore is namedStore for a caller that needs the store.
func wholeStore(creds providers.ProviderCreds) (*outsideStore, error) {
	o, err := namedStore(creds)
	if err == nil && o == nil {
		err = bad(fieldEndpoint, "is missing: give the https address of an S3 object store outside this server, with its region, bucket and keys")
	}
	return o, err
}

const itself = "is the server itself: what lies there is lost with the server. Name a store on another machine, or leave the five fields of the object store empty"

// checkStore judges the object store of an installation. inside is the word of
// the pack's profile: then the Sovereign has a store of its own and the owner
// may name none. A store he names must be on another machine.
func (s server) checkStore(creds providers.ProviderCreds, inside bool, sovereignFQDN string) error {
	named := wholeStore
	if inside {
		named = namedStore
	}
	o, err := named(creds)
	if err != nil || o == nil {
		return err
	}
	if ip, err := netip.ParseAddr(o.host); err == nil {
		if s.answersAt(ip, o.port) {
			return bad(fieldEndpoint, itself)
		}
		return nil
	}
	under := func(name string) bool { return o.host == name || strings.HasSuffix(o.host, "."+name) }
	if fqdn := strings.ToLower(strings.TrimSpace(sovereignFQDN)); under("localhost") || under("svc") || under("cluster.local") || fqdn != "" && under(fqdn) {
		return bad(fieldEndpoint, itself)
	}
	return nil
}

// answersAt says whether the server, or something in its cluster, is behind the
// address. Behind a router the address of the server is the router's: there only
// the two ports of the front door lead to the server for certain, and another
// port can lead to another machine.
func (s server) answersAt(ip netip.Addr, port string) bool {
	ip = ip.Unmap()
	if ip.IsLoopback() || ip.IsUnspecified() || ip == s.nodeIP {
		return true
	}
	for _, cidr := range []string{s.podCIDR, s.serviceCIDR} {
		if n, err := netip.ParsePrefix(cidr); err == nil && n.Contains(ip) {
			return true
		}
	}
	return ip == s.address && (s.nodeIP == s.address || port == "" || port == "443" || port == "80")
}

// checkStoreName looks the name of the store up, before anything is planned. A
// name that cannot be looked up here is no refusal: the server may know it.
// Nothing connects to the store.
func (p *Provider) checkStoreName(ctx context.Context, creds providers.ProviderCreds) error {
	s, err := parseServer(creds)
	if err != nil {
		return err
	}
	o, err := namedStore(creds)
	if err != nil || o == nil {
		return err
	}
	lookup := p.lookup
	if lookup == nil {
		lookup = net.DefaultResolver.LookupNetIP
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	found, _ := lookup(ctx, "ip4", o.host)
	if slices.ContainsFunc(found, func(ip netip.Addr) bool { return s.answersAt(ip, o.port) }) {
		return bad(fieldEndpoint, itself)
	}
	return nil
}
