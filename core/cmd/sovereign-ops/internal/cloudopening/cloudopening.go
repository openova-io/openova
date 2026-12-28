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
// A region that names neither ranges nor endpoints, or no object storage, is an
// error with the region's name, found before the hold begins: without them its
// disks and its archives stop for as long as the hold lasts.
package cloudopening

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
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
	keyRegion    = "SOVEREIGN_REGION_KEY"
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
	ranges, _, err := list(vars, keyRanges)
	if err != nil {
		return "", err
	}
	endpoints, stated, err := list(vars, keyEndpoints)
	if err != nil {
		return "", err
	}
	if len(ranges) == 0 && !stated {
		return "", fmt.Errorf("its variables name no cloud API: %s holds no range and %s is absent or empty (its provider pack writes the second)", keyRanges, keyEndpoints)
	}
	var rules []rule
	for _, r := range ranges {
		p, err := netip.ParsePrefix(r)
		if err != nil {
			return "", fmt.Errorf("%s: %q is no address range", keyRanges, r)
		}
		if p.Bits() < widest {
			return "", fmt.Errorf("%s: the range %s is wider than /%d", keyRanges, r, widest)
		}
	}
	if len(ranges) > 0 {
		rules = append(rules, rule{ToCIDR: ranges})
	}
	for _, e := range endpoints {
		r, err := endpoint(e)
		if err != nil {
			return "", fmt.Errorf("%s: %w", keyEndpoints, err)
		}
		rules = append(rules, r...)
	}
	r, err := endpoint(strings.TrimSpace(vars[keyStorage]))
	if err != nil {
		return "", fmt.Errorf("its object storage, %s: %w", keyStorage, err)
	}
	rules = append(rules, r...)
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

const usage = "usage: cloud-opening --out <dir> [--variables-namespace <ns>] [--variables-name <configmap>] [--provider-variables-name <configmap>] [--secondary-kubeconfigs <dir>]"

// config is what cloud-opening is run with.
type config struct {
	out, secondaries, namespace string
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
	fs.StringVar(&c.secondaries, "secondary-kubeconfigs", "/secondary-kubeconfigs", "")
	if err := fs.Parse(args); err != nil || fs.NArg() != 0 || c.out == "" || c.namespace == "" || own == "" || pack == "" {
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
	for _, r := range proof.Regions(c.secondaries) {
		vars, err := variables(ctx, c, r, kubectl)
		name := r.Name
		if k := vars[keyRegion]; k != "" {
			name += " (" + k + ")"
		}
		if err == nil {
			openings[r.Name], err = Opening(vars)
		}
		if err != nil {
			bad = append(bad, fmt.Errorf("region %s: %w", name, err))
			continue
		}
		evidence = append(evidence, fmt.Sprintf("region %s: %d rules open its own cloud", name, strings.Count(openings[r.Name], "\n")))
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
