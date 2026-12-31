package suite

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// The firewall of the implementation coraza on each edge node (NET-630). Its
// front is one Envoy on each edge node, and each worker of that Envoy starts a
// copy of the filter of its own, at the start of the listener and once only. So
// the filter can be missing on one node, or in one worker of one node, while
// the public name still answers as it should.
//
// The state is measured, not read back from a record: an attack is sent to the
// node itself, on as many new connections as it takes to meet every worker, and
// each must be refused with 403. What an earlier start wrote into the log is
// therefore never the state of now, and a log that was changed or removed hides
// nothing. The nodes are listed at every run, so one that scaling added is
// measured from the next run on, and one that was started again is measured
// anew. The log of the node's Envoy is read only to say why a node was found
// without its filter, never to find it (NET-G15; the hourly proof has no right
// to read logs).
const (
	// wafEdgeNodes and wafFilterPlaced are the labels a front chooses its nodes
	// by (the Composition waf-coraza).
	wafEdgeNodes    = "catalyst.openova.io/node-role=edge"
	wafFilterPlaced = "catalyst.openova.io/coraza-filter"

	// The states of a node, and what happens to the traffic that enters by it.
	wafNodeRunning    = "Running"    // every connection's attack was refused by the filter: Judged
	wafNodeNotRunning = "NotRunning" // a worker answered without its filter: Passed or Refused
	wafNodeNoAnswer   = "NoAnswer"   // the front does not answer there: Refused
	wafTrafficJudged  = "Judged"
	wafTrafficPassed  = "Passed"
	wafTrafficRefused = "Refused"

	// wafUnknownWorkers stands for the workers of a node that does not say how
	// many processors it has.
	wafUnknownWorkers = 16
)

// wafNodeAttack is a request every firewall refuses (rule 941100 and others of
// paranoia level 1) on the path of WAF-1, which the host itself answers 200 or a
// redirect: a 403 here is the filter's.
var wafNodeAttack = wafEntry{Method: http.MethodGet, Target: "/?q=%3Cscript%3Ealert(1)%3C/script%3E"}

// wafNode is what one edge node was found to be: one entry of status.nodes.
type wafNode struct {
	Name    string `json:"name"`
	State   string `json:"state"`
	Traffic string `json:"traffic"`
	Detail  string `json:"detail,omitempty"`
}

func (n wafNode) String() string {
	s := "edge node " + n.Name + ": the filter is " + n.State + ", traffic through the node is " + n.Traffic
	if n.Detail != "" {
		s += " (" + n.Detail + ")"
	}
	return s
}

// wafReach opens a way to port of the front on node and returns its address
// (host:port) and the end of that way.
type wafReach func(ctx context.Context, node kube.Object, port int) (addr string, stop func(), err error)

// wafByAddress reaches a node by its own address in the cluster's network: the
// way of the hourly proof, which runs in that cluster.
func wafByAddress(_ context.Context, node kube.Object, port int) (string, func(), error) {
	for _, a := range node.Objects("status", "addresses") {
		if a.Str("type") == "InternalIP" {
			return net.JoinHostPort(a.Str("address"), strconv.Itoa(port)), func() {}, nil
		}
	}
	return "", nil, errors.New("the node has no InternalIP")
}

// byEnvoyPod reaches a node through its cilium-envoy Pod, which has the node's
// own network: the way of NET-G15, which may run outside the cluster.
func (c wafCheck) byEnvoyPod(region kube.Region, pods []kube.Object) wafReach {
	return func(ctx context.Context, node kube.Object, port int) (string, func(), error) {
		pod := envoyPodOf(pods, node.Name())
		if pod == nil {
			return "", nil, errors.New("the node has no cilium-envoy Pod")
		}
		return c.forward(ctx, region, pod.Namespace(), "pod/"+pod.Name(), port)
	}
}

func envoyPodOf(pods []kube.Object, node string) kube.Object {
	for _, p := range pods {
		if p.Str("spec", "nodeName") == node {
			return p
		}
	}
	return nil
}

// viaAddress is the network of requests that all reach addr, whatever their
// host resolves to, each on a new connection. The certificate is checked
// against the host, as by the public name.
func viaAddress(addr string) http.RoundTripper {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.Proxy, t.DisableKeepAlives = nil, true
	t.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{Timeout: 5 * time.Second}).DialContext(ctx, network, addr)
	}
	return t
}

// wafWorkers is the number of workers of the Envoy on node: one a processor,
// which is what Envoy starts when nobody gives it a number.
func wafWorkers(node kube.Object) int {
	if n, err := strconv.Atoi(node.Str("status", "capacity", "cpu")); err == nil && n > 0 {
		return n
	}
	return wafUnknownWorkers
}

// wafConnections is how many new connections meet each of n workers at least
// once in all but one of a thousand rounds, when the kernel gives each
// connection to one of them by chance: n workers of which each is missed with
// the chance (1-1/n)^k are missed by k connections with at most n*e^(-k/n).
func wafConnections(n int) int {
	return int(math.Ceil(float64(n) * math.Log(1000*float64(n))))
}

// frontNodes measures every edge node of region for the front of o, by the way
// reach. It is an error when there is nothing to measure: no node, or no host
// whose attacks the firewall refuses.
func (c wafCheck) frontNodes(ctx context.Context, region kube.Region, o kube.Object, hosts []string, modes map[string]string, reach wafReach) ([]wafNode, error) {
	i := slices.IndexFunc(hosts, func(h string) bool { return modes[h] == "block" })
	if i < 0 {
		return nil, errors.New("no public host is in mode block, so no edge node can be measured")
	}
	nodes, err := c.list(ctx, region, "nodes", "-l", wafEdgeNodes)
	if err != nil {
		return nil, fmt.Errorf("the edge nodes cannot be read: %w", err)
	}
	if len(nodes) == 0 {
		return nil, fmt.Errorf("no node carries the label %s: the front stands nowhere", wafEdgeNodes)
	}
	port := frontHTTPSPort(o)
	found := make([]wafNode, 0, len(nodes))
	for _, n := range nodes {
		found = append(found, c.frontNode(ctx, n, hosts[i], port, reach))
	}
	return found, nil
}

// frontNode sends the attack to host on every connection of the round and says
// what the node did with it. One lost connection in a round is no finding: a
// worker that answers nobody loses about seven (wafConnections). Two are, and
// end the round.
func (c wafCheck) frontNode(ctx context.Context, node kube.Object, host string, port int, reach wafReach) wafNode {
	found := func(state, traffic, detail string) wafNode {
		if state != wafNodeRunning {
			detail = strings.Join(append([]string{detail}, wafNodeSigns(node)...), "; ")
		}
		return wafNode{Name: node.Name(), State: state, Traffic: traffic, Detail: detail}
	}
	addr, stop, err := reach(ctx, node, port)
	if err != nil {
		return found(wafNodeNoAnswer, wafTrafficRefused, err.Error())
	}
	defer func() { stop() }()
	c.transport = c.via(addr)
	client, k := c.client(), wafConnections(wafWorkers(node))
	passed, refused, lost, sent, code := 0, 0, 0, 0, 0
	var last error
	for sent < k && lost < 2 {
		sent++
		got, err := c.ask(ctx, client, host, wafNodeAttack, "")
		switch {
		case err != nil:
			if lost, last = lost+1, err; lost > 1 {
				continue
			}
			// A port-forward ends with a connection it lost: take a new way, which
			// is there when reach returns.
			stop()
			if addr, stop, err = reach(ctx, node, port); err != nil {
				stop = func() {}
				lost, last = lost+1, err
				continue
			}
			c.transport = c.via(addr)
			client = c.client()
		case got == http.StatusForbidden:
		case got >= http.StatusInternalServerError:
			refused, code = refused+1, got
		default:
			passed, code = passed+1, got
		}
	}
	switch {
	case passed > 0:
		return found(wafNodeNotRunning, wafTrafficPassed, fmt.Sprintf("%d of %d connections let an attack through unjudged, the last with HTTP %d", passed, sent, code))
	case refused > 0:
		return found(wafNodeNotRunning, wafTrafficRefused, fmt.Sprintf("%d of %d connections answered with a server error, the last with HTTP %d", refused, sent, code))
	case lost > 1:
		return found(wafNodeNoAnswer, wafTrafficRefused, fmt.Sprintf("port %d: %d of %d connections got no answer: %v", port, lost, sent, last))
	}
	return found(wafNodeRunning, wafTrafficJudged, "")
}

// wafNodeSigns is what the node itself says about a front that does not run.
func wafNodeSigns(node kube.Object) (signs []string) {
	for _, cond := range node.Objects("status", "conditions") {
		if cond.Str("type") == "Ready" && cond.Str("status") != "True" {
			signs = append(signs, "the node is not Ready")
		}
	}
	if node.Str("metadata", "labels", wafFilterPlaced) != "placed" {
		signs = append(signs, "the filter's file is not placed there: the node has no label "+wafFilterPlaced+"=placed")
	}
	return signs
}

// notRunning returns the nodes of found on which the filter does not run, and
// whether one of them let traffic through or answered in the filter's place.
func notRunning(found []wafNode) (bad []string, answered bool) {
	for _, n := range found {
		if n.State != wafNodeRunning {
			bad, answered = append(bad, n.String()), answered || n.State == wafNodeNotRunning
		}
	}
	return bad, answered
}

// logNodes writes one line a node to log, an error where the filter does not run.
func logNodes(ctx context.Context, log *slog.Logger, region string, o kube.Object, found []wafNode) {
	for _, n := range found {
		level := slog.LevelInfo
		if n.State != wafNodeRunning {
			level = slog.LevelError
		}
		log.Log(ctx, level, "firewall filter on an edge node", "region", region, "firewall", o.Namespace()+"/"+o.Name(),
			"node", n.Name, "state", n.State, "traffic", n.Traffic, "detail", n.Detail)
	}
}

// wafStartFaults are what Envoy writes when a copy of the filter did not start,
// the words that say most first: the filter crashed while it read its rules, it
// refused them, its file is missing, or no more than that it did not start.
var wafStartFaults = []string{"proxy_on_configure failed", "Failed to parse", "Invalid path", "failed to load"}

// startRecord says what the log of the Envoy on node holds about the start of
// its filter. It is read for a node that was measured to be without it, and
// changes nothing about that finding: the kubelet keeps the newest file only,
// so the line can be gone.
func (c wafCheck) startRecord(ctx context.Context, region kube.Region, pods []kube.Object, node string) string {
	pod := envoyPodOf(pods, node)
	if pod == nil {
		return "the node has no cilium-envoy Pod"
	}
	out, err := c.kubectl(region, ctx, nil, "logs", "-n", pod.Namespace(), pod.Name(), "-c", "cilium-envoy")
	if err != nil {
		return "the log of its Envoy cannot be read: " + err.Error()
	}
	last, best := "", len(wafStartFaults)
	for _, line := range strings.Split(string(out), "\n") {
		// A line of the rules repeats what a request holds, so anyone can write into it.
		if strings.Contains(line, "Coraza: ") {
			continue
		}
		says := slices.IndexFunc(wafStartFaults, func(f string) bool { return strings.Contains(line, f) })
		if says >= 0 && says <= best {
			last, best = strings.TrimSpace(line), says
		}
	}
	if last == "" {
		return "the log of its Envoy no longer holds the start, or names no fault of it"
	}
	if len(last) > 300 {
		last = last[:300] + "..."
	}
	return "its Envoy wrote: " + last
}

// nodesStep is step WAF-6 of NET-G15 for the firewall o: every edge node of
// region is named with its state, and each must be Running.
func (c wafCheck) nodesStep(ctx context.Context, region kube.Region, o kube.Object, hosts []string, modes map[string]string, ev Evidence) error {
	pods, err := c.list(ctx, region, "pods", "-n", "kube-system", "-l", "k8s-app=cilium-envoy")
	if err != nil {
		return fmt.Errorf("the cilium-envoy Pods cannot be read: %w", err)
	}
	found, err := c.frontNodes(ctx, region, o, hosts, modes, c.byEnvoyPod(region, pods))
	if err != nil {
		return err
	}
	for i, n := range found {
		if n.State != wafNodeRunning {
			found[i].Detail += "; " + c.startRecord(ctx, region, pods, n.Name)
		}
	}
	bad, _ := notRunning(found)
	ev["nodes"], ev["failed"] = found, bad
	return joinFailures(bad)
}
