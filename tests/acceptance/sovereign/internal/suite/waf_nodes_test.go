package suite

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"math/rand"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// wafEdgeNode is an edge node of a stand-in cluster: name and address, cpus
// processors, Ready, with the filter's file placed.
func wafEdgeNode(name, address string, cpus int) obj {
	return obj{"metadata": obj{"name": name, "labels": obj{"catalyst.openova.io/node-role": "edge", wafFilterPlaced: "placed"}},
		"status": obj{"capacity": obj{"cpu": strconv.Itoa(cpus)}, "conditions": []any{obj{"type": "Ready", "status": "True"}},
			"addresses": []any{obj{"type": "Hostname", "address": name}, obj{"type": "InternalIP", "address": address}}}}
}

// edgeFront is the front of one node: it answers connection k (from 0) as
// answer says, and 403 where answer is nil. It holds each request to be the
// attack, for a host in mode block.
type edgeFront struct {
	t      *testing.T
	answer func(k int) (int, error)
	host   string // the host of the requests
	k      int
}

func (f *edgeFront) RoundTrip(r *http.Request) (*http.Response, error) {
	if q := r.URL.Query().Get("q"); q != "<script>alert(1)</script>" || r.URL.Path != "/" {
		f.t.Errorf("a node was sent %s, not the attack", r.URL)
	}
	code, err := http.StatusForbidden, error(nil)
	if f.answer != nil {
		code, err = f.answer(f.k)
	}
	f.k++
	f.host = r.URL.Host
	if err != nil {
		return nil, err
	}
	w := httptest.NewRecorder()
	w.WriteHeader(code)
	return w.Result(), nil
}

// oneIn answers every n-th connection with code: one worker of n has no filter.
func oneIn(n, code int) func(int) (int, error) {
	return func(k int) (int, error) {
		if k%n == n-1 {
			return code, nil
		}
		return http.StatusForbidden, nil
	}
}

func silent(int) (int, error) { return 0, errors.New("connect: connection refused") }

// proveNodes runs the hourly proof on one front of waf-coraza over nodes, whose
// fronts, by address and port, answer as fronts says; the public name answers as
// it should. It returns the status written and the log.
func proveNodes(t *testing.T, gateway string, nodes []obj, fronts map[string]*edgeFront) (map[string]any, string) {
	t.Helper()
	f := &proofFake{nodes: nodes, fronts: fronts,
		firewalls: []proofFirewall{{ns: "web", composed: true, created: "2026-11-01T00:00:00Z", gateway: gateway}}}
	out, err := f.prove(t)
	if err != nil {
		t.Fatalf("the proof failed: %v\n%s", err, out)
	}
	return f.patches["web"], out
}

// TestWAFProofNamesEachNode: while the public name answers as it should, the
// proof finds the filter missing on one node, or in one worker of it, writes
// each node with its state and what happens to its traffic, and is not ready.
func TestWAFProofNamesEachNode(t *testing.T) {
	good := map[string]any{"name": "edge-1", "state": "Running", "traffic": "Judged"}
	unready := wafEdgeNode("edge-2", "10.0.0.2", 4)
	unready["status"].(obj)["conditions"] = []any{obj{"type": "Ready", "status": "Unknown"}}
	unplaced := wafEdgeNode("edge-2", "10.0.0.2", 4)
	delete(unplaced["metadata"].(obj)["labels"].(obj), wafFilterPlaced)
	homeless := wafEdgeNode("edge-2", "10.0.0.2", 4)
	homeless["status"].(obj)["addresses"] = []any{}
	for name, c := range map[string]struct {
		node                           obj
		answer                         func(int) (int, error)
		ready                          bool
		reason, state, traffic, detail string
	}{
		"the filter runs": {ready: true, state: "Running", traffic: "Judged"},
		"one worker of four lets requests through": {answer: oneIn(4, 200), reason: "ProofFailed", state: "NotRunning", traffic: "Passed",
			detail: "8 of 34 connections let an attack through unjudged, the last with HTTP 200"},
		"one worker of four refuses everybody": {answer: oneIn(4, 503), reason: "ProofFailed", state: "NotRunning", traffic: "Refused",
			detail: "8 of 34 connections answered with a server error, the last with HTTP 503"},
		"no worker answers": {answer: silent, reason: "Unreachable", state: "NoAnswer", traffic: "Refused",
			detail: "port 443: 2 of 2 connections got no answer"},
		"one lost connection is no finding": {answer: func(k int) (int, error) {
			if k == 3 {
				return silent(k)
			}
			return 403, nil
		}, ready: true, state: "Running", traffic: "Judged"},
		"a node that is starting again": {node: unready, answer: silent, reason: "Unreachable", state: "NoAnswer", traffic: "Refused", detail: "the node is not Ready"},
		"a new node without the filter's file": {node: unplaced, answer: silent, reason: "Unreachable", state: "NoAnswer", traffic: "Refused",
			detail: "the node has no label catalyst.openova.io/coraza-filter=placed"},
		"a node without an address": {node: homeless, reason: "Unreachable", state: "NoAnswer", traffic: "Refused", detail: "the node has no InternalIP"},
	} {
		t.Run(name, func(t *testing.T) {
			node := c.node
			if node == nil {
				node = wafEdgeNode("edge-2", "10.0.0.2", 4)
			}
			one, two := &edgeFront{t: t}, &edgeFront{t: t, answer: c.answer}
			status, out := proveNodes(t, "", []obj{wafEdgeNode("edge-1", "10.0.0.1", 4), node}, map[string]*edgeFront{"10.0.0.1:443": one, "10.0.0.2:443": two})
			reason, _ := status["reason"].(string)
			nodes, _ := status["nodes"].([]any)
			if status["ready"] != c.ready || reason != c.reason || len(nodes) != 2 || !reflect.DeepEqual(nodes[0], good) {
				t.Fatalf("status %v, want ready %v, reason %q and two nodes of which edge-1 is %v", status, c.ready, c.reason, good)
			}
			second := nodes[1].(map[string]any)
			detail, _ := second["detail"].(string)
			if second["name"] != "edge-2" || second["state"] != c.state || second["traffic"] != c.traffic || !strings.Contains(detail, c.detail) || (c.detail == "") != (detail == "") {
				t.Errorf("edge-2 is %v, want %s, %s and a detail with %q", second, c.state, c.traffic, c.detail)
			}
			if one.k != 34 || one.host != "a.web.example" {
				t.Errorf("edge-1 got %d connections for %q, want 34 for a.web.example", one.k, one.host)
			}
			// One line of JSON a node, an error where the filter does not run.
			levels := map[string]string{}
			for _, l := range strings.Split(out, "\n") {
				var line struct{ Level, Node, State, Traffic, Firewall, Region string }
				if strings.HasPrefix(l, "{") {
					if err := json.Unmarshal([]byte(l), &line); err != nil {
						t.Errorf("not JSON: %s", l)
					}
					levels[line.Node] = strings.Join([]string{line.Level, line.State, line.Traffic, line.Firewall, line.Region}, " ")
				}
			}
			level := map[bool]string{true: "INFO", false: "ERROR"}[c.ready]
			if want := map[string]string{"edge-1": "INFO Running Judged web/edge region-a", "edge-2": level + " " + c.state + " " + c.traffic + " web/edge region-a"}; !reflect.DeepEqual(levels, want) {
				t.Errorf("the log names %v, want %v\n%s", levels, want, out)
			}
		})
	}
}

// TestWAFProofNodesOfNow: each run lists the nodes anew. A node that scaling
// added since the last run is measured, one that was started again is measured
// anew, one that is gone is named no longer, and the status holds nothing of an
// earlier run.
func TestWAFProofNodesOfNow(t *testing.T) {
	states := func(status map[string]any) string {
		var s []string
		nodes, _ := status["nodes"].([]any)
		for _, n := range nodes {
			s = append(s, n.(map[string]any)["name"].(string)+" "+n.(map[string]any)["state"].(string))
		}
		return strings.Join(s, ", ")
	}
	one, two, three := wafEdgeNode("edge-1", "10.0.0.1", 2), wafEdgeNode("edge-2", "10.0.0.2", 2), wafEdgeNode("edge-3", "10.0.0.3", 2)
	for _, run := range []struct {
		name   string
		nodes  []obj
		fronts map[string]*edgeFront
		want   string
	}{
		{"two nodes", []obj{one, two}, map[string]*edgeFront{"10.0.0.1:443": {t: t}, "10.0.0.2:443": {t: t}}, "edge-1 Running, edge-2 Running"},
		{"edge-3 was added, edge-2 is starting again", []obj{one, two, three},
			map[string]*edgeFront{"10.0.0.1:443": {t: t}, "10.0.0.2:443": {t: t, answer: silent}, "10.0.0.3:443": {t: t, answer: oneIn(2, 200)}},
			"edge-1 Running, edge-2 NoAnswer, edge-3 NotRunning"},
		{"edge-2 is back, its filter did not start; edge-1 is gone", []obj{two, three},
			map[string]*edgeFront{"10.0.0.2:443": {t: t, answer: oneIn(2, 200)}, "10.0.0.3:443": {t: t}}, "edge-2 NotRunning, edge-3 Running"},
	} {
		if status, _ := proveNodes(t, "", run.nodes, run.fronts); states(status) != run.want {
			t.Errorf("%s: %q, want %q", run.name, states(status), run.want)
		}
	}
	// The front of the console's own Gateway has port 8443.
	if status, _ := proveNodes(t, wafConsoleGateway, []obj{one}, map[string]*edgeFront{"10.0.0.1:8443": {t: t}}); status["ready"] != true {
		t.Errorf("the console's front: %v", status)
	}
	// Without an edge node the front stands nowhere: never ready, and no node is named.
	if status, _ := proveNodes(t, "", []obj{}, nil); status["ready"] != false || status["reason"] != "Unreachable" || status["nodes"] != nil {
		t.Errorf("no edge node: %v", status)
	}
}

// wafStartLine is what Envoy wrote when a worker's copy of the filter did not
// start (platform/crossplane-claims/firewall-filter-measurements.md; the call that fails is the one of
// tests/waf/front/starts_test.go).
const wafStartLine = "[critical][wasm] wasm log coraza-filter: proxy_on_configure failed: Uncaught RuntimeError: memory access out of bounds"

// gateNodes runs step WAF-6 of NET-G15 on two nodes: the fronts answer as
// first and second say, and their Envoys' logs hold logs, by Pod. It returns the
// step's evidence and error, and the Pods whose log was read.
func gateNodes(t *testing.T, first, second func(int) (int, error), logs map[string]string) (nodes []wafNode, read []string, err error) {
	t.Helper()
	fronts := map[string]*edgeFront{"127.0.0.1:1": {t: t, answer: first}, "127.0.0.1:2": {t: t, answer: second}}
	pod := func(name, node string) obj {
		return obj{"metadata": obj{"name": name, "namespace": "kube-system"}, "spec": obj{"nodeName": node}}
	}
	opened, stopped := 0, 0
	c := wafCheck{scheme: "http",
		kubectl: func(_ kube.Region, _ context.Context, _ io.Reader, args ...string) ([]byte, error) {
			switch q := strings.Join(args, " "); q {
			case "get nodes -l catalyst.openova.io/node-role=edge -o json":
				return []byte(kubeList(wafEdgeNode("edge-1", "10.0.0.1", 4), wafEdgeNode("edge-2", "10.0.0.2", 4))), nil
			case "get pods -n kube-system -l k8s-app=cilium-envoy -o json":
				return []byte(kubeList(pod("envoy-0", "worker"), pod("envoy-1", "edge-1"), pod("envoy-2", "edge-2"))), nil
			case "logs -n kube-system envoy-1 -c cilium-envoy", "logs -n kube-system envoy-2 -c cilium-envoy":
				read = append(read, args[3])
				return []byte(logs[args[3]]), nil
			default:
				t.Errorf("unexpected kubectl %s", q)
				return nil, errors.New("unexpected")
			}
		},
		via: func(addr string) http.RoundTripper { return fronts[addr] },
		forward: func(_ context.Context, _ kube.Region, namespace, target string, port int) (string, func(), error) {
			if namespace != "kube-system" || port != 443 {
				t.Errorf("a way to %s/%s port %d", namespace, target, port)
			}
			opened++
			return "127.0.0.1:" + strings.TrimPrefix(target, "pod/envoy-"), func() { stopped++ }, nil
		}}
	ev := Evidence{}
	err = c.nodesStep(context.Background(), kube.Region{ID: "region-a"}, kube.Object{"spec": obj{"gatewayRef": obj{"name": "gw"}}},
		[]string{"a.example", "b.example"}, map[string]string{"a.example": "detect", "b.example": "block"}, ev)
	nodes, _ = ev["nodes"].([]wafNode)
	if opened < 2 || stopped != opened || fronts["127.0.0.1:1"].host != "b.example" {
		t.Errorf("%d of %d ways were closed, want all of two or more; the attack went to %q, want the host in mode block", stopped, opened, fronts["127.0.0.1:1"].host)
	}
	return nodes, read, err
}

// TestWAFNodesOldLineAndChangedLog: the state is measured now. The line of an
// earlier start in the log of a filter that runs is not today's fault, and a
// fault whose line went with a changed log is found all the same.
func TestWAFNodesOldLineAndChangedLog(t *testing.T) {
	// An old line, and a filter that runs now on both nodes.
	nodes, read, err := gateNodes(t, nil, nil, map[string]string{"envoy-1": wafStartLine, "envoy-2": wafStartLine})
	if err != nil || len(read) != 0 || !reflect.DeepEqual(nodes, []wafNode{{Name: "edge-1", State: "Running", Traffic: "Judged"}, {Name: "edge-2", State: "Running", Traffic: "Judged"}}) {
		t.Errorf("an old line of a filter that runs now: nodes %v, logs read %v, error %v", nodes, read, err)
	}
	// A new fault on edge-2, whose log has just been changed: the new file does not hold the line.
	nodes, read, err = gateNodes(t, nil, oneIn(4, 200), map[string]string{"envoy-1": wafStartLine, "envoy-2": "[info] a new file\n"})
	if err == nil || strings.Contains(err.Error(), "edge-1") || !strings.Contains(err.Error(), "edge node edge-2: the filter is NotRunning, traffic through the node is Passed") ||
		!strings.Contains(err.Error(), "no longer holds the start") || !slices.Equal(read, []string{"envoy-2"}) || len(nodes) != 2 || nodes[0].State != "Running" {
		t.Errorf("a new fault in a changed log: nodes %v, logs read %v, error %v", nodes, read, err)
	}
	// The same fault with its line in the log, after one of an earlier start: the
	// newest is given as the cause. A line of the rules, which repeats what a
	// request held, is not.
	const earlier = "[critical][wasm] wasm log coraza-filter: proxy_on_configure failed: an earlier start\n"
	_, _, err = gateNodes(t, nil, oneIn(4, 200), map[string]string{"envoy-2": earlier + wafStartLine + "\nCoraza: Warning. proxy_on_configure failed by a request\n"})
	if err == nil || !strings.Contains(err.Error(), "its Envoy wrote: "+wafStartLine) || strings.Contains(err.Error(), "by a request") {
		t.Errorf("a fault with its line: %v", err)
	}
	// A filter that refused its rules says so in other words; the line that names the rule is given.
	const refused = "[critical][wasm] wasm log coraza: Failed to parse directives: invalid rule engine status"
	_, _, err = gateNodes(t, nil, silent, map[string]string{"envoy-2": refused + "\n[critical][wasm] Plugin coraza-filter failed to load\n"})
	if err == nil || !strings.Contains(err.Error(), "NoAnswer, traffic through the node is Refused") || !strings.Contains(err.Error(), "its Envoy wrote: "+refused) {
		t.Errorf("a filter that refused its rules: %v", err)
	}
}

// TestWAFNodeTakesANewWay: a connection that is lost takes its port-forward with
// it, so the next one goes a new way. A way that cannot be had again is the
// second loss: the node gives no answer.
func TestWAFNodeTakesANewWay(t *testing.T) {
	for want, again := range map[string]error{wafNodeRunning: nil, wafNodeNoAnswer: errors.New("no way")} {
		opened, open := 0, 0
		reach := func(context.Context, kube.Object, int) (string, func(), error) {
			if opened++; opened > 1 && again != nil {
				return "", nil, again
			}
			open++
			return strconv.Itoa(opened), func() { open-- }, nil
		}
		c := wafCheck{scheme: "http", via: func(addr string) http.RoundTripper {
			return &edgeFront{t: t, answer: func(k int) (int, error) {
				if addr == "1" && k >= 3 { // the first way is dead for good
					return silent(k)
				}
				return http.StatusForbidden, nil
			}}
		}}
		got := c.frontNode(context.Background(), kube.Object(wafEdgeNode("edge-1", "10.0.0.1", 4)), "a.example", 443, reach)
		if got.State != want || opened != 2 || open != 0 {
			t.Errorf("the node is %v after %d ways of which %d are still open, want %s after 2 and none", got, opened, open, want)
		}
	}
}

// TestWAFNodesNothingToMeasure: nothing that could not be measured counts as running.
func TestWAFNodesNothingToMeasure(t *testing.T) {
	c := wafCheck{kubectl: func(kube.Region, context.Context, io.Reader, ...string) ([]byte, error) {
		return nil, errors.New("nodes is forbidden")
	}}
	for want, modes := range map[string]map[string]string{"no public host is in mode block": {"a.example": "detect"}, "nodes is forbidden": {"a.example": "block"}} {
		if found, err := c.frontNodes(context.Background(), kube.Region{}, kube.Object{}, []string{"a.example"}, modes, wafByAddress); err == nil || !strings.Contains(err.Error(), want) || found != nil {
			t.Errorf("nodes %v, error %v, want %q", found, err, want)
		}
	}
	if _, _, err := (wafCheck{}).byEnvoyPod(kube.Region{}, nil)(context.Background(), kube.Object(wafEdgeNode("edge-1", "10.0.0.1", 2)), 443); err == nil {
		t.Error("a node without a cilium-envoy Pod is reached")
	}
}

// TestWAFConnections: a round meets every worker, by chance, in at least 999 of
// 1000 rounds; and a node that names no processors gets the round of 16.
func TestWAFConnections(t *testing.T) {
	r := rand.New(rand.NewSource(630)) //nolint:gosec // G404: a repeatable draw of a test
	for _, n := range []int{1, 2, 4, 8, 16, 64} {
		missed := 0
		for range 20000 {
			met, left := make([]bool, n), n
			for range wafConnections(n) {
				if w := r.Intn(n); !met[w] {
					met[w], left = true, left-1
				}
			}
			if left > 0 {
				missed++
			}
		}
		if missed > 30 {
			t.Errorf("%d workers, %d connections: %d of 20000 rounds missed one", n, wafConnections(n), missed)
		}
	}
	if got := wafWorkers(kube.Object{}); got != 16 {
		t.Errorf("a node without a capacity has %d workers, want 16", got)
	}
}

// TestWAFViaAddress: every request reaches the address, whatever its host is,
// and each on a connection of its own, or one worker would answer them all.
func TestWAFViaAddress(t *testing.T) {
	connections, hosts := make(chan string, 10), make(chan string, 10)
	s := httptest.NewUnstartedServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { hosts <- r.Host }))
	s.Config.ConnState = func(c net.Conn, state http.ConnState) {
		if state == http.StateNew {
			connections <- c.RemoteAddr().String()
		}
	}
	s.Start()
	defer s.Close()
	client := &http.Client{Transport: viaAddress(s.Listener.Addr().String()), Timeout: 10 * time.Second}
	for range 3 {
		res, err := client.Get("http://a.example/")
		if err != nil {
			t.Fatal(err)
		}
		_ = res.Body.Close()
		if h := <-hosts; h != "a.example" {
			t.Errorf("the host is %q", h)
		}
	}
	if len(connections) != 3 {
		t.Errorf("3 requests took %d connections", len(connections))
	}
}

// TestWAFNodeStatesOfTheDefinition: the definition admits the states the proof
// writes, and no other; the API server would refuse the whole status.
func TestWAFNodeStatesOfTheDefinition(t *testing.T) {
	b, err := os.ReadFile("../../../../../platform/crossplane-claims/chart/templates/xrds/webapplicationfirewall.yaml")
	if err != nil {
		t.Fatal(err)
	}
	for _, values := range [][]string{{wafNodeRunning, wafNodeNotRunning, wafNodeNoAnswer}, {wafTrafficJudged, wafTrafficPassed, wafTrafficRefused}} {
		if enum := "enum: [" + strings.Join(values, ", ") + "]"; strings.Count(string(b), enum) != 1 {
			t.Errorf("the definition does not hold %s once", enum)
		}
	}
}
