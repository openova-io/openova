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
//     came or changed after the hold was written. Cilium's operator writes its
//     verdict on the hold some time after the apply. A refusal fails every
//     check; a verdict that is not there yet fails only the check with --last,
//     which the step makes once, at the end of the window.
//     That check records from which source the hold is known to have stood
//     (proof.hold.<region>.knownFrom).
//   - report completes the record of what the hold does not prove
//     (step.egress-block-test.region.<region>.notProven) at the end of the
//     window with what the run did not judge, from the step's record files.
//   - release deletes the hold in every region and reads back that it is gone.
//
// A deny cannot carry a host name (EgressDenyRule has no toFQDNs), but it can
// select the labels of an outside identity: reserved:world, cidr:<range> and,
// for a host a rule of the region names, fqdn:<name> with the name as that rule
// writes it. A way out to a name or a narrow range is closed by that label. One
// without such a label (the world, a wide range, a pattern, a service, a group,
// a name that no label can carry) is closed by a deny of the whole world. Every
// closing holds for the Pods its policy selects and for no other: a Pod that
// the policy does not select got no way out from it, and a closing for it could
// only take a place of the list from it, such as its own cloud where the
// policy's range holds the cloud's address. Every closing excepts the ranges and
// the names of the hold's list; a pattern ("*.region.cloud.example") cannot be
// excepted, so the Pods of such a policy lose the hosts opened by pattern
// alone. A policy whose selector Cilium refuses counts as open to every place
// for its whole namespace, or for every Pod if it has none: an agent that took an
// earlier text of it still enforces that one, and its selector in the hold would
// make Cilium refuse the hold. Port 53 stays open to the world on the hold's own list and is left out
// of every closing. ICMP is no way to a registry and is not judged.
//
// A cluster that gives its Pods IPv6 is refused by close and check, with that
// reason. With both families Cilium labels an outside address
// reserved:world-ipv4 or reserved:world-ipv6 and not reserved:world, which is
// the label the closings select, and no way out by IPv6 is read here.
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
	"sync"
	"time"

	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/yaml"

	"github.com/openova-io/openova/core/cmd/sovereign-ops/internal/proof"
)

// Hold is the name of the hold's object in every region.
const Hold = "cutover-egress-block"

const (
	// wide is the shortest prefix that is closed as a range by its own label.
	wide         = 8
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
	// refused: Cilium refuses the policy for its selector.
	refused bool
}

// labelName is what Cilium accepts as a label's name, at most 63 characters. A
// policy that selects any other is refused as a whole.
var labelName = regexp.MustCompile(`^([A-Za-z0-9][-A-Za-z0-9_.]{0,61})?[A-Za-z0-9]$`)

// normal is a name as DNS compares it. The label of an address carries the
// name as the policy writes it, so a key is never built from the normal form.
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
				if labelName.MatchString(f.MatchName) {
					l.exceptKey("fqdn:" + f.MatchName)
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
// a name as the rule writes it, a range, or a word for one that has neither.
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
		for _, n := range []string{f.MatchName, f.MatchPattern} {
			if n != "" {
				names = append(names, n)
			}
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

// labelSource is what may stand in front of a label's key, before one colon.
var labelSource = regexp.MustCompile(`^[A-Za-z0-9]+$`)

// takes reports whether Cilium takes a selector as a policy writes it (Cilium
// 1.20: labels.ValidateLabelSelector). It refuses the whole policy for one that
// it does not take.
func takes(s *selector) bool {
	key := func(k string) bool {
		if source, name, ok := strings.Cut(k, ":"); ok {
			if !labelSource.MatchString(source) {
				return false
			}
			k = name
		}
		return len(validation.IsQualifiedName(k)) == 0
	}
	value := func(v string) bool { return len(validation.IsValidLabelValue(v)) == 0 }
	if s == nil {
		return true
	}
	for k, v := range s.MatchLabels {
		if !key(k) || !value(v) {
			return false
		}
	}
	for _, e := range s.MatchExpressions {
		switch e.Operator {
		case "In", "NotIn":
			if len(e.Values) == 0 {
				return false
			}
		case "Exists", "DoesNotExist":
			if len(e.Values) > 0 {
				return false
			}
		default:
			return false
		}
		if !key(e.Key) || slices.ContainsFunc(e.Values, func(v string) bool { return !value(v) }) {
			return false
		}
	}
	return true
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
	if slices.ContainsFunc(all, func(s spec) bool { return !takes(s.EndpointSelector) || !takes(s.PodSelector) }) {
		return []way{{id, "every place", l.world(subject(p, spec{}), ""), true}}
	}
	for _, s := range all {
		if s.NodeSelector != nil {
			continue
		}
		for _, r := range s.Egress {
			names, ranges, broad := places(r)
			for _, name := range names {
				n := normal(name)
				switch {
				case own != "" && (n == own || strings.HasSuffix(n, "."+own)):
				case strings.Contains(n, "*"):
					if !slices.Contains(l.patterns, n) {
						broad = append(broad, name)
					}
				case l.hasName(n):
				case !labelName.MatchString(name):
					broad = append(broad, name)
				default:
					out = append(out, way{id, name, l.world(subject(p, s), "fqdn:"+name), false})
				}
			}
			for _, c := range ranges {
				switch {
				case l.hasRange(c):
				case c.Addr().Is6():
					broad = append(broad, c.String())
				default:
					out = append(out, way{id, c.String(), l.world(subject(p, s), "cidr:"+c.String()), false})
				}
			}
			for _, b := range broad {
				out = append(out, way{id, b, l.world(subject(p, s), ""), false})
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

// The bounds of the repeats: a read that fails is tried reads times; the hold is
// deleted until it is read as gone, for releaseFor.
var (
	reads        = 3
	readPause    = 5 * time.Second
	releaseFor   = 75 * time.Second
	releasePause = 3 * time.Second
)

// callLimit ends one call of kubectl of the release. It is no --request-timeout:
// kubectl takes the login of its Pod only while no flag changes its client
// configuration. With that flag and no kubeconfig, as in the region the step
// runs in, it calls localhost:8080.
var callLimit = 15 * time.Second

// rest waits for d, or until ctx ends.
func rest(ctx context.Context, d time.Duration) {
	select {
	case <-ctx.Done():
	case <-time.After(d):
	}
}

// patient repeats a read that got no answer: one lost call is no way out. An
// answer (the kind is not served, the object does not exist) is not repeated.
func patient(kubectl proof.Kubectl) proof.Kubectl {
	return func(ctx context.Context, kubeconfig string, stdin []byte, args ...string) (out []byte, err error) {
		for i := range reads {
			if i > 0 {
				rest(ctx, readPause)
			}
			out, err = kubectl(ctx, kubeconfig, stdin, args...)
			if err == nil || ctx.Err() != nil || absent.MatchString(err.Error()) || strings.Contains(err.Error(), "NotFound") {
				break
			}
		}
		return out, err
	}
}

// Release deletes the hold of region r and reads back that it is gone, again
// and again for releaseFor. Only the read decides: a delete that is refused or
// whose answer is lost leaves the region closed or not, and the read tells. That
// the region does not serve the kind is a release only where no hold was sent to
// it (applied): an API server that starts answers so too, with the hold in place.
func Release(ctx context.Context, kubectl proof.Kubectl, r proof.Region, applied bool) error {
	call := func(args ...string) ([]byte, error) {
		ctx, cancel := context.WithTimeout(ctx, callLimit)
		defer cancel()
		return kubectl(ctx, r.Kubeconfig, nil, append(args, "--ignore-not-found=true")...)
	}
	for end := time.Now().Add(releaseFor); ; rest(ctx, releasePause) {
		_, derr := call("delete", clusterWide, Hold, "--wait=false")
		left, err := call("get", clusterWide, Hold, "-o", "name")
		switch {
		case err == nil && len(bytes.TrimSpace(left)) == 0, err != nil && !applied && absent.MatchString(err.Error()):
			return nil
		case err != nil:
			err = fmt.Errorf("the hold cannot be read back, so the region may still be closed: %w", err)
		case derr != nil:
			err = fmt.Errorf("the hold is still there, the region is closed: %w", derr)
		default:
			err = errors.New("the hold is still there after its delete, the region is closed")
		}
		if ctx.Err() != nil || !time.Now().Before(end) {
			return err
		}
	}
}

// oneFamily fails for a region whose Cilium gives Pods IPv6, and where that
// cannot be read. Cilium's agent and operator take the setting from this
// ConfigMap; a missing key is no "false", for the agent's own default is true.
func oneFamily(ctx context.Context, kubectl proof.Kubectl, r proof.Region) error {
	raw, err := kubectl(ctx, r.Kubeconfig, nil, "get", "configmap", "cilium-config", "-n", "kube-system", "-o", "json")
	if err != nil {
		return fmt.Errorf("whether its Pods have IPv6 cannot be read: %w", err)
	}
	var cm struct {
		Data map[string]string `json:"data"`
	}
	if err := json.Unmarshal(raw, &cm); err != nil {
		return fmt.Errorf("whether its Pods have IPv6 cannot be read: %w", err)
	}
	if v := cm.Data["enable-ipv6"]; v != "false" {
		return fmt.Errorf("its Pods have IPv6 (enable-ipv6 is %q in ConfigMap kube-system/cilium-config), and the hold closes a cluster of IPv4 alone", v)
	}
	return nil
}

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
// evidence is the list of what stays open, the second what the hold does not
// prove, the rest each way that is closed.
func Close(ctx context.Context, kubectl proof.Kubectl, r proof.Region, own, manifest string) ([]string, error) {
	if err := oneFamily(ctx, kubectl, r); err != nil {
		return nil, err
	}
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
	evidence := []string{strings.Join(l.open(), " "), strings.Join(l.unproven(ways), "; ")}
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

// unproven names what a hold that stands does not prove in its region.
func (l *allowed) unproven(ways []way) []string {
	out := []string{
		"Pods on the host network (no policy for Pods selects them; the step names them and judges their image hosts)",
		"port 53 and ICMP, which stay open to every address",
		"a host that shares its address with a host of the list",
	}
	if len(l.patterns) > 0 {
		p := slices.Clone(l.patterns)
		slices.Sort(p)
		out = append(out, "every service of the cloud whose name fits "+strings.Join(slices.Compact(p), " or "))
	}
	for _, w := range ways {
		if w.refused {
			out = append(out, "which text of "+w.policy+" the agents enforce (Cilium refuses its selector; the hold closes every place to all Pods it could select)")
		}
	}
	return append(out,
		"an earlier text of a policy that Cilium refuses for another reason than its selector",
		"what a policy opens between two reads of the policies, and after the last one",
		"the image of a CronJob that has no Pod during the step",
		"the state of the network agents (the hold's object and its condition are read, no agent is asked)")
}

// Check fails with every way out of region r that its live hold does not close,
// and for a hold that Cilium refuses. The last check of the window also fails
// while Cilium has not said that the hold is valid. The answer names the source
// of each thing it says about the hold.
func Check(ctx context.Context, kubectl proof.Kubectl, r proof.Region, own string, last bool) (string, error) {
	if err := oneFamily(ctx, kubectl, r); err != nil {
		return "", err
	}
	raw, err := kubectl(ctx, r.Kubeconfig, nil, "get", clusterWide, Hold, "-o", "json")
	if err != nil {
		return "", fmt.Errorf("the hold cannot be read: %w", err)
	}
	var hold policy
	if err := json.Unmarshal(raw, &hold); err != nil {
		return "", fmt.Errorf("the hold cannot be read: %w", err)
	}
	valid := false
	for _, c := range hold.Status.Conditions {
		if c.Type == "Valid" && c.Status == "False" {
			return "", fmt.Errorf("the hold is refused by Cilium: %s", c.Message)
		}
		valid = valid || (c.Type == "Valid" && c.Status == "True")
	}
	if last && !valid {
		return "", errors.New("the hold has no word of Cilium that it is valid, so nothing shows that it closed the region")
	}
	l, err := listOf(hold.Spec)
	if err != nil {
		return "", err
	}
	ways, err := l.foreign(ctx, kubectl, r, own)
	if err != nil {
		return "", err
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
	if len(bad) > 0 {
		return "", errors.Join(bad...)
	}
	word := "Cilium's operator has given no word on it yet"
	if valid {
		word = "Cilium's operator calls it valid (condition Valid of the hold's object)"
	}
	return fmt.Sprintf("no policy opens a way out beside the list; %d closings stand in the hold as read back from the region's API server; %s; no agent was asked what it enforces", len(live), word), nil
}

const usage = "usage: egress-ways --phase close --region <name> --manifest <file> --fqdn <fqdn> [--secondary-kubeconfigs <dir>] | --phase check --fqdn <fqdn> [--last --run <id>] [--regions <names>] [--secondary-kubeconfigs <dir>] | --phase report --run <id> --work <dir> [--front-door <judged>] [--regions <names>] [--secondary-kubeconfigs <dir>] | --phase release [--applied <names>] [--regions <names>] [--secondary-kubeconfigs <dir>]; check --last and report write to [--status-namespace <ns>] [--status-configmap <name>]"

// Main is the subcommand egress-ways.
func Main(ctx context.Context, args []string, stderr io.Writer) ([]string, error) {
	return run(ctx, args, stderr, proof.ExecKubectl)
}

func run(ctx context.Context, args []string, stderr io.Writer, kubectl proof.Kubectl) ([]string, error) {
	var phase, region, regions, manifest, own, dir, applied, work, frontDoor string
	var last bool
	status := recorder{kubectl: kubectl, log: stderr}
	fs := flag.NewFlagSet("egress-ways", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.StringVar(&phase, "phase", "", "")
	fs.StringVar(&region, "region", "", "")
	fs.StringVar(&regions, "regions", "", "")
	fs.StringVar(&manifest, "manifest", "", "")
	fs.StringVar(&applied, "applied", "", "")
	fs.BoolVar(&last, "last", false, "")
	fs.StringVar(&work, "work", "", "")
	fs.StringVar(&frontDoor, "front-door", "", "")
	fs.StringVar(&status.run, "run", "", "")
	fs.StringVar(&status.namespace, "status-namespace", os.Getenv("CUTOVER_NAMESPACE"), "")
	fs.StringVar(&status.name, "status-configmap", os.Getenv("STATUS_CONFIGMAP"), "")
	fs.StringVar(&own, "fqdn", os.Getenv("SOVEREIGN_FQDN"), "")
	fs.StringVar(&dir, "secondary-kubeconfigs", "/secondary-kubeconfigs", "")
	err := fs.Parse(args)
	records := last || phase == "report"
	if err != nil || fs.NArg() != 0 || (own == "" && (phase == "close" || phase == "check")) ||
		!slices.Contains([]string{"close", "check", "report", "release"}, phase) || (phase == "close") != (region != "" && manifest != "") ||
		(last && phase != "check") || (applied != "" && phase != "release") ||
		records != (status.run != "") || (records && (status.namespace == "" || status.name == "")) ||
		(phase == "report") != (work != "") || (frontDoor != "" && phase != "report") {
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
		evidence, err := Close(ctx, patient(kubectl), r, own, manifest)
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
	judge := func(r proof.Region) (string, error) {
		switch phase {
		case "release":
			return "the hold is gone", Release(ctx, kubectl, r, slices.Contains(strings.Fields(applied), r.Name))
		case "report":
			return notJudged(work, r.Name, frontDoor != "")
		}
		return Check(ctx, patient(kubectl), r, own, last)
	}
	// The regions side by side: one that does not answer holds up no other.
	said, bad := make([]string, len(names)), make([]error, len(names))
	var all sync.WaitGroup
	for i, n := range names {
		all.Go(func() {
			r, err := find(n)
			if err != nil {
				bad[i] = err
				return
			}
			if said[i], err = judge(r); err != nil {
				said[i], bad[i] = "", fmt.Errorf("region %s: %w", n, err)
				return
			}
			if phase != "report" {
				said[i] = "region " + n + ": " + said[i]
			}
		})
	}
	all.Wait()
	for i, n := range names {
		switch {
		case bad[i] != nil:
		case last:
			status.record(ctx, "at the end of the window", "proof.hold."+n+".knownFrom", said[i])
		case phase == "report":
			status.record(ctx, "region "+n+": not judged", "step.egress-block-test.region."+n+".notProven", said[i])
		}
	}
	return slices.DeleteFunc(said, func(s string) bool { return s == "" }), errors.Join(bad...)
}
