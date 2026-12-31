// Package cloudopening writes what the deny-egress hold of the step
// egress-block-test leaves open to a region's own cloud: the cloud's API, which
// the disk driver calls to create and attach a disk, and the region's object
// storage, where the databases archive.
//
// The step knows no cloud. Each region's opening is read from that region's own
// variables, the ConfigMap provider-variables (the constants of its provider
// pack) and then sovereign-variables, whose keys win, as Flux reads them for the
// kit:
//
//   - PROVIDER_API_CIDRS_YAML: the address ranges of a cloud whose API has few
//     and stable ones, a list of the installation. Opened as toCIDR.
//   - PROVIDER_API_ENDPOINTS_YAML: the addresses of the cloud's API as URLs, for
//     a cloud whose API changes its addresses. A host name is opened by name
//     (toFQDNs), an address by toCIDR, each on the URL's port only. A host that
//     begins with "*." stands for one label, so https://*.region.cloud.example
//     opens the endpoints of that region alone. An empty list says that the
//     cloud has no API to reach.
//   - OBJECT_STORAGE_ENDPOINT: the region's object storage, opened by the same
//     rule. One inside the cluster needs no opening.
//
// Beside its cloud a region keeps what the probes of the hold use by design and
// a Sovereign needs after its cutover (needs): the server of the certificate
// authority its wildcard issuer names, the mail server its settings name, and,
// for the region the step runs in, the API server of every other region. And
// every region keeps the Sovereign's own hosts, by which its regions call each
// other: the front door, the sign-in, the registry and Git. They are opened by
// name, so that each address a region's own resolver gives for one counts, also
// one that another region was not given or that comes during the hold; and a
// closing of egress-ways can except a name. The evidence names every host and
// range that stays open.
//
// A region that names neither ranges nor endpoints, or no object storage, is an
// error with the region's name, found before the hold begins: without them its
// disks and its archives stop for as long as the hold lasts.
package cloudopening

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"net"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"sigs.k8s.io/yaml"

	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/proof"
)

// The variables an opening is made of.
const (
	keyRanges    = "PROVIDER_API_CIDRS_YAML"
	keyEndpoints = "PROVIDER_API_ENDPOINTS_YAML"
	keyStorage   = "OBJECT_STORAGE_ENDPOINT"
	keyBucket    = "OBJECT_STORAGE_BUCKET"
	keyRegion    = "SOVEREIGN_REGION_KEY"
	keyFQDN      = "SOVEREIGN_FQDN"
	keyIssuer    = "WILDCARD_CERT_ISSUER"
	keyMail      = "MAIL_MODE"
	keyRelayHost = "MAIL_RELAY_HOST"
	keyRelayPort = "MAIL_RELAY_PORT"
)

// widest is the shortest prefix a range may have: a wider one is no cloud's
// API, and would open the hold to everybody.
const widest = 8

// hostRE is a host name of at least two labels, "*." in front allowed: with
// one fixed label ("*.example") the name would stand for a whole domain ending.
var hostRE = regexp.MustCompile(`^(\*\.)?[a-z0-9]([a-z0-9-]*[a-z0-9])?(\.[a-z0-9]([a-z0-9-]*[a-z0-9])?)+$`)

// The rules of a CiliumNetworkPolicy's egress list that an opening uses.
type (
	rule struct {
		ToCIDR      []string   `json:"toCIDR,omitempty"`
		ToFQDNs     []fqdn     `json:"toFQDNs,omitempty"`
		ToEndpoints []selector `json:"toEndpoints,omitempty"`
		ToPorts     []ports    `json:"toPorts,omitempty"`
	}
	fqdn struct {
		MatchName    string `json:"matchName,omitempty"`
		MatchPattern string `json:"matchPattern,omitempty"`
	}
	selector struct {
		MatchLabels map[string]string `json:"matchLabels"`
	}
	ports struct {
		Ports []port `json:"ports"`
		Rules *l7    `json:"rules,omitempty"`
	}
	port struct {
		Port     string `json:"port"`
		Protocol string `json:"protocol"`
	}
	l7 struct {
		DNS []fqdn `json:"dns"`
	}
)

// lookups sends the lookups at the cluster's resolver through Cilium's DNS
// proxy, which is how a rule by name learns the addresses of the name. The
// same rule as in the baseline of bp-network-policies.
var lookups = rule{
	ToEndpoints: []selector{{MatchLabels: map[string]string{"io.kubernetes.pod.namespace": "kube-system", "k8s-app": "kube-dns"}}},
	ToPorts:     []ports{{Ports: []port{{"53", "UDP"}, {"53", "TCP"}}, Rules: &l7{DNS: []fqdn{{MatchPattern: "*"}}}}},
}

// Opening returns the egress rules, as items of a policy's list spec.egress in
// YAML, that leave open the cloud API and the object storage which the
// variables vars of one region name. "" is a region without a cloud API.
func Opening(vars map[string]string) (string, error) {
	rules, err := cloud(vars)
	if err != nil {
		return "", err
	}
	return render(rules)
}

// cloud returns the rules of Opening.
func cloud(vars map[string]string) ([]rule, error) {
	ranges, _, err := list(vars, keyRanges)
	if err != nil {
		return nil, err
	}
	endpoints, stated, err := list(vars, keyEndpoints)
	if err != nil {
		return nil, err
	}
	if len(ranges) == 0 && !stated {
		return nil, fmt.Errorf("its variables name no cloud API: %s holds no range and %s is absent or empty (its provider pack writes the second)", keyRanges, keyEndpoints)
	}
	var rules []rule
	for _, r := range ranges {
		p, err := netip.ParsePrefix(r)
		if err != nil {
			return nil, fmt.Errorf("%s: %q is no address range", keyRanges, r)
		}
		if p.Bits() < widest {
			return nil, fmt.Errorf("%s: the range %s is wider than /%d", keyRanges, r, widest)
		}
	}
	if len(ranges) > 0 {
		rules = append(rules, rule{ToCIDR: ranges})
	}
	for _, e := range endpoints {
		r, err := endpoint(e)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", keyEndpoints, err)
		}
		rules = append(rules, r...)
	}
	r, err := endpoint(strings.TrimSpace(vars[keyStorage]))
	if err != nil {
		return nil, fmt.Errorf("its object storage, %s: %w", keyStorage, err)
	}
	rules = append(rules, r...)
	if b := strings.TrimSpace(vars[keyBucket]); b != "" {
		// The bucket's own name: a closing can except a name, never a pattern.
		for i := range rules {
			if names := rules[i].ToFQDNs; len(names) == 2 && names[0].MatchName == storageHost(vars) {
				rules[i].ToFQDNs = append(names, fqdn{MatchName: b + "." + names[0].MatchName})
			}
		}
	}
	return rules, nil
}

// storageHost is the host of the region's object storage.
func storageHost(vars map[string]string) string {
	u, err := url.Parse(strings.TrimSpace(vars[keyStorage]))
	if err != nil {
		return ""
	}
	return strings.ToLower(u.Hostname())
}

// render writes rules as items of spec.egress, the lookups first when a rule
// names a host.
func render(rules []rule) (string, error) {
	if slices.ContainsFunc(rules, func(r rule) bool { return len(r.ToFQDNs) > 0 }) {
		rules = append([]rule{lookups}, rules...)
	}
	var out strings.Builder
	for _, r := range rules {
		b, err := json.Marshal(r)
		if err != nil {
			return "", err
		}
		// JSON is YAML; the four spaces are the place of an item of
		// spec.egress in the manifest the step writes.
		fmt.Fprintf(&out, "    - %s\n", b)
	}
	return out.String(), nil
}

// list reads a variable that holds a list in YAML. stated is false when the
// variable is absent or empty, true also for an empty list.
func list(vars map[string]string, key string) (items []string, stated bool, err error) {
	v := strings.TrimSpace(vars[key])
	if v == "" {
		return nil, false, nil
	}
	if err := yaml.Unmarshal([]byte(v), &items); err != nil || !strings.HasPrefix(v, "[") {
		return nil, false, fmt.Errorf("%s is no list of the form [\"...\"]", key)
	}
	return items, true, nil
}

// endpoint returns the rule that opens one URL: nothing for a host inside the
// cluster, which the hold leaves open anyway.
func endpoint(raw string) ([]rule, error) {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		return nil, fmt.Errorf("%q is no http or https address", raw)
	}
	host, p := strings.ToLower(u.Hostname()), u.Port()
	if p == "" {
		p = map[string]string{"http": "80", "https": "443"}[u.Scheme]
	}
	if n, err := strconv.Atoi(p); err != nil || n < 1 || n > 65535 {
		return nil, fmt.Errorf("%q names no port", raw)
	}
	on := []ports{{Ports: []port{{p, "TCP"}}}}
	if ip, err := netip.ParseAddr(host); err == nil {
		return []rule{{ToCIDR: []string{netip.PrefixFrom(ip, ip.BitLen()).String()}, ToPorts: on}}, nil
	}
	if strings.HasSuffix(host, ".svc") || strings.HasSuffix(host, ".cluster.local") {
		return nil, nil
	}
	if !hostRE.MatchString(host) {
		return nil, fmt.Errorf("%q names no host", raw)
	}
	if strings.HasPrefix(host, "*.") {
		return []rule{{ToFQDNs: []fqdn{{MatchPattern: host}}, ToPorts: on}}, nil
	}
	// The names directly under the host too: a client of an object store may
	// put the bucket in front of the host name.
	return []rule{{ToFQDNs: []fqdn{{MatchName: host}, {MatchPattern: "*." + host}}, ToPorts: on}}, nil
}

// server opens one server by its own name or address, on its port, and nothing
// for one inside the cluster.
func server(raw string) ([]rule, error) {
	rules, err := endpoint(raw)
	for i := range rules {
		rules[i].ToFQDNs = slices.DeleteFunc(rules[i].ToFQDNs, func(f fqdn) bool { return f.MatchName == "" })
		if len(rules[i].ToCIDR)+len(rules[i].ToFQDNs) == 0 {
			return nil, fmt.Errorf("%q names no host", raw)
		}
	}
	return rules, err
}

// ownHosts opens the Sovereign's own hosts by name on 443: the labels of the
// front door, the sign-in, the registry and Git. "" is a Sovereign without a
// domain, which only a test has.
func ownHosts(c config) ([]rule, error) {
	if c.fqdn == "" {
		return nil, nil
	}
	hosts := []string{"auth." + c.fqdn, "gitea." + c.fqdn}
	for _, l := range strings.Fields(c.frontDoor) {
		hosts = append(hosts, l+"."+c.fqdn)
	}
	if c.registry != "" {
		hosts = append(hosts, c.registry)
	}
	slices.Sort(hosts)
	var rules []rule
	for _, h := range slices.Compact(hosts) {
		x, err := server("https://" + h)
		if err != nil {
			return nil, fmt.Errorf("the Sovereign's own host %s: %w", h, err)
		}
		rules = append(rules, x...)
	}
	return rules, nil
}

// needs returns what region r keeps open beside its cloud. In MAIL_MODE parent
// it has no mail server, and the parent stays closed.
func needs(ctx context.Context, c config, r proof.Region, vars map[string]string, kubectl proof.Kubectl) ([]rule, error) {
	var rules []rule
	add := func(what, raw string) error {
		x, err := server(raw)
		if err != nil {
			return fmt.Errorf("%s: %w", what, err)
		}
		rules = append(rules, x...)
		return nil
	}
	if issuer := strings.TrimSpace(vars[keyIssuer]); issuer != "" {
		acme, err := acmeServer(ctx, r, issuer, kubectl)
		if err == nil && acme != "" {
			err = add("its server", acme)
		}
		if err != nil {
			return nil, fmt.Errorf("its certificate issuer %s: %w", issuer, err)
		}
	}
	host, at := "", "587"
	switch strings.TrimSpace(vars[keyMail]) {
	case "", "local":
		if own := strings.TrimSpace(vars[keyFQDN]); own != "" {
			host = "mail." + own
		}
	case "relay":
		host, at = strings.TrimSuffix(strings.TrimSpace(vars[keyRelayHost]), "."), cmp.Or(strings.TrimSpace(vars[keyRelayPort]), at)
	}
	if host != "" {
		if err := add("its mail server", "https://"+net.JoinHostPort(host, at)); err != nil {
			return nil, err
		}
	}
	if r.Kubeconfig != "" {
		return rules, nil
	}
	for _, other := range proof.Regions(c.secondaries)[1:] {
		api, err := apiServer(other.Kubeconfig)
		if err == nil {
			err = add("its address", api)
		}
		if err != nil {
			return nil, fmt.Errorf("the API server of region %s: %w", other.Name, err)
		}
	}
	return rules, nil
}

// acmeServer reads the address of the certificate authority a ClusterIssuer of
// the region names, "" for one that is absent or no ACME issuer.
func acmeServer(ctx context.Context, r proof.Region, issuer string, kubectl proof.Kubectl) (string, error) {
	out, err := kubectl(ctx, r.Kubeconfig, nil, "get", "clusterissuers.cert-manager.io", issuer, "--ignore-not-found", "-o", "json")
	if err != nil || len(bytes.TrimSpace(out)) == 0 {
		return "", err
	}
	var ci struct {
		Spec struct {
			ACME struct {
				Server string `json:"server"`
			} `json:"acme"`
		} `json:"spec"`
	}
	err = json.Unmarshal(out, &ci)
	return ci.Spec.ACME.Server, err
}

// apiServer reads the address of the API server a kubeconfig names. Nothing
// else of the file is read into a value or an error.
func apiServer(file string) (string, error) {
	raw, err := os.ReadFile(file) //nolint:gosec // G304: the mounted kubeconfig of a region
	if err != nil {
		return "", err
	}
	var kc struct {
		Clusters []struct {
			Cluster struct {
				Server string `json:"server"`
			} `json:"cluster"`
		} `json:"clusters"`
	}
	if yaml.Unmarshal(raw, &kc) != nil || len(kc.Clusters) != 1 {
		return "", errors.New("its kubeconfig does not name one cluster")
	}
	return kc.Clusters[0].Cluster.Server, nil
}

// open names what rules leave open: each host or range with its ports.
func open(rules []rule) []string {
	var out []string
	for _, r := range rules {
		var on []string
		for _, p := range r.ToPorts {
			for _, x := range p.Ports {
				on = append(on, x.Port)
			}
		}
		at := ""
		if len(on) > 0 {
			at = ":" + strings.Join(on, ",")
		}
		for _, c := range r.ToCIDR {
			out = append(out, c+at)
		}
		for _, f := range r.ToFQDNs {
			out = append(out, f.MatchName+f.MatchPattern+at)
		}
	}
	return out
}

const usage = "usage: cloud-opening --out <dir> [--variables-namespace <ns>] [--variables-name <configmap>] [--provider-variables-name <configmap>] [--fqdn <fqdn>] [--registry <host>] [--front-door <labels>] [--secondary-kubeconfigs <dir>]"

// config is what cloud-opening is run with.
type config struct {
	out, secondaries, namespace string
	// fqdn, registry and frontDoor name the Sovereign's own hosts: its domain,
	// its registry's host and the labels of its front door.
	fqdn, registry, frontDoor string
	// names are the variables ConfigMaps, the later one winning.
	names []string
}

// Main is the subcommand cloud-opening: it writes <out>/<region>.yaml for the
// region the step runs in ("primary") and for every secondary region.
func Main(ctx context.Context, args []string, stderr io.Writer) ([]string, error) {
	var c config
	var pack, own string
	fs := flag.NewFlagSet("cloud-opening", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.StringVar(&c.out, "out", "", "")
	fs.StringVar(&c.namespace, "variables-namespace", "flux-system", "")
	fs.StringVar(&own, "variables-name", "sovereign-variables", "")
	fs.StringVar(&pack, "provider-variables-name", "provider-variables", "")
	fs.StringVar(&c.fqdn, "fqdn", os.Getenv("SOVEREIGN_FQDN"), "")
	fs.StringVar(&c.registry, "registry", os.Getenv("LOCAL_REGISTRY_HOST"), "")
	fs.StringVar(&c.frontDoor, "front-door", os.Getenv("FRONT_DOOR_HOSTS"), "")
	fs.StringVar(&c.secondaries, "secondary-kubeconfigs", "/secondary-kubeconfigs", "")
	if err := fs.Parse(args); err != nil || fs.NArg() != 0 || c.out == "" || c.namespace == "" || own == "" || pack == "" || c.fqdn == "" {
		return nil, errors.New(usage)
	}
	c.names = []string{pack, own}
	return run(ctx, c, proof.ExecKubectl)
}

// run writes the opening of every region, or none: a region that cannot be
// read or names no cloud API fails the whole, each such region by its name.
func run(ctx context.Context, c config, kubectl proof.Kubectl) ([]string, error) {
	var bad []error
	var evidence []string
	openings := map[string]string{}
	hosts, err := ownHosts(c)
	if err != nil {
		return nil, err
	}
	for _, r := range proof.Regions(c.secondaries) {
		vars, err := variables(ctx, c, r, kubectl)
		name := r.Name
		if k := vars[keyRegion]; k != "" {
			name += " (" + k + ")"
		}
		var rules, more []rule
		if err == nil {
			rules, err = cloud(vars)
		}
		if err == nil {
			more, err = needs(ctx, c, r, vars, kubectl)
		}
		rules = slices.Concat(rules, more, hosts)
		if err == nil {
			openings[r.Name], err = render(rules)
		}
		if err != nil {
			bad = append(bad, fmt.Errorf("region %s: %w", name, err))
			continue
		}
		evidence = append(evidence, fmt.Sprintf("region %s: stays open for its own cloud, certificates, mail, regions and the Sovereign's own hosts: %s", name, cmp.Or(strings.Join(open(rules), " "), "nothing")))
	}
	if len(bad) > 0 {
		return nil, errors.Join(bad...)
	}
	if err := os.MkdirAll(c.out, 0o750); err != nil {
		return nil, err
	}
	for region, text := range openings {
		if err := os.WriteFile(filepath.Join(c.out, region+".yaml"), []byte(text), 0o600); err != nil {
			return nil, err
		}
	}
	return evidence, nil
}

// variables reads the variables of one region from its own API server.
func variables(ctx context.Context, c config, r proof.Region, kubectl proof.Kubectl) (map[string]string, error) {
	all := map[string]string{}
	for _, name := range c.names {
		out, err := kubectl(ctx, r.Kubeconfig, nil, "-n", c.namespace, "get", "configmap", name, "--ignore-not-found", "-o", "json")
		if err != nil {
			return all, fmt.Errorf("its variables cannot be read: %w", err)
		}
		if len(bytes.TrimSpace(out)) == 0 {
			continue
		}
		var cm struct {
			Data map[string]string `json:"data"`
		}
		if err := json.Unmarshal(out, &cm); err != nil {
			return all, fmt.Errorf("ConfigMap %s/%s: %w", c.namespace, name, err)
		}
		maps.Copy(all, cm.Data)
	}
	return all, nil
}
