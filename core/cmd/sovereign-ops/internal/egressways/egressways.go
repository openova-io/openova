// Package egressways makes the deny-egress hold of the step egress-block-test
// true for every Pod of a region, whatever its other policies allow.
//
// The hold is one CiliumClusterwideNetworkPolicy that allows a list and nothing
// else. Allows of several policies add up, so by itself it closes nothing that
// another policy opens. A deny wins over every allow. The subcommand reads
// every policy of a region (CiliumClusterwideNetworkPolicy,
// CiliumNetworkPolicy, NetworkPolicy), finds each way out that is not on the
// hold's own list, and writes a deny for it into the hold's ONE object, as
// entries of its field specs. No other object is changed, so the Git reconciler
// puts nothing back, and deleting the hold brings every way back at once.
//
//   - close adds the closings to the manifest of a hold, before it is applied.
//   - check reads each region's live hold and policies again and fails with the
//     name of every way out that the live hold does not close: a policy that
//     came or changed after the hold was written.
//
// A deny cannot carry a host name (EgressDenyRule has no toFQDNs), but it can
// select the labels of an outside identity: reserved:world, cidr:<range> and,
// for a host a rule of the region names, fqdn:<name>. A way out to a name or a
// narrow range is closed for every Pod. One without such a name (the world, a
// wide range, a pattern, a service, a group) is closed for the Pods its policy
// selects, by a deny of the whole world. Every closing excepts the ranges and
// the names of the hold's list; a pattern ("*.region.cloud.example") cannot be
// excepted, so the Pods of such a policy lose the hosts opened by pattern
// alone. Port 53 stays open to the world on the hold's own list and is left out
// of every closing. ICMP is no way to a registry and is not judged.
//
// Pods on the host network are the node to Cilium: no policy with an
// endpointSelector selects them, and the hold says nothing about them.
package egressways

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/netip"
	"os"
	"regexp"
	"slices"
	"strings"

	"sigs.k8s.io/yaml"

	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/proof"
)

// Hold is the name of the hold's object in every region.
const Hold = "cutover-egress-block"

const (
	// wide is the shortest prefix that is closed as a range for every Pod.
	wide = 8
	// longest is what a label key may have after its source.
	longest      = 63
	namespaceKey = "k8s:io.kubernetes.pod.namespace"
	// clusterWide is the kind of the hold, whose policies have no namespace.
	clusterWide = "ciliumclusterwidenetworkpolicies.cilium.io"
)

// The parts of a policy that decide where its Pods may go. A nil list is an
// absent one: a rule without any To list allows every place.
type (
	policy struct {
		Metadata struct {
			Name      string `json:"name"`
			Namespace string `json:"namespace"`
		} `json:"metadata"`
		Spec   *spec  `json:"spec"`
		Specs  []spec `json:"specs"`
		Status struct {
			Conditions []struct {
				Type    string `json:"type"`
				Status  string `json:"status"`
				Message string `json:"message"`
			} `json:"conditions"`
		} `json:"status"`
	}
	spec struct {
		EndpointSelector *selector `json:"endpointSelector,omitempty"`
		NodeSelector     *selector `json:"nodeSelector,omitempty"`
		PodSelector      *selector `json:"podSelector,omitempty"`
		Egress           []egress  `json:"egress,omitempty"`
		EgressDeny       []egress  `json:"egressDeny,omitempty"`
	}
	selector struct {
		MatchLabels      map[string]string `json:"matchLabels,omitempty"`
		MatchExpressions []expression      `json:"matchExpressions,omitempty"`
	}
	expression struct {
		Key      string   `json:"key"`
		Operator string   `json:"operator"`
		Values   []string `json:"values,omitempty"`
	}
	egress struct {
		ToEndpoints []selector `json:"toEndpoints,omitempty"`
		ToCIDR      []string   `json:"toCIDR,omitempty"`
		ToCIDRSet   []struct {
			CIDR         string    `json:"cidr"`
			CIDRGroupRef string    `json:"cidrGroupRef"`
			GroupSel     *selector `json:"cidrGroupSelector"`
		} `json:"toCIDRSet,omitempty"`
		ToEntities []string          `json:"toEntities,omitempty"`
		ToServices []json.RawMessage `json:"toServices,omitempty"`
		ToGroups   []json.RawMessage `json:"toGroups,omitempty"`
		ToNodes    []json.RawMessage `json:"toNodes,omitempty"`
		ToFQDNs    []fqdn            `json:"toFQDNs,omitempty"`
		ToPorts    []ports           `json:"toPorts,omitempty"`
		ICMPs      []json.RawMessage `json:"icmps,omitempty"`
		// To and Ports are those of a NetworkPolicy.
		To    []peer `json:"to,omitempty"`
		Ports []struct {
			Port    any  `json:"port"`
			EndPort *int `json:"endPort"`
		} `json:"ports,omitempty"`
	}
	fqdn struct {
		MatchName    string `json:"matchName"`
		MatchPattern string `json:"matchPattern"`
	}
	ports struct {
		Ports []port `json:"ports"`
	}
	port struct {
		Port     string `json:"port"`
		EndPort  int    `json:"endPort,omitempty"`
		Protocol string `json:"protocol,omitempty"`
	}
	peer struct {
		IPBlock *struct {
			CIDR string `json:"cidr"`
		} `json:"ipBlock"`
	}
)

// but53 is every port except 53, on every protocol with ports.
var but53 = []ports{{Ports: []port{{"1", 52, "ANY"}, {"54", 65535, "ANY"}}}}

// allowed is the hold's list: the places that stay open to every Pod.
type allowed struct {
	ranges   []netip.Prefix
	names    []string
	patterns []string
	// except are the expressions by which every closing leaves the list open.
	except []expression
}

// way is one way out that is not on the list, and what closes it.
type way struct {
	policy, target string
	closing        spec
}

func normal(name string) string {
	return strings.TrimSuffix(strings.ToLower(strings.TrimSpace(name)), ".")
}

// listOf reads the hold's list from its allow rules.
func listOf(hold *spec) (allowed, error) {
	var l allowed
	if hold == nil || hold.EndpointSelector == nil || len(hold.EndpointSelector.MatchLabels)+len(hold.EndpointSelector.MatchExpressions) != 0 {
		return l, errors.New("the hold does not select every Pod")
	}
	if len(hold.Egress) == 0 {
		return l, errors.New("the hold holds no list of what stays open")
	}
	for _, r := range hold.Egress {
		if len(r.ToCIDRSet)+len(r.ToServices)+len(r.ToGroups) > 0 || slices.Contains(r.ToEntities, "world") || slices.Contains(r.ToEntities, "all") {
			return l, errors.New("the hold opens a place this command cannot name")
		}
		if everywhere(r) && !only53(r) {
			return l, errors.New("the hold opens every place on a port other than 53")
		}
		for _, c := range r.ToCIDR {
			p, err := netip.ParsePrefix(c)
			if err != nil {
				return l, fmt.Errorf("the hold: %q is no range", c)
			}
			l.ranges = append(l.ranges, p.Masked())
			if p.Addr().Is4() {
				l.exceptKey("cidr:" + p.Masked().String())
			}
		}
		for _, f := range r.ToFQDNs {
			if n := normal(f.MatchName); n != "" {
				l.names = append(l.names, n)
				if len(n) <= longest {
					l.exceptKey("fqdn:" + n)
				}
			}
			if n := normal(f.MatchPattern); n != "" {
				l.patterns = append(l.patterns, n)
			}
		}
	}
	// The API server is never a place to close, also when it lies outside.
	l.exceptKey("reserved:kube-apiserver")
	return l, nil
}

func (l *allowed) exceptKey(k string) {
	e := expression{Key: k, Operator: "DoesNotExist"}
	if !slices.ContainsFunc(l.except, func(x expression) bool { return x.Key == k }) {
		l.except = append(l.except, e)
	}
}

// covers reports whether a pattern of the list admits name, as Cilium reads
// it: "*" stands for characters of one label, "**." in front for one label or
// several.
func covers(pattern, name string) bool {
	re := ""
	if rest, ok := strings.CutPrefix(pattern, "**."); ok {
		pattern, re = rest, `([-a-z0-9_]+\.)+`
	}
	re += strings.ReplaceAll(regexp.QuoteMeta(pattern), `\*`, `[-a-z0-9_]*`)
	return regexp.MustCompile("^" + re + "$").MatchString(name)
}

func (l *allowed) hasName(n string) bool {
	return slices.Contains(l.names, n) || slices.ContainsFunc(l.patterns, func(p string) bool { return covers(p, n) })
}

func (l *allowed) hasRange(p netip.Prefix) bool {
	return slices.ContainsFunc(l.ranges, func(r netip.Prefix) bool { return r.Bits() <= p.Bits() && r.Contains(p.Addr()) })
}

// everywhere reports a rule that names no place, which allows every one. A rule
// of ICMP types alone opens no port.
func everywhere(r egress) bool {
	return r.ToEndpoints == nil && r.ToCIDR == nil && r.ToCIDRSet == nil && r.ToEntities == nil && r.ToServices == nil &&
		r.ToGroups == nil && r.ToNodes == nil && r.ToFQDNs == nil && len(r.To) == 0 && (len(r.ICMPs) == 0 || len(r.ToPorts) > 0)
}

// only53 reports a rule that opens nothing but port 53.
func only53(r egress) bool {
	n := 0
	for _, t := range r.ToPorts {
		if len(t.Ports) == 0 {
			return false
		}
		for _, p := range t.Ports {
			if n++; p.Port != "53" || (p.EndPort != 0 && p.EndPort != 53) {
				return false
			}
		}
	}
	for _, p := range r.Ports {
		if n++; fmt.Sprint(p.Port) != "53" || (p.EndPort != nil && *p.EndPort != 53) {
			return false
		}
	}
	return n > 0
}

// inside are the reserved identities that are no place outside the cluster.
var inside = []string{"host", "remote-node", "kube-apiserver", "ingress", "health", "init", "unmanaged"}

// outside reports a toEndpoints selector on the raw labels of an identity that
// may lie outside: every other selector takes Pods only.
func outside(s selector) bool {
	raw := func(k string) bool {
		k = strings.TrimPrefix(k, "any:")
		return strings.HasPrefix(k, "reserved") || strings.HasPrefix(k, "cidr:") || strings.HasPrefix(k, "fqdn:")
	}
	in := func(k string) bool {
		n, ok := strings.CutPrefix(k, "reserved:")
		return ok && slices.Contains(inside, n)
	}
	found := false
	for k := range s.MatchLabels {
		if in(k) {
			return false
		}
		found = found || raw(k)
	}
	for _, e := range s.MatchExpressions {
		if in(e.Key) && (e.Operator == "Exists" || e.Operator == "In") {
			return false
		}
		found = found || raw(e.Key)
	}
	return found
}

// places returns every place a rule allows that may lie outside the cluster:
// a name, a range, or a word for one that has neither ("" is none).
func places(r egress) (names []string, ranges []netip.Prefix, broad []string) {
	if only53(r) {
		return nil, nil, nil
	}
	if everywhere(r) {
		return nil, nil, []string{"every place"}
	}
	cidr := func(c string) {
		p, err := netip.ParsePrefix(c)
		if a, aerr := netip.ParseAddr(c); err != nil && aerr == nil {
			p, err = netip.PrefixFrom(a, a.BitLen()), nil
		}
		if err != nil || p.Bits() < wide {
			broad = append(broad, c)
			return
		}
		ranges = append(ranges, p.Masked())
	}
	for _, c := range r.ToCIDR {
		cidr(c)
	}
	for _, c := range r.ToCIDRSet {
		if c.CIDRGroupRef != "" || c.GroupSel != nil {
			broad = append(broad, "a range group")
			continue
		}
		cidr(c.CIDR)
	}
	for _, p := range r.To {
		if p.IPBlock != nil {
			cidr(p.IPBlock.CIDR)
		}
	}
	for _, e := range r.ToEntities {
		if e == "all" || strings.HasPrefix(e, "world") {
			broad = append(broad, "the entity "+e)
		}
	}
	if len(r.ToServices) > 0 {
		broad = append(broad, "a service")
	}
	if len(r.ToGroups) > 0 {
		broad = append(broad, "a cloud group")
	}
	if slices.ContainsFunc(r.ToEndpoints, outside) {
		broad = append(broad, "an identity outside the cluster")
	}
	for _, f := range r.ToFQDNs {
		if n := normal(f.MatchName); n != "" {
			names = append(names, n)
		}
		if n := normal(f.MatchPattern); n != "" {
			names = append(names, n)
		}
	}
	return names, ranges, broad
}

// world is a deny of every place outside but the list, or of the one label.
func (l *allowed) world(subject selector, label string) spec {
	to := selector{MatchLabels: map[string]string{"reserved:world": ""}}
	if label != "" {
		to.MatchExpressions = append(to.MatchExpressions, expression{Key: label, Operator: "Exists"})
	}
	to.MatchExpressions = append(to.MatchExpressions, l.except...)
	return spec{EndpointSelector: &subject, EgressDeny: []egress{{ToEndpoints: []selector{to}, ToPorts: but53}}}
}

// subject selects the Pods a policy's spec selects, in a cluster-wide policy.
func subject(p policy, s spec) selector {
	from := s.EndpointSelector
	if from == nil {
		from = s.PodSelector
	}
	out := selector{}
	if from != nil {
		out.MatchExpressions = from.MatchExpressions
		for k, v := range from.MatchLabels {
			if p.Metadata.Namespace != "" && strings.HasSuffix(k, "io.kubernetes.pod.namespace") {
				continue
			}
			if out.MatchLabels == nil {
				out.MatchLabels = map[string]string{}
			}
			out.MatchLabels[k] = v
		}
	}
	if p.Metadata.Namespace != "" {
		if out.MatchLabels == nil {
			out.MatchLabels = map[string]string{}
		}
		out.MatchLabels[namespaceKey] = p.Metadata.Namespace
	}
	return out
}

// ways returns the ways out of one policy that are not on the list. own is the
// Sovereign's domain, whose hosts are its own.
func (l *allowed) ways(kind string, p policy, own string) []way {
	id := kind + " " + p.Metadata.Name
	if p.Metadata.Namespace != "" {
		id = kind + " " + p.Metadata.Namespace + "/" + p.Metadata.Name
	}
	var out []way
	all := slices.Clone(p.Specs)
	if p.Spec != nil {
		all = append([]spec{*p.Spec}, all...)
	}
	for _, s := range all {
		if s.NodeSelector != nil {
			continue
		}
		for _, r := range s.Egress {
			names, ranges, broad := places(r)
			for _, n := range names {
				switch {
				case own != "" && (n == own || strings.HasSuffix(n, "."+own)):
				case strings.Contains(n, "*"):
					if !slices.Contains(l.patterns, n) {
						broad = append(broad, n)
					}
				case l.hasName(n):
				case len(n) > longest:
					broad = append(broad, n)
				default:
					out = append(out, way{id, n, l.world(selector{}, "fqdn:"+n)})
				}
			}
			for _, c := range ranges {
				switch {
				case l.hasRange(c):
				case c.Addr().Is6():
					broad = append(broad, c.String())
				default:
					out = append(out, way{id, c.String(), l.world(selector{}, "cidr:"+c.String())})
				}
			}
			for _, b := range broad {
				out = append(out, way{id, b, l.world(subject(p, s), "")})
			}
		}
	}
	return out
}

// kinds are the policies that allow a Pod a way out. The last one, of another
// tier than Cilium's own, could win over a deny; it is served only where its
// CRD is installed.
var kinds = []struct{ resource, short string }{
	{clusterWide, "CiliumClusterwideNetworkPolicy"},
	{"ciliumnetworkpolicies.cilium.io", "CiliumNetworkPolicy"},
	{"networkpolicies.networking.k8s.io", "NetworkPolicy"},
	{"clusternetworkpolicies.policy.networking.k8s.io", "ClusterNetworkPolicy"},
}

// absent is kubectl's answer for a kind the API server does not serve.
var absent = regexp.MustCompile(`(?i)the server doesn't have a resource type|could not find the requested resource|no matches for kind`)

// foreign reads every policy of region r and returns the ways out that are not
// on the list, by policy. A list that cannot be read is an error.
func (l *allowed) foreign(ctx context.Context, kubectl proof.Kubectl, r proof.Region, own string) ([]way, error) {
	var out []way
	for i, k := range kinds {
		raw, err := kubectl(ctx, r.Kubeconfig, nil, "get", k.resource, "-A", "-o", "json")
		if err != nil {
			if i > 0 && absent.MatchString(err.Error()) {
				continue
			}
			return nil, fmt.Errorf("its %s objects cannot be listed: %w", k.short, err)
		}
		var list struct {
			Items []policy `json:"items"`
		}
		if err := json.Unmarshal(raw, &list); err != nil {
			return nil, fmt.Errorf("its %s objects cannot be read: %w", k.short, err)
		}
		for _, p := range list.Items {
			switch {
			case k.short == "ClusterNetworkPolicy":
				if p.Spec != nil && len(p.Spec.Egress) > 0 {
					return nil, fmt.Errorf("%s %s has egress rules of another tier, which no deny of the hold closes", k.short, p.Metadata.Name)
				}
			case k.resource == clusterWide && p.Metadata.Name == Hold:
			default:
				out = append(out, l.ways(k.short, p, own)...)
			}
		}
	}
	return out, nil
}

// text is a closing as the comparison and the manifest hold it.
func text(s spec) string {
	b, _ := json.Marshal(s)
	return string(b)
}

// Close appends the closings of region r to the hold in manifest. The first
// evidence is the list of what stays open, the rest each way that is closed.
func Close(ctx context.Context, kubectl proof.Kubectl, r proof.Region, own, manifest string) ([]string, error) {
	raw, err := os.ReadFile(manifest) //nolint:gosec // G304: the manifest the step wrote
	if err != nil {
		return nil, err
	}
	var hold policy
	if err := yaml.Unmarshal(raw, &hold); err != nil {
		return nil, fmt.Errorf("%s: %w", manifest, err)
	}
	if hold.Metadata.Name != Hold || len(hold.Specs) > 0 {
		return nil, fmt.Errorf("%s holds no %s without closings", manifest, Hold)
	}
	l, err := listOf(hold.Spec)
	if err != nil {
		return nil, err
	}
	ways, err := l.foreign(ctx, kubectl, r, own)
	if err != nil {
		return nil, err
	}
	evidence := []string{strings.Join(l.open(), " ")}
	var closings []string
	for _, w := range ways {
		evidence = append(evidence, "closed for the hold: "+w.target+", opened by "+w.policy)
		if t := text(w.closing); !slices.Contains(closings, t) {
			closings = append(closings, t)
		}
	}
	if len(closings) == 0 {
		return evidence, nil
	}
	out := bytes.TrimRight(raw, "\n")
	// JSON is YAML: each closing is one item of the top-level list specs.
	out = append(out, "\nspecs:\n  - "+strings.Join(closings, "\n  - ")+"\n"...)
	return evidence, os.WriteFile(manifest, out, 0o600)
}

// open names the list: ranges, names, patterns, and port 53 everywhere.
func (l *allowed) open() []string {
	var out []string
	for _, r := range l.ranges {
		out = append(out, r.String())
	}
	out = append(append(out, l.names...), l.patterns...)
	slices.Sort(out)
	return append(slices.Compact(out), "port-53-everywhere")
}

// Check fails with every way out of region r that its live hold does not close.
func Check(ctx context.Context, kubectl proof.Kubectl, r proof.Region, own string) (int, error) {
	raw, err := kubectl(ctx, r.Kubeconfig, nil, "get", clusterWide, Hold, "-o", "json")
	if err != nil {
		return 0, fmt.Errorf("the hold cannot be read: %w", err)
	}
	var hold policy
	if err := json.Unmarshal(raw, &hold); err != nil {
		return 0, fmt.Errorf("the hold cannot be read: %w", err)
	}
	for _, c := range hold.Status.Conditions {
		if c.Type == "Valid" && c.Status == "False" {
			return 0, fmt.Errorf("the hold is refused by Cilium: %s", c.Message)
		}
	}
	l, err := listOf(hold.Spec)
	if err != nil {
		return 0, err
	}
	ways, err := l.foreign(ctx, kubectl, r, own)
	if err != nil {
		return 0, err
	}
	live := map[string]bool{}
	for _, s := range hold.Specs {
		live[text(s)] = true
	}
	var bad []error
	for _, w := range ways {
		if !live[text(w.closing)] {
			bad = append(bad, fmt.Errorf("%s opens a way out to %s that the hold does not close", w.policy, w.target))
		}
	}
	return len(live), errors.Join(bad...)
}

const usage = "usage: egress-ways --phase close --region <name> --manifest <file> --fqdn <fqdn> [--secondary-kubeconfigs <dir>] | --phase check --fqdn <fqdn> [--regions <names>] [--secondary-kubeconfigs <dir>]"

// Main is the subcommand egress-ways.
func Main(ctx context.Context, args []string, stderr io.Writer) ([]string, error) {
	return run(ctx, args, stderr, proof.ExecKubectl)
}

func run(ctx context.Context, args []string, stderr io.Writer, kubectl proof.Kubectl) ([]string, error) {
	var phase, region, regions, manifest, own, dir string
	fs := flag.NewFlagSet("egress-ways", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.StringVar(&phase, "phase", "", "")
	fs.StringVar(&region, "region", "", "")
	fs.StringVar(&regions, "regions", "", "")
	fs.StringVar(&manifest, "manifest", "", "")
	fs.StringVar(&own, "fqdn", os.Getenv("SOVEREIGN_FQDN"), "")
	fs.StringVar(&dir, "secondary-kubeconfigs", "/secondary-kubeconfigs", "")
	if err := fs.Parse(args); err != nil || fs.NArg() != 0 || own == "" ||
		(phase != "close" && phase != "check") || (phase == "close") != (region != "" && manifest != "") {
		return nil, errors.New(usage)
	}
	own = normal(own)
	known := proof.Regions(dir)
	find := func(name string) (proof.Region, error) {
		i := slices.IndexFunc(known, func(r proof.Region) bool { return r.Name == name })
		if i < 0 {
			return proof.Region{}, fmt.Errorf("region %s: no kubeconfig names it", name)
		}
		return known[i], nil
	}
	if phase == "close" {
		r, err := find(region)
		if err != nil {
			return nil, err
		}
		evidence, err := Close(ctx, kubectl, r, own, manifest)
		if err != nil {
			return evidence, fmt.Errorf("region %s: %w", region, err)
		}
		return evidence, nil
	}
	names := strings.Fields(regions)
	if len(names) == 0 {
		for _, r := range known {
			names = append(names, r.Name)
		}
	}
	var evidence []string
	var bad []error
	for _, n := range names {
		r, err := find(n)
		closed := 0
		if err == nil {
			if closed, err = Check(ctx, kubectl, r, own); err != nil {
				err = fmt.Errorf("region %s: %w", n, err)
			}
		}
		if err != nil {
			bad = append(bad, err)
			continue
		}
		evidence = append(evidence, fmt.Sprintf("region %s: no policy opens a way out beside the list; %d closings hold", n, closed))
	}
	return evidence, errors.Join(bad...)
}
