package suite

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// Step WAF-7 of check NET-G15 asks each edge node by itself for every host. WAF-6
// (waf_nodes.go) measures whether the filter runs there, in every worker. WAF-1 to WAF-3
// ask a host by its name, so one node of one region answers: a node whose front
// lacks a host, or never started, stays unseen until a user meets it. Here a
// kubectl port-forward to the cilium-envoy Pod of each edge node, which runs in
// the network of the node, reaches the front's own HTTPS port there. No outside
// address of the node is needed, and nothing is opened. On every edge node each
// public host of the firewall, those of the Organizations included,
//
//   - answers a benign GET / with 200 or a redirect;
//   - answers one request of the corpus in its mode: 403 in block; in detect it
//     passes and the log of that node's Pod names it;
//   - answers 421 when the request names another host than the TLS handshake.

// wafForward is portForward; a test replaces it.
type wafForward func(ctx context.Context, region kube.Region, namespace, target string, port int) (string, func(), error)

// frontHTTPSPort is the HTTPS port of the front of the firewall o (frontPorts).
func frontHTTPSPort(o kube.Object) int {
	port, _, _ := strings.Cut(frontPorts(o), " ")
	n, _ := strconv.Atoi(port)
	return n
}

// edgeFronts asks every edge node of region for hosts, and returns the first
// failures. The requests carry the marker mark(node, host).
func (c wafCheck) edgeFronts(ctx context.Context, region kube.Region, o kube.Object, hosts []string, modes map[string]string, corpus []wafEntry, mark func(node, host int) string, ev Evidence) error {
	probe := slices.IndexFunc(corpus, func(e wafEntry) bool { return e.Body == "" })
	if probe < 0 {
		return errors.New("the corpus holds no request without a body")
	}
	nodes, err := c.list(ctx, region, "nodes")
	if err != nil {
		return err
	}
	pods, err := c.list(ctx, region, "pods", "-A", "-l", "k8s-app=cilium-envoy")
	if err != nil {
		return err
	}
	proxies := map[string]kube.Object{}
	for _, p := range pods {
		if p.Str("status", "phase") == "Running" {
			proxies[p.Str("spec", "nodeName")] = p
		}
	}
	edges := []string{}
	for _, n := range nodes {
		if n.Str("metadata", "labels", edgeLabel) == "edge" {
			edges = append(edges, n.Name())
		}
	}
	sort.Strings(edges)
	port := frontHTTPSPort(o)
	ev["edgeNodes"], ev["port"], ev["hosts"] = edges, port, len(hosts)
	if len(edges) == 0 {
		return fmt.Errorf("region %s has no node labelled %s=edge: not measured", region.ID, edgeLabel)
	}
	var bad []string
	for i, node := range edges {
		pod, ok := proxies[node]
		if !ok {
			bad = append(bad, node+": no running cilium-envoy Pod")
			continue
		}
		for _, why := range c.edgeFront(ctx, region, pod, port, hosts, modes, corpus[probe], func(host int) string { return mark(i, host) }) {
			bad = append(bad, node+": "+why)
		}
	}
	ev["failed"] = bad
	return joinFailures(bad)
}

// edgeFront asks the front on the node of pod for each of hosts.
func (c wafCheck) edgeFront(ctx context.Context, region kube.Region, pod kube.Object, port int, hosts []string, modes map[string]string, probe wafEntry, mark func(host int) string) (bad []string) {
	address, stop, err := c.everyHost(ctx, region, pod.Namespace(), "pod/"+pod.Name(), port)
	if err != nil {
		return []string{err.Error()}
	}
	defer stop()
	base, ok := c.transport.(*http.Transport)
	if !ok {
		base = http.DefaultTransport.(*http.Transport)
	}
	// Every host by its own name and certificate, and all at this one node.
	through := base.Clone()
	through.Proxy = nil
	through.DialContext = func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{Timeout: 5 * time.Second}).DialContext(ctx, "tcp", address)
	}
	defer through.CloseIdleConnections()
	node := c
	node.transport = through
	client, start, markers := node.client(), c.now(), map[string]string{}
	benign := wafEntry{Method: http.MethodGet, Target: "/"}
	for i, h := range hosts {
		code, err := c.ask(ctx, client, h, benign, "")
		if err != nil { // its other requests would say the same
			bad = append(bad, h+": "+err.Error())
			continue
		}
		if !slices.Contains(openCodes, code) {
			bad = append(bad, fmt.Sprintf("%s: a benign GET / answers HTTP %d", h, code))
		}
		marker := mark(i)
		code, err = c.ask(ctx, client, h, probe, marker)
		switch {
		case err != nil:
			bad = append(bad, h+": "+err.Error())
		case modes[h] == "block" && code != http.StatusForbidden:
			bad = append(bad, fmt.Sprintf("%s: HTTP %d for corpus rule %d, not denied", h, code, probe.Rule))
		case modes[h] != "block" && code == http.StatusForbidden:
			bad = append(bad, h+": HTTP 403, denied in mode detect")
		case modes[h] != "block":
			markers[marker] = h
		}
		other := hosts[(i+1)%len(hosts)]
		if other == h {
			other = "another-host." + h
		}
		if code, err = c.askMixed(ctx, client, h, other); err != nil || code != http.StatusMisdirectedRequest {
			bad = append(bad, fmt.Sprintf("a request for %s with the TLS name %s: HTTP %d %v, not 421", other, h, code, err))
		}
	}
	if len(markers) == 0 {
		return bad
	}
	log, err := c.kubectl(region, ctx, nil, "logs", "-n", pod.Namespace(), pod.Name(), "-c", "cilium-envoy", "--since="+strconv.Itoa(int(c.now().Sub(start).Seconds())+120)+"s")
	if err != nil {
		return append(bad, err.Error())
	}
	var unseen []string
	for marker, h := range markers {
		if !slices.ContainsFunc(strings.Split(string(log), "\n"), func(l string) bool { return strings.Contains(l, "Coraza") && strings.Contains(l, marker) }) {
			unseen = append(unseen, h+": a corpus request passed and this node's log does not name it")
		}
	}
	sort.Strings(unseen)
	return append(bad, unseen...)
}

// askMixed sends a GET / for host over a connection whose TLS name is name.
func (c wafCheck) askMixed(ctx context.Context, client *http.Client, name, host string) (int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, nonEmpty(c.scheme, "https")+"://"+name+"/", nil)
	if err != nil {
		return 0, err
	}
	req.Host = host
	res, err := client.Do(req)
	if err != nil {
		return 0, err
	}
	defer func() { _ = res.Body.Close() }()
	return res.StatusCode, nil
}
