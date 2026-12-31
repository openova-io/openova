package suite

import (
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// The hourly firewall proof (ADR-0038 point WF4, NET-258). The CronJob
// conformance-waf-proof of bp-conformance runs it every hour in the one region
// bp-conformance is installed in (the primary region, slot 99 of the bootstrap
// kit): for each WebApplicationFirewall of that region's cluster it runs WAF-1
// and WAF-2 of journey WAF (point WF7, the same requests as gate check NET-G15)
// against the public hosts of the firewall's Gateway, measures for implementation
// coraza whether the filter runs on each edge node (waf_nodes.go), and writes the
// result through the object's status subresource. It alone writes status.ready,
// status.reason, status.lastProofAt and status.nodes; the Composition writes
// status.composed. status.nodes is removed when no node was measured, so no state
// of an earlier run stands as today's.
//
//   - status.composed is not true: ready false, reason NotComposed; the proof
//     does not run and lastProofAt keeps the time of the last proof.
//   - an older composed firewall of waf-coraza holds the same ports: ready
//     false, reason
//     PortsInUse; the proof does not run and lastProofAt keeps the time of the
//     last proof (portsHeldBy).
//   - the Gateways or HTTPRoutes cannot be read, or the Gateway of gatewayRef
//     has no listener (it is not there): ready false, reason Unreachable.
//   - a request to a host got an answer that WAF-1 or WAF-2 does not allow, or
//     no host is in mode block, so WAF-2 measured nothing (also when the
//     Gateway's routes hold no exact host name: a wildcard is not measured):
//     ready false, reason ProofFailed.
//     So is an edge node that let an attack through, or answered it with a
//     server error.
//   - else a host, or an edge node, could not be reached: ready false, reason
//     Unreachable.
//   - else WAF-1 and WAF-2 both passed, and the filter runs on every edge node: ready true, and reason is removed.
//
// Every firewall the list returns is written, whatever its proof gave; a
// firewall is never left as it was.
const (
	wafNotComposed = "NotComposed"
	wafUnreachable = "Unreachable"
	wafProofFailed = "ProofFailed"
	wafPortsInUse  = "PortsInUse"

	// wafConsoleGateway is the console's own Gateway, whose front has the ports
	// 8443 and 8080 of the nodes. The front of any other Gateway has 443 and 80.
	wafConsoleGateway = "cilium-gateway-console"
)

// wafEmbedded is a copy of the corpus folder tests/waf/corpus, which the
// image of the suite does not carry; a test holds the two equal.
//
//go:embed wafcorpus/*.txt
var wafEmbedded embed.FS

// embeddedWAFCorpus reads the requests of the corpus copy.
func embeddedWAFCorpus() ([]wafEntry, error) {
	names, err := fs.Glob(wafEmbedded, "wafcorpus/*.txt")
	if err != nil {
		return nil, err
	}
	var corpus []wafEntry
	for _, name := range names {
		text, err := wafEmbedded.ReadFile(name)
		if err != nil {
			return nil, err
		}
		entries, err := parseWAFCorpus(name, text)
		if err != nil {
			return nil, err
		}
		corpus = append(corpus, entries...)
	}
	if len(corpus) == 0 {
		return nil, errors.New("the corpus copy wafcorpus holds no request")
	}
	return corpus, nil
}

// ProveWAFs runs the proof once in the cluster of the Pod's own account (a
// Region without kubeconfig), named region in its log, and prints one line a
// firewall to out, after one line of JSON a measured edge node. It fails when the firewalls cannot be listed or a status
// could not be written; a cluster that does not serve the kind has no
// firewall to prove.
func ProveWAFs(ctx context.Context, region string, out io.Writer) error {
	corpus, err := embeddedWAFCorpus()
	if err != nil {
		return err
	}
	return proofCheck().prove(ctx, kube.Region{ID: region}, corpus, out)
}

// proofCheck makes the check ProveWAFs runs with; a test replaces it.
var proofCheck = newWAFCheck

// prove lists the firewalls of region and writes the proof of each.
func (c wafCheck) prove(ctx context.Context, region kube.Region, corpus []wafEntry, out io.Writer) error {
	list, err := c.list(ctx, region, wafKind, "-A")
	switch {
	case err != nil && strings.Contains(err.Error(), notServed):
		_, _ = fmt.Fprintf(out, "[%s] %s is not served: no firewall to prove\n", region.ID, wafKind)
		return nil
	case err != nil:
		return fmt.Errorf("[%s] the firewalls cannot be read: %w", region.ID, err)
	}
	run, client := strings.ToLower(NewRunID(c.now())), c.client()
	var failed []string
	for k, o := range list {
		var status map[string]any
		var detail error
		if holder := portsHeldBy(list, o); holder != nil {
			status = map[string]any{"ready": false, "reason": wafPortsInUse, "nodes": nil}
			detail = fmt.Errorf("the older firewall %s/%s holds the ports %s of the same nodes: the proof did not run", holder.Namespace(), holder.Name(), frontPorts(holder))
		} else {
			status, detail = c.proveOne(ctx, region, client, o, corpus, func(i, j int) string {
				return fmt.Sprintf("waf-proof=%s-%d-%d-%d-", run, k+1, i+1, j+1)
			})
		}
		if nodes, ok := status["nodes"].([]wafNode); ok {
			logNodes(ctx, slog.New(slog.NewJSONHandler(out, nil)), region.ID, o, nodes)
		}
		body, err := json.Marshal(map[string]any{"status": status})
		if err == nil {
			_, err = c.kubectl(region, ctx, nil, "patch", wafKind, o.Name(), "-n", o.Namespace(), "--subresource=status", "--type=merge", "-p", string(body))
		}
		line := fmt.Sprintf("[%s] %s/%s: %s", region.ID, o.Namespace(), o.Name(), body)
		if detail != nil {
			line += ": " + detail.Error()
		}
		if err != nil {
			failed, line = append(failed, o.Namespace()+"/"+o.Name()+": the status was not written: "+err.Error()), line+"; NOT WRITTEN: "+err.Error()
		}
		_, _ = fmt.Fprintln(out, line)
	}
	_, _ = fmt.Fprintf(out, "[%s] %d firewalls proven, %d not written\n", region.ID, len(list), len(failed))
	return joinFailures(failed)
}

// portsHeldBy returns the firewall of list that holds the ports of o's front,
// or nil. A front of waf-coraza listens on the ports of its Gateway
// (frontPorts) on the edge nodes, and Envoy binds a port once: of two firewalls
// with the same ports one front answers
// for both, and a proof of the other would measure the first one's hosts or
// none. The oldest composed one holds the ports (creationTimestamp, then
// namespace and name, so that every run names the same one). A firewall that is
// not composed holds nothing, and one of the cloud's own (native) needs no port
// of a node.
func portsHeldBy(list []kube.Object, o kube.Object) kube.Object {
	front := func(f kube.Object) bool {
		composed, _ := f.Get("status", "composed").(bool)
		return composed && f.Str("status", "implementation") == "coraza"
	}
	// RFC 3339 in UTC, as the API server writes it, sorts as text.
	age := func(f kube.Object) string {
		return f.Str("metadata", "creationTimestamp") + " " + f.Namespace() + "/" + f.Name()
	}
	if !front(o) {
		return nil
	}
	var holder kube.Object
	for _, f := range list {
		if front(f) && frontPorts(f) == frontPorts(o) && age(f) < age(o) && (holder == nil || age(f) < age(holder)) {
			holder = f
		}
	}
	return holder
}

// frontPorts names the ports the Composition waf-coraza gives the front of the
// firewall f, from the Gateway it names.
func frontPorts(f kube.Object) string {
	if f.Str("spec", "gatewayRef", "name") == wafConsoleGateway {
		return "8443 and 8080"
	}
	return "443 and 80"
}

// proveOne runs WAF-1 and WAF-2 for the firewall o, measures its edge nodes, and returns the status to
// write, and what failed. The request j to host i carries the marker mark(i, j).
func (c wafCheck) proveOne(ctx context.Context, region kube.Region, client *http.Client, o kube.Object, corpus []wafEntry, mark func(i, j int) string) (map[string]any, error) {
	if composed, _ := o.Get("status", "composed").(bool); !composed {
		return map[string]any{"ready": false, "reason": wafNotComposed, "nodes": nil}, fmt.Errorf("status.composed is %v, not true: the proof did not run", o.Get("status", "composed"))
	}
	at := c.now().UTC().Format(time.RFC3339)
	var nodes any // nil: none was measured, and what an earlier run wrote is removed
	written := func(reason string, err error) (map[string]any, error) {
		if reason == "" {
			return map[string]any{"ready": true, "reason": nil, "lastProofAt": at, "nodes": nodes}, nil
		}
		return map[string]any{"ready": false, "reason": reason, "lastProofAt": at, "nodes": nodes}, err
	}
	hosts, modes, ports, err := c.gatewayHosts(ctx, region, o)
	if err != nil { // the Gateways or HTTPRoutes cannot be read
		return written(wafUnreachable, err)
	}
	if err := nothingToMeasure(o.Namespace(), o.Str("spec", "gatewayRef", "name"), ports, hosts); err != nil {
		if len(ports) == 0 { // the Gateway of gatewayRef is not there
			return written(wafUnreachable, err)
		}
		return written(wafProofFailed, fmt.Errorf("%w: no host is in mode block, so WAF-2 measured nothing", err))
	}
	bad, unreached := c.benign(ctx, client, hosts)
	markers, denied, deniedUnreached := c.corpusRound(ctx, client, hosts, modes, "block", corpus, mark)
	blocks := len(markers)+len(denied) > 0
	var without []string
	wrong := false
	if blocks && o.Str("status", "implementation") == "coraza" {
		found, err := c.frontNodes(ctx, region, o, hosts, modes, wafByAddress)
		if err != nil {
			without = []string{err.Error()}
		} else {
			nodes = found
			without, wrong = notRunning(found)
		}
	}
	switch failures := joinFailures(slices.Concat(without, bad, denied)); {
	case len(bad) > unreached || len(denied) > deniedUnreached || wrong: // a host or a node answered, and not as WAF-1 or WAF-2 allows
		return written(wafProofFailed, failures)
	case unreached+deniedUnreached+len(without) > 0:
		return written(wafUnreachable, failures)
	case !blocks:
		return written(wafProofFailed, fmt.Errorf("no public host of the Gateway is in mode block, so WAF-2 measured nothing"))
	}
	return written("", nil)
}
