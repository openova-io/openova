package main

// compare checks the flow report of the 24-hour audit run against the
// CiliumClusterwideNetworkPolicy objects that bp-network-policies renders. It
// fails on either gap:
//
//	unadmitted   a row of the report whose subject (the source of an egress
//	             row, the destination of an ingress row) is a pod of a
//	             namespace under default deny, that no rule of the policies
//	             admits, and that neither a row of intended-denials.yaml nor a
//	             deny row of policy-dials.yaml names
//	unexercised  an ingress or egress rule of an allow-<namespace> policy that
//	             admits no row of the report and no allow row of
//	             policy-dials.yaml
//
// The namespaces under default deny are the values of the In expression of
// policy baseline-default-deny (chart value enforcedNamespaces). A row whose
// subject carries the label access.openova.io/session is a session pod: the
// allow policies never select it and the session fence (check ACC-G05) judges
// it, so it is counted and left out. The same-namespace rule that the chart's
// helper writes into every allow policy (one selector of only the namespace
// label of the policy's own namespace) is the chart's, not a decision of the
// run: it is counted and left out of the second gap.
//
// A rule admits a row as Cilium judges it: the rule's selector of the subject
// (endpointSelector) matches the subject's labels, its ports (none: every
// port; a rule with ports admits no ICMP) hold the row's protocol and port, and
// its peers (none: every peer) hold the row's peer, and no ingressDeny or
// egressDeny rule of a selecting policy matches the row. A selector that does
// not name io.cilium.k8s.policy.cluster matches only a peer of its own region
// (policyDefaultLocalCluster). A peer outside the cluster (a DNS name or an
// address) matches world, world-ipv4, world-ipv6 and all; a DNS name matches
// toFQDNs, an address matches toCIDR and toCIDRSet.
//
// A row of intended-denials.yaml names a row when its namespace is the
// subject's, its direction is the row's, its peer is the row's peer as the
// report writes it, and one of its ports (a number, or numbers joined by
// commas) is the row's port; a row of prose names no row. A deny dial names a
// row when its source namespace is the row's source, its labels are among the
// row's source labels, its target namespace (or address) is the row's
// destination, its port is the row's port and the row is TCP.
//
// An allow dial stands for the flows it probes: TCP to its port, as egress of
// its source (the peer is a pod of the target namespace with no other label,
// or the address) and as ingress of the target namespace (the peer is the
// source with its labels).
//
// Limits (each makes the check fail, never pass): a dial names a Service port
// and the report the port of the pod behind it, so a dial covers a rule on the
// pod port only where the two are equal, and a dial names no pod labels of its
// target; a DNS name is never admitted by a toCIDR rule; a row of the
// kube-apiserver entity is admitted only by kube-apiserver, cluster or all,
// never by host; a peer entity is never matched by an endpoint selector.
//
// It exits 1 on a gap and 2 when an input cannot be read or is not of its form.

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"path"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"
)

const (
	nsKey         = "io.kubernetes.pod.namespace"
	clusterKey    = "io.cilium.k8s.policy.cluster"
	sessionKey    = "access.openova.io/session"
	policyKind    = "CiliumClusterwideNetworkPolicy"
	baselineName  = "baseline-default-deny"
	allowPrefix   = "allow-"
	dialSchema    = "openova.io/policy-dials/v1"
	localCluster  = "local"
	remoteCluster = "peer"
)

// knownEntities are the entities of Cilium a rule may name.
var knownEntities = []string{"all", "world", "world-ipv4", "world-ipv6", "cluster", "host", "remote-node", "kube-apiserver", "ingress", "health", "init", "unmanaged"}

type ccnpExpr struct {
	Key      string   `json:"key"`
	Operator string   `json:"operator"`
	Values   []string `json:"values,omitempty"`
}

type ccnpSel struct {
	MatchLabels      map[string]string `json:"matchLabels,omitempty"`
	MatchExpressions []ccnpExpr        `json:"matchExpressions,omitempty"`
}

type ccnpFQDN struct {
	MatchName    string `json:"matchName,omitempty"`
	MatchPattern string `json:"matchPattern,omitempty"`
}

type ccnpPort struct {
	Port     string `json:"port"`
	EndPort  int    `json:"endPort,omitempty"`
	Protocol string `json:"protocol,omitempty"`
}

type ccnpPorts struct {
	Ports []ccnpPort `json:"ports"`
	Rules *struct {
		DNS []ccnpFQDN `json:"dns"`
	} `json:"rules,omitempty"`
}

type ccnpCIDRSet struct {
	CIDR string `json:"cidr"`
}

type ccnpRule struct {
	FromEndpoints []ccnpSel     `json:"fromEndpoints,omitempty"`
	ToEndpoints   []ccnpSel     `json:"toEndpoints,omitempty"`
	FromEntities  []string      `json:"fromEntities,omitempty"`
	ToEntities    []string      `json:"toEntities,omitempty"`
	FromCIDR      []string      `json:"fromCIDR,omitempty"`
	ToCIDR        []string      `json:"toCIDR,omitempty"`
	FromCIDRSet   []ccnpCIDRSet `json:"fromCIDRSet,omitempty"`
	ToCIDRSet     []ccnpCIDRSet `json:"toCIDRSet,omitempty"`
	ToFQDNs       []ccnpFQDN    `json:"toFQDNs,omitempty"`
	ToPorts       []ccnpPorts   `json:"toPorts,omitempty"`
}

type ccnpSpec struct {
	Description       string     `json:"description"`
	EndpointSelector  *ccnpSel   `json:"endpointSelector"`
	Ingress           []ccnpRule `json:"ingress"`
	Egress            []ccnpRule `json:"egress"`
	IngressDeny       []ccnpRule `json:"ingressDeny"`
	EgressDeny        []ccnpRule `json:"egressDeny"`
	EnableDefaultDeny *struct {
		Ingress *bool `json:"ingress"`
		Egress  *bool `json:"egress"`
	} `json:"enableDefaultDeny"`
}

// placedSpec is one spec of a policy and where it stands: spec or specs[k].
type placedSpec struct {
	where string
	spec  ccnpSpec
}

type ccnp struct {
	name  string
	specs []placedSpec
}

type dialRow struct {
	Name string `json:"name"`
	From struct {
		Namespace string            `json:"namespace"`
		Labels    map[string]string `json:"labels,omitempty"`
	} `json:"from"`
	To struct {
		Namespace string `json:"namespace,omitempty"`
		Service   string `json:"service,omitempty"`
		Address   string `json:"address,omitempty"`
		Port      int    `json:"port"`
	} `json:"to"`
	Expect string `json:"expect"`
	line   int
}

type denialRow struct {
	namespace, direction, peer, port, reason string
	line                                     int
}

// flowEnd is the peer of a flow: a pod (its labels hold its namespace and its
// cluster, local or peer), an entity, a DNS name or an address.
type flowEnd struct {
	kind   string
	name   string
	labels map[string]string
}

// probe is a flow as a rule judges it: the labels of its subject, the pod
// whose policy gives the verdict, and its peer.
type probe struct {
	direction string
	subject   map[string]string
	peer      flowEnd
	port      uint32
	protocol  string
}

// flowRow is a row of the report with its probe; judged is false when its
// subject is not a pod.
type flowRow struct {
	Row
	probe     probe
	subjectNS string
	judged    bool
}

func compare(args []string, out, errw io.Writer) int {
	fl := flag.NewFlagSet("summarise-audit-flows compare", flag.ContinueOnError)
	fl.SetOutput(errw)
	reportFile := fl.String("report", "", "the flow report of the run, flows.json (required)")
	policiesFile := fl.String("policies", "", "the rendered CiliumClusterwideNetworkPolicy objects of bp-network-policies, a stream of JSON objects (required)")
	dialsFile := fl.String("dials", "", "tests/acceptance/sovereign/policy-dials.yaml (required)")
	denialsFile := fl.String("denials", "", "platform/network-policies/audit/intended-denials.yaml (required)")
	if err := fl.Parse(args); err != nil {
		return 2
	}
	if *reportFile == "" || *policiesFile == "" || *dialsFile == "" || *denialsFile == "" || fl.NArg() != 0 {
		say(errw, "usage: summarise-audit-flows compare -report O -policies P -dials D -denials I\n")
		return 2
	}
	fail := func(name string, err error) int {
		say(errw, "summarise-audit-flows compare: %s: %v\n", name, err)
		return 2
	}
	flows, err := readReport(*reportFile)
	if err != nil {
		return fail(*reportFile, err)
	}
	pols, enforced, err := readPolicies(*policiesFile)
	if err != nil {
		return fail(*policiesFile, err)
	}
	dials, err := readDials(*dialsFile)
	if err != nil {
		return fail(*dialsFile, err)
	}
	denials, err := readDenials(*denialsFile)
	if err != nil {
		return fail(*denialsFile, err)
	}
	dialsName, denialsName := filepath.Base(*dialsFile), filepath.Base(*denialsFile)

	var gaps []string
	var admittedN, intended, dialDenied, outside, session int
	for _, f := range flows {
		if !f.judged || !slices.Contains(enforced, f.subjectNS) {
			outside++
			continue
		}
		if _, ok := f.probe.subject[sessionKey]; ok {
			session++
			continue
		}
		if admits(pols, f.probe) {
			admittedN++
			continue
		}
		if d, ok := intendedDenial(denials, f); ok {
			intended++
			say(out, "denied as intended: %s: %s:%d\n", describe(f.Row), denialsName, d.line)
			continue
		}
		if d, ok := deniedByDial(dials, f); ok {
			dialDenied++
			say(out, "denied as dialed: %s: %s:%d %s\n", describe(f.Row), dialsName, d.line, d.Name)
			continue
		}
		gaps = append(gaps, fmt.Sprintf("unadmitted: %s: no rule admits it, and no row of %s and no deny dial of %s names it", describe(f.Row), denialsName, dialsName))
	}

	var dialProbes []probe
	var dialOf []dialRow
	for _, d := range dials {
		if d.Expect != "allow" {
			continue
		}
		for _, p := range probesOfDial(d) {
			dialProbes = append(dialProbes, p)
			dialOf = append(dialOf, d)
		}
	}
	var rules, allowPolicies, exercised, dialed, helper int
	for _, p := range pols {
		if !strings.HasPrefix(p.name, allowPrefix) {
			continue
		}
		allowPolicies++
		for _, s := range p.specs {
			own := nsLabel(*s.spec.EndpointSelector)
			for _, dir := range []string{"ingress", "egress"} {
				list := s.spec.Egress
				if dir == "ingress" {
					list = s.spec.Ingress
				}
				for i, r := range list {
					rules++
					if helperRule(r, dir, own) {
						helper++
						continue
					}
					if ruleEmpty(r) {
						gaps = append(gaps, fmt.Sprintf("unexercised: %s %s %s[%d] {}: the rule admits nothing", p.name, s.where, dir, i))
						continue
					}
					if exercisedByFlow(s.spec, dir, r, flows) {
						exercised++
						continue
					}
					if k, ok := exercisedByDial(s.spec, dir, r, dialProbes); ok {
						dialed++
						say(out, "dialed: %s %s %s[%d]: %s:%d %s\n", p.name, s.where, dir, i, dialsName, dialOf[k].line, dialOf[k].Name)
						continue
					}
					text, _ := json.Marshal(r)
					gaps = append(gaps, fmt.Sprintf("unexercised: %s %s %s[%d] %s: no row of the report and no allow dial of %s is admitted by it", p.name, s.where, dir, i, text, dialsName))
				}
			}
		}
	}

	say(out, "compare: %d rows: %d admitted, %d denied as intended, %d denied as dialed, %d outside the %d namespaces under default deny, %d left to the session fence, %d unadmitted\n",
		len(flows), admittedN, intended, dialDenied, outside, len(enforced), session,
		len(flows)-admittedN-intended-dialDenied-outside-session)
	say(out, "compare: %d rules of %d allow policies: %d exercised by a row, %d by an allow dial, %d of the chart's same-namespace helper left out, %d unexercised\n",
		rules, allowPolicies, exercised, dialed, helper, rules-exercised-dialed-helper)
	if len(gaps) > 0 {
		sort.Strings(gaps)
		for _, g := range gaps {
			say(errw, "summarise-audit-flows compare: %s\n", g)
		}
		return 1
	}
	return 0
}

// describe names a row of the report.
func describe(r Row) string {
	side := func(name, kind, lbls string) string {
		s := kind + " " + name
		if lbls != "" {
			s += " [" + lbls + "]"
		}
		return s
	}
	region := ""
	if r.CrossRegion {
		region = " (other region)"
	}
	return fmt.Sprintf("%s %s -> %s%s %s/%d, %d flows", r.Direction, side(r.Source, r.SourceKind, r.SourceLabels),
		side(r.Destination, r.DestinationKind, r.DestinationLabels), region, r.Protocol, r.Port, r.Count)
}

// oneDocument decodes the single JSON document of b into v, refusing a field
// v does not know and anything after the document.
func oneDocument(b []byte, v any) error {
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return err
	}
	if _, err := dec.Token(); err != io.EOF {
		return errors.New("more than one JSON document")
	}
	return nil
}

// readReport reads the flow report: a non-empty array of rows of the form
// that summarise-audit-flows writes.
func readReport(name string) ([]flowRow, error) {
	b, err := os.ReadFile(name) // #nosec G304 -- the path is the command's own input
	if err != nil {
		return nil, err
	}
	var raw []json.RawMessage
	if err := oneDocument(b, &raw); err != nil {
		return nil, err
	}
	if len(raw) == 0 {
		return nil, errors.New("the report holds no row: a run that recorded nothing is never a pass")
	}
	keys := rowKeys()
	flows := make([]flowRow, 0, len(raw))
	for i, one := range raw {
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(one, &fields); err != nil {
			return nil, fmt.Errorf("row %d: %v", i+1, err)
		}
		for _, k := range keys {
			v, ok := fields[k]
			if !ok {
				return nil, fmt.Errorf("row %d: no key %s (a key the report leaves out is never read as empty)", i+1, k)
			}
			if string(bytes.TrimSpace(v)) == "null" {
				return nil, fmt.Errorf("row %d: key %s is null (a null is never read as empty)", i+1, k)
			}
		}
		var r Row
		if err := oneDocument(one, &r); err != nil {
			return nil, fmt.Errorf("row %d: %v", i+1, err)
		}
		f, err := toFlowRow(r)
		if err != nil {
			return nil, fmt.Errorf("row %d: %w", i+1, err)
		}
		flows = append(flows, f)
	}
	return flows, nil
}

// rowKeys are the keys of a row of the report, which summarise writes for
// every row.
func rowKeys() []string {
	t := reflect.TypeOf(Row{})
	keys := make([]string, 0, t.NumField())
	for i := 0; i < t.NumField(); i++ {
		name, _, _ := strings.Cut(t.Field(i).Tag.Get("json"), ",")
		keys = append(keys, name)
	}
	return keys
}

func toFlowRow(r Row) (flowRow, error) {
	f := flowRow{Row: r}
	switch {
	case r.Direction != "ingress" && r.Direction != "egress":
		return f, fmt.Errorf("direction %q, not ingress or egress", r.Direction)
	case r.SourceKind != "namespace" && r.SourceKind != "entity":
		return f, fmt.Errorf("sourceKind %q, not namespace or entity", r.SourceKind)
	case !slices.Contains([]string{"namespace", "entity", "dns", "address"}, r.DestinationKind):
		return f, fmt.Errorf("destinationKind %q, not namespace, entity, dns or address", r.DestinationKind)
	case r.Source == "" || r.Destination == "":
		return f, errors.New("no source or no destination")
	case !slices.Contains([]string{"TCP", "UDP", "SCTP", "ICMPv4", "ICMPv6"}, r.Protocol):
		return f, fmt.Errorf("protocol %q, not TCP, UDP, SCTP, ICMPv4 or ICMPv6", r.Protocol)
	case r.Count < 1:
		return f, fmt.Errorf("count %d: a row stands for at least one flow", r.Count)
	case r.DestinationKind == "address" && net.ParseIP(r.Destination) == nil:
		return f, fmt.Errorf("destination %q of kind address is not an address", r.Destination)
	case r.SourceKind != "namespace" && r.SourceLabels != "":
		return f, errors.New("sourceLabels on a source that is not a namespace")
	case r.DestinationKind != "namespace" && r.DestinationLabels != "":
		return f, errors.New("destinationLabels on a destination that is not a namespace")
	}
	src, err := endOf(r.Source, r.SourceKind, r.SourceLabels, r.CrossRegion && r.Direction == "ingress")
	if err != nil {
		return f, fmt.Errorf("sourceLabels: %w", err)
	}
	dst, err := endOf(r.Destination, r.DestinationKind, r.DestinationLabels, r.CrossRegion && r.Direction == "egress")
	if err != nil {
		return f, fmt.Errorf("destinationLabels: %w", err)
	}
	f.probe = probe{direction: r.Direction, port: r.Port, protocol: r.Protocol}
	subject, peerEnd := src, dst
	if r.Direction == "ingress" {
		subject, peerEnd = dst, src
	}
	f.probe.peer = peerEnd
	if subject.kind == "pod" {
		f.judged, f.subjectNS, f.probe.subject = true, subject.labels[nsKey], subject.labels
	}
	return f, nil
}

// endOf is one side of a row. A pod carries its labels, its namespace and its
// cluster: peer when remote, else local.
func endOf(name, kind, list string, remote bool) (flowEnd, error) {
	if kind != "namespace" {
		return flowEnd{kind: kind, name: name}, nil
	}
	m, err := parseLabelList(list)
	if err != nil {
		return flowEnd{}, err
	}
	m[nsKey], m[clusterKey] = name, localCluster
	if remote {
		m[clusterKey] = remoteCluster
	}
	return flowEnd{kind: "pod", name: name, labels: m}, nil
}

// parseLabelList reads labels written as key=value joined by commas.
func parseLabelList(list string) (map[string]string, error) {
	m := map[string]string{}
	if list == "" {
		return m, nil
	}
	for _, kv := range strings.Split(list, ",") {
		k, v, ok := strings.Cut(kv, "=")
		if !ok || k == "" {
			return nil, fmt.Errorf("%q is not key=value", kv)
		}
		if _, dup := m[k]; dup {
			return nil, fmt.Errorf("label %s twice", k)
		}
		m[k] = v
	}
	return m, nil
}

// readPolicies reads the rendered policies: a stream of JSON objects. It
// returns the CiliumClusterwideNetworkPolicy objects and the namespaces under
// default deny.
func readPolicies(name string) ([]ccnp, []string, error) {
	b, err := os.ReadFile(name) // #nosec G304 -- the path is the command's own input
	if err != nil {
		return nil, nil, err
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	var pols []ccnp
	seen := map[string]bool{}
	for n := 1; ; n++ {
		var obj struct {
			Kind     string `json:"kind"`
			Metadata struct {
				Name string `json:"name"`
			} `json:"metadata"`
			Spec  json.RawMessage `json:"spec"`
			Specs json.RawMessage `json:"specs"`
		}
		err := dec.Decode(&obj)
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, nil, fmt.Errorf("object %d: %v", n, err)
		}
		if obj.Kind != policyKind {
			return nil, nil, fmt.Errorf("object %d: kind %q, not %s: select the policies with yq 'select(.kind == \"%s\")'", n, obj.Kind, policyKind, policyKind)
		}
		p := ccnp{name: obj.Metadata.Name}
		if p.name == "" || seen[p.name] {
			return nil, nil, fmt.Errorf("object %d: no name, or the name %q twice", n, p.name)
		}
		seen[p.name] = true
		if present(obj.Spec) {
			s, err := readSpec(obj.Spec)
			if err != nil {
				return nil, nil, fmt.Errorf("%s spec: %w", p.name, err)
			}
			p.specs = append(p.specs, placedSpec{"spec", s})
		}
		if present(obj.Specs) {
			var list []json.RawMessage
			if err := json.Unmarshal(obj.Specs, &list); err != nil {
				return nil, nil, fmt.Errorf("%s specs: %v", p.name, err)
			}
			for k, raw := range list {
				s, err := readSpec(raw)
				if err != nil {
					return nil, nil, fmt.Errorf("%s specs[%d]: %w", p.name, k, err)
				}
				p.specs = append(p.specs, placedSpec{fmt.Sprintf("specs[%d]", k), s})
			}
		}
		if len(p.specs) == 0 {
			return nil, nil, fmt.Errorf("%s has neither spec nor specs", p.name)
		}
		pols = append(pols, p)
	}
	var enforced []string
	allows := 0
	for _, p := range pols {
		if strings.HasPrefix(p.name, allowPrefix) {
			allows++
		}
		if p.name != baselineName {
			continue
		}
		for _, s := range p.specs {
			for _, e := range s.spec.EndpointSelector.MatchExpressions {
				if selKey(e.Key) == nsKey && e.Operator == "In" {
					enforced = append(enforced, e.Values...)
				}
			}
		}
	}
	if len(enforced) == 0 {
		return nil, nil, fmt.Errorf("no policy %s with an In expression of %s: the namespaces under default deny are unknown", baselineName, nsKey)
	}
	if allows == 0 {
		return nil, nil, fmt.Errorf("no policy %s<namespace>", allowPrefix)
	}
	return pols, enforced, nil
}

func present(raw json.RawMessage) bool {
	return len(raw) > 0 && string(raw) != "null"
}

func readSpec(raw json.RawMessage) (ccnpSpec, error) {
	var s ccnpSpec
	if err := oneDocument(raw, &s); err != nil {
		return s, err
	}
	if s.EndpointSelector == nil {
		return s, errors.New("no endpointSelector")
	}
	if err := checkSel(*s.EndpointSelector); err != nil {
		return s, fmt.Errorf("endpointSelector: %w", err)
	}
	for _, part := range []struct {
		name    string
		rules   []ccnpRule
		ingress bool
	}{{"ingress", s.Ingress, true}, {"ingressDeny", s.IngressDeny, true}, {"egress", s.Egress, false}, {"egressDeny", s.EgressDeny, false}} {
		for i, r := range part.rules {
			if err := checkRule(r, part.ingress); err != nil {
				return s, fmt.Errorf("%s[%d]: %w", part.name, i, err)
			}
		}
	}
	return s, nil
}

func checkSel(s ccnpSel) error {
	for _, e := range s.MatchExpressions {
		switch {
		case e.Key == "":
			return errors.New("an expression without a key")
		case e.Operator == "In" || e.Operator == "NotIn":
			if len(e.Values) == 0 {
				return fmt.Errorf("%s %s without values", e.Key, e.Operator)
			}
		case e.Operator == "Exists" || e.Operator == "DoesNotExist":
			if len(e.Values) != 0 {
				return fmt.Errorf("%s %s with values", e.Key, e.Operator)
			}
		default:
			return fmt.Errorf("%s: operator %q, not In, NotIn, Exists or DoesNotExist", e.Key, e.Operator)
		}
	}
	return nil
}

func checkRule(r ccnpRule, ingress bool) error {
	if ingress && len(r.ToEndpoints)+len(r.ToEntities)+len(r.ToCIDR)+len(r.ToCIDRSet)+len(r.ToFQDNs) > 0 {
		return errors.New("an ingress rule with a to-peer")
	}
	if !ingress && len(r.FromEndpoints)+len(r.FromEntities)+len(r.FromCIDR)+len(r.FromCIDRSet) > 0 {
		return errors.New("an egress rule with a from-peer")
	}
	for _, s := range append(append([]ccnpSel(nil), r.FromEndpoints...), r.ToEndpoints...) {
		if err := checkSel(s); err != nil {
			return err
		}
	}
	for _, e := range append(append([]string(nil), r.FromEntities...), r.ToEntities...) {
		if !slices.Contains(knownEntities, e) {
			return fmt.Errorf("entity %q, not one of %s", e, strings.Join(knownEntities, ", "))
		}
	}
	for _, c := range cidrsOf(r) {
		if _, _, err := net.ParseCIDR(c); err != nil && net.ParseIP(c) == nil {
			return fmt.Errorf("%q is neither a CIDR nor an address", c)
		}
	}
	for _, f := range r.ToFQDNs {
		if (f.MatchName == "") == (f.MatchPattern == "") {
			return errors.New("a toFQDNs entry needs exactly one of matchName and matchPattern")
		}
	}
	for _, tp := range r.ToPorts {
		if len(tp.Ports) == 0 {
			return errors.New("a toPorts entry without ports")
		}
		for _, p := range tp.Ports {
			lo, err := strconv.Atoi(p.Port)
			switch {
			case err != nil || lo < 0 || lo > 65535:
				return fmt.Errorf("port %q is not a number from 0 to 65535 (a named port cannot be judged)", p.Port)
			case p.EndPort != 0 && (p.EndPort < lo || p.EndPort > 65535):
				return fmt.Errorf("endPort %d is not from port %d to 65535", p.EndPort, lo)
			case !slices.Contains([]string{"", "ANY", "TCP", "UDP", "SCTP"}, p.Protocol):
				return fmt.Errorf("protocol %q, not TCP, UDP, SCTP or ANY", p.Protocol)
			}
		}
		if tp.Rules != nil {
			for _, f := range tp.Rules.DNS {
				if (f.MatchName == "") == (f.MatchPattern == "") {
					return errors.New("a dns rule needs exactly one of matchName and matchPattern")
				}
			}
		}
	}
	return nil
}

func cidrsOf(r ccnpRule) []string {
	c := append(append([]string(nil), r.FromCIDR...), r.ToCIDR...)
	for _, s := range append(append([]ccnpCIDRSet(nil), r.FromCIDRSet...), r.ToCIDRSet...) {
		c = append(c, s.CIDR)
	}
	return c
}

// readDials reads policy-dials.yaml: lines whose first character other than a
// space is # are comments, the rest one JSON document. A row's line is the
// line that holds its name.
func readDials(name string) ([]dialRow, error) {
	b, err := os.ReadFile(name) // #nosec G304 -- the path is the command's own input
	if err != nil {
		return nil, err
	}
	lines := strings.Split(string(b), "\n")
	var kept []string
	for _, l := range lines {
		if !strings.HasPrefix(strings.TrimSpace(l), "#") {
			kept = append(kept, l)
		}
	}
	var table struct {
		Schema string    `json:"schema"`
		Dials  []dialRow `json:"dials"`
	}
	if err := oneDocument([]byte(strings.Join(kept, "\n")), &table); err != nil {
		return nil, err
	}
	if table.Schema != dialSchema {
		return nil, fmt.Errorf("schema %q, not %s", table.Schema, dialSchema)
	}
	if len(table.Dials) == 0 {
		return nil, errors.New("the table holds no row")
	}
	seen := map[string]bool{}
	for i := range table.Dials {
		d := &table.Dials[i]
		switch {
		case d.Name == "" || seen[d.Name]:
			return nil, fmt.Errorf("row %d: no name, or the name %q twice", i+1, d.Name)
		case d.From.Namespace == "":
			return nil, fmt.Errorf("%s: no source namespace", d.Name)
		case d.Expect != "allow" && d.Expect != "deny":
			return nil, fmt.Errorf("%s: expect %q, not allow or deny", d.Name, d.Expect)
		case d.To.Port < 1 || d.To.Port > 65535:
			return nil, fmt.Errorf("%s: port %d is not from 1 to 65535", d.Name, d.To.Port)
		case d.To.Address != "" && (d.To.Namespace != "" || d.To.Service != ""):
			return nil, fmt.Errorf("%s: a target names an address or a service, never both", d.Name)
		case d.To.Address != "" && net.ParseIP(d.To.Address) == nil:
			return nil, fmt.Errorf("%s: address %q is not an address", d.Name, d.To.Address)
		case d.To.Address == "" && (d.To.Namespace == "" || d.To.Service == ""):
			return nil, fmt.Errorf("%s: a target names an address, or a namespace and a service", d.Name)
		}
		seen[d.Name] = true
		for n, l := range lines {
			if !strings.HasPrefix(strings.TrimSpace(l), "#") && strings.Contains(l, `"name": "`+d.Name+`"`) {
				d.line = n + 1
				break
			}
		}
		if d.line == 0 {
			return nil, fmt.Errorf("%s: no line holds \"name\": %q", d.Name, d.Name)
		}
	}
	return table.Dials, nil
}

// readDenials reads intended-denials.yaml: lines whose first character other
// than a space is # are comments; every other line that is not blank is one
// row, - {namespace: N, direction: D, peer: P, port: P, reason: R}, a value
// bare or in double quotes.
func readDenials(name string) ([]denialRow, error) {
	b, err := os.ReadFile(name) // #nosec G304 -- the path is the command's own input
	if err != nil {
		return nil, err
	}
	var rows []denialRow
	for n, l := range strings.Split(string(b), "\n") {
		t := strings.TrimSpace(l)
		if t == "" || strings.HasPrefix(t, "#") {
			continue
		}
		v, err := denialFields(t)
		if err != nil {
			return nil, fmt.Errorf("line %d: %w", n+1, err)
		}
		if v["direction"] != "ingress" && v["direction"] != "egress" {
			return nil, fmt.Errorf("line %d: direction %q, not ingress or egress", n+1, v["direction"])
		}
		rows = append(rows, denialRow{namespace: v["namespace"], direction: v["direction"], peer: v["peer"], port: v["port"], reason: v["reason"], line: n + 1})
	}
	if len(rows) == 0 {
		return nil, errors.New("the file holds no row")
	}
	return rows, nil
}

// denialFields reads the fields of one row of intended-denials.yaml.
func denialFields(t string) (map[string]string, error) {
	rest, ok := strings.CutPrefix(t, "- {")
	if !ok {
		return nil, errors.New("a row is - {namespace: ..., direction: ..., peer: ..., port: ..., reason: ...}")
	}
	v := map[string]string{}
	for {
		key, after, ok := strings.Cut(rest, ":")
		if !ok {
			return nil, errors.New("a key without a value")
		}
		key = strings.TrimSpace(key)
		if !slices.Contains([]string{"namespace", "direction", "peer", "port", "reason"}, key) {
			return nil, fmt.Errorf("key %q, not namespace, direction, peer, port or reason", key)
		}
		if _, dup := v[key]; dup {
			return nil, fmt.Errorf("key %s twice", key)
		}
		after = strings.TrimLeft(after, " ")
		var value string
		if q, ok := strings.CutPrefix(after, `"`); ok {
			end := strings.Index(q, `"`)
			if end < 0 {
				return nil, fmt.Errorf("%s: a quote without its end", key)
			}
			value, after = q[:end], strings.TrimLeft(q[end+1:], " ")
		} else {
			end := strings.IndexAny(after, ",}")
			if end < 0 {
				return nil, fmt.Errorf("%s: a value without , or }", key)
			}
			value, after = strings.TrimSpace(after[:end]), after[end:]
		}
		if value == "" {
			return nil, fmt.Errorf("%s: empty", key)
		}
		v[key] = value
		switch {
		case strings.HasPrefix(after, ","):
			rest = after[1:]
		case after == "}":
			if len(v) != 5 {
				return nil, errors.New("a row needs namespace, direction, peer, port and reason")
			}
			return v, nil
		default:
			return nil, fmt.Errorf("%s: %q after the value", key, after)
		}
	}
}

// intendedDenial finds the row of intended-denials.yaml that names the row f.
func intendedDenial(ds []denialRow, f flowRow) (denialRow, bool) {
	if strings.HasPrefix(f.Protocol, "ICMP") {
		return denialRow{}, false
	}
	peerName := f.Destination
	if f.Direction == "ingress" {
		peerName = f.Source
	}
	port := strconv.FormatUint(uint64(f.Port), 10)
	for _, d := range ds {
		if d.namespace != f.subjectNS || d.direction != f.Direction || d.peer != peerName {
			continue
		}
		for _, p := range strings.Split(d.port, ",") {
			if strings.TrimSpace(p) == port {
				return d, true
			}
		}
	}
	return denialRow{}, false
}

// deniedByDial finds the deny dial that names the row f.
func deniedByDial(ds []dialRow, f flowRow) (dialRow, bool) {
	if f.SourceKind != "namespace" || f.Protocol != "TCP" {
		return dialRow{}, false
	}
	src, _ := parseLabelList(f.SourceLabels) // read once in readReport, so it parses
	for _, d := range ds {
		if d.Expect != "deny" || d.From.Namespace != f.Source || d.To.Port != int(f.Port) {
			continue
		}
		target := (d.To.Address == "" && f.DestinationKind == "namespace" && d.To.Namespace == f.Destination) ||
			(d.To.Address != "" && f.DestinationKind == "address" && net.ParseIP(d.To.Address).Equal(net.ParseIP(f.Destination)))
		if !target {
			continue
		}
		within := true
		for k, v := range d.From.Labels {
			if got, ok := src[k]; !ok || got != v {
				within = false
			}
		}
		if within {
			return d, true
		}
	}
	return dialRow{}, false
}

// probesOfDial are the flows an allow dial stands for.
func probesOfDial(d dialRow) []probe {
	subject := map[string]string{nsKey: d.From.Namespace, clusterKey: localCluster}
	for k, v := range d.From.Labels {
		subject[k] = v
	}
	port := uint32(d.To.Port) // #nosec G115 -- readDials holds it from 1 to 65535
	if d.To.Address != "" {
		return []probe{{direction: "egress", subject: subject, peer: flowEnd{kind: "address", name: d.To.Address}, port: port, protocol: "TCP"}}
	}
	target := map[string]string{nsKey: d.To.Namespace, clusterKey: localCluster}
	return []probe{
		{direction: "egress", subject: subject, peer: flowEnd{kind: "pod", name: d.To.Namespace, labels: target}, port: port, protocol: "TCP"},
		{direction: "ingress", subject: target, peer: flowEnd{kind: "pod", name: d.From.Namespace, labels: subject}, port: port, protocol: "TCP"},
	}
}

// helperRule tells whether r is the chart helper's same-namespace rule of a
// policy of namespace own: one selector of only that namespace's label.
func helperRule(r ccnpRule, dir, own string) bool {
	sels := r.ToEndpoints
	if dir == "ingress" {
		sels = r.FromEndpoints
	}
	if own == "" || len(sels) != 1 || len(sels[0].MatchExpressions) != 0 || len(sels[0].MatchLabels) != 1 || nsLabel(sels[0]) != own {
		return false
	}
	other := r
	other.FromEndpoints, other.ToEndpoints = nil, nil
	return ruleEmpty(other)
}

// nsLabel is the namespace a selector names by matchLabels, or "".
func nsLabel(s ccnpSel) string {
	for k, v := range s.MatchLabels {
		if selKey(k) == nsKey {
			return v
		}
	}
	return ""
}

// ruleEmpty tells whether r names no peer and no port: it admits nothing.
func ruleEmpty(r ccnpRule) bool {
	return len(r.FromEndpoints)+len(r.ToEndpoints)+len(r.FromEntities)+len(r.ToEntities)+len(r.FromCIDR)+len(r.ToCIDR)+
		len(r.FromCIDRSet)+len(r.ToCIDRSet)+len(r.ToFQDNs)+len(r.ToPorts) == 0
}

func exercisedByFlow(s ccnpSpec, dir string, r ccnpRule, flows []flowRow) bool {
	for _, f := range flows {
		if f.judged && f.Direction == dir && selMatches(*s.EndpointSelector, f.probe.subject) && ruleAdmits(r, f.probe) {
			return true
		}
	}
	return false
}

func exercisedByDial(s ccnpSpec, dir string, r ccnpRule, probes []probe) (int, bool) {
	for k, p := range probes {
		if p.direction == dir && selMatches(*s.EndpointSelector, p.subject) && ruleAdmits(r, p) {
			return k, true
		}
	}
	return 0, false
}

// admits tells whether the policies admit the flow p.
func admits(pols []ccnp, p probe) bool {
	allowed, denied := false, false
	for _, pol := range pols {
		for _, s := range pol.specs {
			if !selMatches(*s.spec.EndpointSelector, p.subject) {
				continue
			}
			allow, deny := s.spec.Egress, s.spec.EgressDeny
			if p.direction == "ingress" {
				allow, deny = s.spec.Ingress, s.spec.IngressDeny
			}
			for _, r := range allow {
				if !ruleEmpty(r) && ruleAdmits(r, p) {
					allowed = true
				}
			}
			for _, r := range deny {
				if !ruleEmpty(r) && ruleAdmits(r, p) {
					denied = true
				}
			}
		}
	}
	return allowed && !denied
}

func ruleAdmits(r ccnpRule, p probe) bool {
	return portAdmits(r, p) && peerAdmits(r, p)
}

func portAdmits(r ccnpRule, p probe) bool {
	if len(r.ToPorts) == 0 {
		return true
	}
	if strings.HasPrefix(p.protocol, "ICMP") {
		return false
	}
	for _, tp := range r.ToPorts {
		for _, port := range tp.Ports {
			lo, _ := strconv.Atoi(port.Port) // checkRule holds it a number
			hi := lo
			if port.EndPort > lo {
				hi = port.EndPort
			}
			if port.Protocol != "" && port.Protocol != "ANY" && port.Protocol != p.protocol {
				continue
			}
			if lo == 0 || (int(p.port) >= lo && int(p.port) <= hi) {
				return true
			}
		}
	}
	return false
}

func peerAdmits(r ccnpRule, p probe) bool {
	sels, ents, fqdns := r.ToEndpoints, r.ToEntities, r.ToFQDNs
	if p.direction == "ingress" {
		sels, ents, fqdns = r.FromEndpoints, r.FromEntities, nil
	}
	cidrs := cidrsOf(r)
	if len(sels)+len(ents)+len(fqdns)+len(cidrs) == 0 {
		return true
	}
	outside := p.peer.kind == "dns" || p.peer.kind == "address" || (p.peer.kind == "entity" && p.peer.name == "world")
	local := p.peer.kind != "pod" || p.peer.labels[clusterKey] == localCluster
	for _, e := range ents {
		switch {
		case e == "all":
			return true
		case outside && (e == "world" || e == "world-ipv4" || e == "world-ipv6"):
			return true
		case p.peer.kind == "entity" && e == p.peer.name:
			return true
		case e == "cluster" && !outside && local:
			return true
		}
	}
	switch p.peer.kind {
	case "dns":
		for _, f := range fqdns {
			if fqdnMatches(f, p.peer.name) {
				return true
			}
		}
	case "address":
		ip := net.ParseIP(p.peer.name)
		for _, c := range cidrs {
			if _, n, err := net.ParseCIDR(c); err == nil {
				if n.Contains(ip) {
					return true
				}
			} else if net.ParseIP(c).Equal(ip) {
				return true
			}
		}
	case "pod":
		for _, s := range sels {
			if selMatches(s, p.peer.labels) {
				return true
			}
		}
	}
	return false
}

// selKey is a selector key without its source prefix.
func selKey(k string) string {
	if s, ok := strings.CutPrefix(k, "k8s:"); ok {
		return s
	}
	if s, ok := strings.CutPrefix(k, "any:"); ok {
		return s
	}
	return k
}

// selMatches tells whether the selector s matches the labels l. A selector
// that does not name the cluster key matches only the local cluster.
func selMatches(s ccnpSel, l map[string]string) bool {
	cluster := false
	for k, v := range s.MatchLabels {
		k = selKey(k)
		cluster = cluster || k == clusterKey
		if got, ok := l[k]; !ok || got != v {
			return false
		}
	}
	for _, e := range s.MatchExpressions {
		k := selKey(e.Key)
		cluster = cluster || k == clusterKey
		got, ok := l[k]
		switch e.Operator {
		case "In":
			if !ok || !slices.Contains(e.Values, got) {
				return false
			}
		case "NotIn":
			if ok && slices.Contains(e.Values, got) {
				return false
			}
		case "Exists":
			if !ok {
				return false
			}
		case "DoesNotExist":
			if ok {
				return false
			}
		default:
			return false
		}
	}
	return cluster || l[clusterKey] == localCluster
}

// fqdnMatches tells whether a toFQDNs entry matches a DNS name: matchName
// exactly; matchPattern * every name, **.x one or more labels before x, and
// otherwise label by label, * within one label.
func fqdnMatches(f ccnpFQDN, name string) bool {
	norm := func(s string) string { return strings.TrimSuffix(strings.ToLower(s), ".") }
	name = norm(name)
	if f.MatchName != "" {
		return norm(f.MatchName) == name
	}
	p := norm(f.MatchPattern)
	if p == "*" {
		return true
	}
	if suffix, ok := strings.CutPrefix(p, "**"); ok {
		return strings.HasPrefix(suffix, ".") && len(name) > len(suffix) && strings.HasSuffix(name, suffix)
	}
	pl, nl := strings.Split(p, "."), strings.Split(name, ".")
	if len(pl) != len(nl) {
		return false
	}
	for i := range pl {
		if ok, err := path.Match(pl[i], nl[i]); err != nil || !ok {
			return false
		}
	}
	return true
}
