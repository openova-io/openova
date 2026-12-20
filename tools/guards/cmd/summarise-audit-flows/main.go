// Command summarise-audit-flows turns the flows that Cilium recorded in policy
// audit mode into the flow report of bp-network-policies,
// platform/network-policies/audit/flows.json. The allow files of the chart
// (platform/network-policies/chart/templates/allow/<namespace>.yaml) are
// written from that report, ring by ring.
//
// Input: one file per node of each region, the output of the Hubble CLI in
// that node's Cilium agent, started before the run's suite and stopped at the
// end of the run (the agent's Hubble buffer holds at most 65535 flows of every
// verdict, far less than a day, so only a capture that follows the flows as
// they come can hold the run; each node has its own, so the span below is
// judged per node):
//
//	kubectl -n kube-system exec <cilium pod> -c cilium-agent -- \
//	  hubble observe --verdict AUDIT --follow -o jsonpb > raw-<region>-<node>.json
//
// one JSON object per line, each a GetFlowsResponse of the Hubble API: a flow,
// a node status or a report of lost events. Its node_name names the node the
// line comes from (Hubble writes <cluster>/<node>; the part after the last /
// is the node). Output: a JSON array, one row per line, one row per
//
//	source         the namespace of the source pod, or its entity (world, host, ...)
//	sourceKind     namespace or entity
//	sourceApp      the app label of the source pod (app.kubernetes.io/name, app,
//	               k8s-app, then the name of its workload; empty when it has none)
//	sourceLabels   the labels of the source pod, key=value in sorted order and
//	               joined by commas, without the pod's namespace and cluster
//	               (empty for an entity): what an endpointSelector of a rule
//	               matches, so that the compare below can judge the rule
//	direction      ingress or egress: the side whose policy gave the verdict, so
//	               the side whose allow file needs the rule
//	destination    the namespace of the destination pod, its entity, the DNS name
//	               the source resolved for it (the first in sorted order when
//	               Hubble names several), or its address
//	destinationKind  namespace, entity, dns or address (address: an endpoint
//	               outside the cluster for which no DNS name was recorded)
//	destinationLabels  the labels of the destination pod, as sourceLabels
//	crossRegion    true when the source and the destination carry different
//	               cluster names (cluster_name): the peer runs in the other
//	               region, and Cilium (policyDefaultLocalCluster) matches a
//	               selector without the key io.cilium.k8s.policy.cluster only
//	               in its own cluster, so the allow rule must name that key
//	port           the destination port; for ICMP the ICMP type
//	protocol       TCP, UDP, SCTP, ICMPv4 or ICMPv6
//	count          the flows of all input files with these values
//
// sorted by those values in that order. A reply (is_reply true) is a flow that
// connection tracking lets back and needs no rule; it is counted and left out.
//
// It writes nothing and exits 1 when the run cannot stand for the cluster's
// flows (each is a reason to repeat the run, not to edit the report):
//
//	span        the flows of an input file span less than 24 hours: its capture
//	            did not follow the whole run (start it with --follow before the
//	            suite, stop it at the end, and repeat)
//	lost        an input file reports lost events: flows are missing
//	node        an input file reports a node that was not connected: the flows
//	            of that node are missing
//	capture     a node of the -nodes file is named by no line of any input file:
//	            the flows of that node are missing
//	namespace   a namespace of the -namespaces file is the source or the
//	            destination of no row
//	empty       an input file holds no flow (a capture that failed is never a pass)
//
// and exits 2 when an input cannot be read or a line is not of the form above:
// a line that is not one JSON object, a verdict other than AUDIT (the input
// was not taken with --verdict AUDIT), a direction other than INGRESS or
// EGRESS, no time, no layer 4 protocol it knows, an endpoint with neither a
// namespace nor a reserved entity label, or an endpoint of a namespace without
// a cluster_name (its row could not tell the other region from its own).
//
// Usage, from tools/guards:
//
//	go run ./cmd/summarise-audit-flows -namespaces F -nodes N -out O RAW...
//
// F holds the namespaces that must each have a row, one per line (the
// namespaces of the run's enforcedNamespaces that run a pod); N holds the
// nodes of both regions, one per line, each of which must have a capture; O
// is the report.
//
//	go run ./cmd/summarise-audit-flows compare -report O -policies P -dials D -denials I
//
// compares the report O with the rendered policies P of bp-network-policies
// and fails on either gap: an observed flow that no rule admits, and a rule
// that no flow exercises and no dial row names (compare.go).
// The procedure of the run is in platform/network-policies/audit/README.md.
package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
	"time"
)

// minSpan is the time the flows of one input file must cover: the run leaves
// the environment for 24 hours after the suite.
const minSpan = 24 * time.Hour

// appLabels are the labels read as the app of a pod, in this order.
var appLabels = []string{"k8s:app.kubernetes.io/name=", "k8s:app=", "k8s:k8s-app="}

// entities are the reserved identities (label reserved:<entity>) a row names,
// in the order one is chosen when an endpoint carries several (kube-apiserver
// also carries host). world-ipv4 and world-ipv6 are named world.
var entities = []string{"kube-apiserver", "ingress", "remote-node", "host", "health", "init", "unmanaged", "world", "world-ipv4", "world-ipv6"}

type endpoint struct {
	Identity    uint32   `json:"identity"`
	ClusterName string   `json:"cluster_name"`
	Namespace   string   `json:"namespace"`
	Labels      []string `json:"labels"`
	Workloads   []struct {
		Name string `json:"name"`
	} `json:"workloads"`
}

type ports struct {
	DestinationPort uint32 `json:"destination_port"`
}

type icmp struct {
	Type uint32 `json:"type"`
}

type flowRecord struct {
	Time      string `json:"time"`
	Verdict   string `json:"verdict"`
	Direction string `json:"traffic_direction"`
	IsReply   *bool  `json:"is_reply"`
	IP        *struct {
		Destination string `json:"destination"`
	} `json:"IP"`
	L4 *struct {
		TCP    *ports `json:"TCP"`
		UDP    *ports `json:"UDP"`
		SCTP   *ports `json:"SCTP"`
		ICMPv4 *icmp  `json:"ICMPv4"`
		ICMPv6 *icmp  `json:"ICMPv6"`
	} `json:"l4"`
	Source           *endpoint `json:"source"`
	Destination      *endpoint `json:"destination"`
	DestinationNames []string  `json:"destination_names"`
}

type response struct {
	NodeName   string      `json:"node_name"`
	Flow       *flowRecord `json:"flow"`
	NodeStatus *struct {
		State string   `json:"state_change"`
		Nodes []string `json:"node_names"`
	} `json:"node_status"`
	LostEvents json.RawMessage `json:"lost_events"`
}

// Row is one line of the report.
type Row struct {
	Source            string `json:"source"`
	SourceKind        string `json:"sourceKind"`
	SourceApp         string `json:"sourceApp"`
	SourceLabels      string `json:"sourceLabels"`
	Direction         string `json:"direction"`
	Destination       string `json:"destination"`
	DestinationKind   string `json:"destinationKind"`
	DestinationLabels string `json:"destinationLabels"`
	CrossRegion       bool   `json:"crossRegion"`
	Port              uint32 `json:"port"`
	Protocol          string `json:"protocol"`
	Count             int    `json:"count"`
}

// fileSummary is what one input file holds.
type fileSummary struct {
	flows, replies, lost int
	first, last          time.Time
	nodes                []string        // nodes reported in a state other than NODE_CONNECTED
	of                   map[string]bool // the nodes its lines name (node_name, after the last /)
}

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func say(w io.Writer, format string, args ...any) {
	_, _ = fmt.Fprintf(w, format, args...)
}

func run(args []string, out, errw io.Writer) int {
	if len(args) > 0 && args[0] == "compare" {
		return compare(args[1:], out, errw)
	}
	fl := flag.NewFlagSet("summarise-audit-flows", flag.ContinueOnError)
	fl.SetOutput(errw)
	nsFile := fl.String("namespaces", "", "file of the namespaces that must each have a row, one per line (required)")
	nodesFile := fl.String("nodes", "", "file of the nodes of both regions that must each have a capture, one per line (required)")
	outFile := fl.String("out", "", "the report to write (required)")
	if err := fl.Parse(args); err != nil {
		return 2
	}
	if *nsFile == "" || *nodesFile == "" || *outFile == "" || fl.NArg() == 0 {
		say(errw, "usage: summarise-audit-flows -namespaces F -nodes N -out O RAW...\n"+
			"       summarise-audit-flows compare -report O -policies P -dials D -denials I\n")
		return 2
	}
	required, err := readList(*nsFile, "namespace")
	if err != nil {
		say(errw, "summarise-audit-flows: %v\n", err)
		return 2
	}
	nodes, err := readList(*nodesFile, "node")
	if err != nil {
		say(errw, "summarise-audit-flows: %v\n", err)
		return 2
	}
	counts := map[Row]int{}
	captured := map[string]bool{}
	var findings []string
	total := 0
	for _, name := range fl.Args() {
		s, err := summariseFile(name, counts)
		if err != nil {
			say(errw, "summarise-audit-flows: %s: %v\n", name, err)
			return 2
		}
		for n := range s.of {
			captured[n] = true
		}
		total += s.flows
		span := s.last.Sub(s.first)
		say(out, "%s: %d flows, %d replies left out, %s from %s to %s\n", name, s.flows, s.replies,
			span.Round(time.Minute), s.first.UTC().Format(time.RFC3339), s.last.UTC().Format(time.RFC3339))
		if s.flows == 0 {
			findings = append(findings, fmt.Sprintf("empty: %s holds no flow", name))
		} else if span < minSpan {
			findings = append(findings, fmt.Sprintf("span: %s: the flows span %s, less than %s: the capture did not follow the whole run: start it with --follow before the suite and repeat the run",
				name, span.Round(time.Minute), minSpan))
		}
		if s.lost > 0 {
			findings = append(findings, fmt.Sprintf("lost: %s: %d reports of lost events: flows are missing", name, s.lost))
		}
		if len(s.nodes) > 0 {
			findings = append(findings, fmt.Sprintf("node: %s: not connected: %s: the flows of these nodes are missing", name, strings.Join(s.nodes, ", ")))
		}
	}
	var lacking []string
	for _, n := range nodes {
		if !captured[n] {
			lacking = append(lacking, n)
		}
	}
	if len(lacking) > 0 {
		findings = append(findings, fmt.Sprintf("capture: no line of any input file names %s: the flows of these nodes are missing", strings.Join(lacking, ", ")))
	}
	rows := sortedRows(counts)
	if missing := uncovered(rows, required); len(missing) > 0 {
		findings = append(findings, fmt.Sprintf("namespace: no row has %s as its source or destination", strings.Join(missing, ", ")))
	}
	if len(findings) > 0 {
		for _, f := range findings {
			say(errw, "summarise-audit-flows: %s\n", f)
		}
		say(errw, "summarise-audit-flows: nothing written\n")
		return 1
	}
	if err := os.WriteFile(*outFile, render(rows), 0o600); err != nil {
		say(errw, "summarise-audit-flows: %v\n", err)
		return 2
	}
	say(out, "wrote %s: %d rows from %d flows\n", *outFile, len(rows), total)
	return 0
}

// readList reads the namespaces that must have a row, or the nodes that must
// have a capture. A file without one is an input error: it would make the
// check pass on nothing.
func readList(name, kind string) ([]string, error) {
	b, err := os.ReadFile(name) // #nosec G304 -- the path is the command's own input
	if err != nil {
		return nil, err
	}
	var ns []string
	for _, line := range strings.Split(string(b), "\n") {
		if line = strings.TrimSpace(line); line != "" {
			ns = append(ns, line)
		}
	}
	if len(ns) == 0 {
		return nil, fmt.Errorf("%s names no %s", name, kind)
	}
	return ns, nil
}

// summariseFile adds the flows of the input file name to counts.
func summariseFile(name string, counts map[Row]int) (fileSummary, error) {
	f, err := os.Open(name) // #nosec G304 -- the path is the command's own input
	if err != nil {
		return fileSummary{}, err
	}
	defer func() { _ = f.Close() }()
	return summarise(f, counts)
}

// summarise adds the flows of one input to counts.
func summarise(r io.Reader, counts map[Row]int) (fileSummary, error) {
	s := fileSummary{of: map[string]bool{}}
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 1<<20), 16<<20)
	for n := 1; sc.Scan(); n++ {
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 {
			continue
		}
		var resp response
		if err := json.Unmarshal(line, &resp); err != nil {
			return s, fmt.Errorf("line %d: %v", n, err)
		}
		if node := resp.NodeName[strings.LastIndex(resp.NodeName, "/")+1:]; node != "" {
			s.of[node] = true
		}
		switch {
		case resp.Flow != nil:
			row, at, reply, err := toRow(resp.Flow)
			if err != nil {
				return s, fmt.Errorf("line %d: %w", n, err)
			}
			if s.flows+s.replies == 0 || at.Before(s.first) {
				s.first = at
			}
			if at.After(s.last) {
				s.last = at
			}
			if reply {
				s.replies++
				continue
			}
			s.flows++
			counts[row]++
		case resp.NodeStatus != nil:
			if resp.NodeStatus.State != "NODE_CONNECTED" {
				s.nodes = append(s.nodes, fmt.Sprintf("%s (%s)", strings.Join(resp.NodeStatus.Nodes, " "), resp.NodeStatus.State))
			}
		case len(resp.LostEvents) > 0:
			s.lost++
		default:
			return s, fmt.Errorf("line %d: neither a flow, a node status nor lost events", n)
		}
	}
	if err := sc.Err(); err != nil {
		return s, err
	}
	return s, nil
}

// toRow reads one flow: its row, its time and whether it is a reply.
func toRow(f *flowRecord) (Row, time.Time, bool, error) {
	var row Row
	at, err := time.Parse(time.RFC3339Nano, f.Time)
	if err != nil {
		return row, at, false, fmt.Errorf("the flow has no time it can read (%q)", f.Time)
	}
	if f.Verdict != "AUDIT" {
		return row, at, false, fmt.Errorf("verdict %q, not AUDIT: take the input with hubble observe --verdict AUDIT", f.Verdict)
	}
	switch f.Direction {
	case "INGRESS", "EGRESS":
		row.Direction = strings.ToLower(f.Direction)
	default:
		return row, at, false, fmt.Errorf("traffic_direction %q, not INGRESS or EGRESS", f.Direction)
	}
	if f.Source == nil || f.Destination == nil {
		return row, at, false, errors.New("the flow has no source or no destination endpoint")
	}
	if row.Source, row.SourceKind, err = peer(f.Source); err != nil {
		return row, at, false, fmt.Errorf("source: %w", err)
	}
	if row.SourceKind == "namespace" {
		row.SourceApp = app(f.Source)
		row.SourceLabels = labels(f.Source)
	}
	if row.Destination, row.DestinationKind, err = peer(f.Destination); err != nil {
		return row, at, false, fmt.Errorf("destination: %w", err)
	}
	if row.DestinationKind == "namespace" {
		row.DestinationLabels = labels(f.Destination)
	}
	row.CrossRegion = f.Source.ClusterName != "" && f.Destination.ClusterName != "" && f.Source.ClusterName != f.Destination.ClusterName
	if row.DestinationKind == "entity" && row.Destination == "world" {
		names := append([]string(nil), f.DestinationNames...)
		sort.Strings(names)
		switch {
		case len(names) > 0:
			row.Destination, row.DestinationKind = strings.TrimSuffix(names[0], "."), "dns"
		case f.IP != nil && f.IP.Destination != "":
			row.Destination, row.DestinationKind = f.IP.Destination, "address"
		default:
			return row, at, false, errors.New("destination: world, with neither a DNS name nor an address")
		}
	}
	if row.Protocol, row.Port, err = layer4(f); err != nil {
		return row, at, false, err
	}
	return row, at, f.IsReply != nil && *f.IsReply, nil
}

// peer names an endpoint: its namespace, or else its reserved entity. The pod
// of a namespace must carry its cluster's name, or a row could not tell a peer
// in the other region from one in its own.
func peer(e *endpoint) (string, string, error) {
	if e.Namespace != "" {
		if e.ClusterName == "" {
			return "", "", fmt.Errorf("identity %d of namespace %s has no cluster_name", e.Identity, e.Namespace)
		}
		return e.Namespace, "namespace", nil
	}
	for _, ent := range entities {
		for _, l := range e.Labels {
			if l == "reserved:"+ent {
				return strings.TrimSuffix(strings.TrimSuffix(ent, "-ipv4"), "-ipv6"), "entity", nil
			}
		}
	}
	return "", "", fmt.Errorf("identity %d has neither a namespace nor a reserved entity label (labels %v)", e.Identity, e.Labels)
}

// app is the app label of a pod, or else the name of its first workload.
func app(e *endpoint) string {
	for _, prefix := range appLabels {
		for _, l := range e.Labels {
			if strings.HasPrefix(l, prefix) {
				return strings.TrimPrefix(l, prefix)
			}
		}
	}
	if len(e.Workloads) > 0 {
		return e.Workloads[0].Name
	}
	return ""
}

// ownLabels are the labels every pod carries that labels leaves out: the
// namespace is the row's source or destination and the cluster is crossRegion.
var ownLabels = []string{"io.kubernetes.pod.namespace", "io.cilium.k8s.policy.cluster"}

// labels is what an endpointSelector matches of a pod: its labels of source
// k8s (those of its namespace included, io.cilium.k8s.namespace.labels.*, and
// its service account), key=value without the source, sorted and joined by
// commas, without ownLabels.
func labels(e *endpoint) string {
	var kept []string
	for _, l := range e.Labels {
		kv, ok := strings.CutPrefix(l, "k8s:")
		if !ok {
			continue
		}
		k, _, _ := strings.Cut(kv, "=")
		if k == ownLabels[0] || k == ownLabels[1] {
			continue
		}
		kept = append(kept, kv)
	}
	sort.Strings(kept)
	return strings.Join(kept, ",")
}

// layer4 is the protocol of a flow and its destination port (the ICMP type for ICMP).
func layer4(f *flowRecord) (string, uint32, error) {
	if f.L4 != nil {
		switch {
		case f.L4.TCP != nil:
			return "TCP", f.L4.TCP.DestinationPort, nil
		case f.L4.UDP != nil:
			return "UDP", f.L4.UDP.DestinationPort, nil
		case f.L4.SCTP != nil:
			return "SCTP", f.L4.SCTP.DestinationPort, nil
		case f.L4.ICMPv4 != nil:
			return "ICMPv4", f.L4.ICMPv4.Type, nil
		case f.L4.ICMPv6 != nil:
			return "ICMPv6", f.L4.ICMPv6.Type, nil
		}
	}
	return "", 0, errors.New("the flow has no layer 4 protocol of TCP, UDP, SCTP, ICMPv4 and ICMPv6")
}

// sortedRows lists the rows with their counts, sorted by every value of a row in its order.
func sortedRows(counts map[Row]int) []Row {
	rows := make([]Row, 0, len(counts))
	for k, c := range counts {
		k.Count = c
		rows = append(rows, k)
	}
	key := func(r Row) string {
		return fmt.Sprintf("%s\x00%s\x00%s\x00%s\x00%s\x00%s\x00%s\x00%s\x00%t\x00%05d\x00%s", r.Source, r.SourceKind, r.SourceApp,
			r.SourceLabels, r.Direction, r.Destination, r.DestinationKind, r.DestinationLabels, r.CrossRegion, r.Port, r.Protocol)
	}
	sort.Slice(rows, func(i, j int) bool { return key(rows[i]) < key(rows[j]) })
	return rows
}

// uncovered lists the namespaces that are the source or destination of no row.
func uncovered(rows []Row, required []string) []string {
	seen := map[string]bool{}
	for _, r := range rows {
		if r.SourceKind == "namespace" {
			seen[r.Source] = true
		}
		if r.DestinationKind == "namespace" {
			seen[r.Destination] = true
		}
	}
	var missing []string
	for _, ns := range required {
		if !seen[ns] {
			missing = append(missing, ns)
		}
	}
	return missing
}

// render writes the report: a JSON array, one row per line.
func render(rows []Row) []byte {
	var b bytes.Buffer
	b.WriteString("[\n")
	for i, r := range rows {
		line, _ := json.Marshal(r)
		b.WriteString("  ")
		b.Write(line)
		if i < len(rows)-1 {
			b.WriteString(",")
		}
		b.WriteString("\n")
	}
	b.WriteString("]\n")
	return b.Bytes()
}
