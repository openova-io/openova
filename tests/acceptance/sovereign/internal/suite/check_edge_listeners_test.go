package suite

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"reflect"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// The fixtures of check NET-G13. Region a has the edge node a-edge1 (with an
// ExternalIP of its own, 198.51.100.11, that the check must not probe) and the
// control-plane node a-cp1 behind 203.0.113.1. Region b has the edge node
// b-edge1 and two control-plane nodes behind 203.0.113.2. The registry lists
// the edge addresses efEdgeA and efEdgeB (entry_failover_test.go).

// edgeNode is a fixture node of the edge pool.
func edgeNode(name string, addresses ...string) obj {
	n := peerNode(name, "", addresses...)
	n["metadata"].(obj)["labels"].(obj)[edgeLabel] = "edge"
	return n
}

// edgePort is one container port: host 0 and protocol "" are left out.
func edgePort(container, host int, protocol string) obj {
	p := obj{"containerPort": container}
	if host != 0 {
		p["hostPort"] = host
	}
	if protocol != "" {
		p["protocol"] = protocol
	}
	return p
}

// edgePod is a fixture Pod with one container that has ports.
func edgePod(namespace, name, node string, hostNetwork bool, phase string, ports ...obj) obj {
	spec := obj{"hostNetwork": hostNetwork, "containers": []obj{{"name": "main", "ports": ports}}}
	if node != "" {
		spec["nodeName"] = node
	}
	return obj{"metadata": obj{"namespace": namespace, "name": name}, "spec": spec, "status": obj{"phase": phase}}
}

func init() {
	nodesA := []obj{
		edgeNode("a-edge1", "InternalIP", "10.20.0.9", "ExternalIP", "198.51.100.11"),
		peerNode("a-cp1", "control-plane", "InternalIP", "10.20.0.5", "ExternalIP", "203.0.113.1"),
	}
	nodesB := []obj{
		edgeNode("b-edge1", "InternalIP", "10.30.0.9"),
		peerNode("b-cp1", "control-plane", "InternalIP", "10.30.0.5", "ExternalIP", "203.0.113.2"),
		peerNode("b-cp2", "control-plane", "InternalIP", "10.30.0.7", "ExternalIP", "203.0.113.2"),
	}
	dnsdist := func(node string, protocols ...string) obj {
		ports := []obj{}
		for _, p := range protocols {
			ports = append(ports, edgePort(53, 53, p))
		}
		return edgePod("openova-system", "dnsdist-"+node, node, false, "Running", ports...)
	}
	podsA := []obj{
		dnsdist("a-edge1", "UDP", "TCP"),
		// The gateway runs in the edge node's network: its container port is the host port.
		edgePod("kube-system", "cilium-envoy-a", "a-edge1", true, "Running", edgePort(443, 0, ""), edgePort(9964, 0, "")),
		// A Pod in a control-plane node's network on a port that is not public holds nothing.
		edgePod("monitoring", "node-exporter-a", "a-cp1", true, "Running", edgePort(9100, 0, "")),
		// A container port without hostPort outside the node's network holds nothing.
		edgePod("default", "web", "a-cp1", false, "Running", edgePort(443, 0, "")),
		// A finished Pod and a Pod not placed on a node hold nothing.
		edgePod("default", "job-done", "a-cp1", false, "Succeeded", edgePort(80, 80, "")),
		edgePod("default", "unplaced", "", false, "Pending", edgePort(443, 443, "")),
	}
	podsB := []obj{dnsdist("b-edge1", "UDP", "TCP")}
	registry := efRegistry(efEdgeA, efEdgeB)
	scenario := func(nodesA, nodesB, podsA, podsB []obj, registry string) map[string]string {
		return map[string]string{
			"a nodes": kubeList(nodesA...), "b nodes": kubeList(nodesB...),
			"a pods": kubeList(podsA...), "b pods": kubeList(podsB...),
			"a configmaps flux-system": registry,
		}
	}
	initStray := edgePod("default", "init-stray", "a-cp1", false, "Running")
	initStray["spec"].(obj)["initContainers"] = []obj{{"name": "init", "ports": []obj{edgePort(8443, 8443, "TCP")}}}
	offEdge := append([]obj{
		edgePod("kube-system", "gw-stray", "a-cp1", true, "Running", edgePort(8080, 0, "TCP")),
		initStray,
	}, podsA...)
	fakeAnswers["edge-listeners"] = scenario(nodesA, nodesB, podsA, podsB, registry)
	fakeAnswers["edge-listeners-off-edge"] = scenario(nodesA, nodesB, offEdge, podsB, registry)
	fakeAnswers["edge-listeners-no-edge"] = scenario(nodesA, nodesB[1:], podsA, podsB, registry)
	fakeAnswers["edge-listeners-no-dns-tcp"] = scenario(nodesA, nodesB, podsA, []obj{dnsdist("b-edge1", "UDP")}, registry)
	fakeAnswers["edge-listeners-no-dns-udp"] = scenario(nodesA, nodesB, podsA, []obj{dnsdist("b-edge1", "TCP")}, registry)
	// A second edge node in region b that runs no dnsdist: the balancer
	// forwards to it too, so it must hold port 53 as well.
	secondEdge := append(append([]obj{}, nodesB...), edgeNode("b-edge2", "InternalIP", "10.30.0.10"))
	fakeAnswers["edge-listeners-second-edge"] = scenario(nodesA, secondEdge, podsA, podsB, registry)
	fakeAnswers["edge-listeners-one-edge"] = scenario(nodesA, nodesB, podsA, podsB, efRegistry(efEdgeA))
	fakeAnswers["edge-listeners-no-registry"] = scenario(nodesA, nodesB, podsA, podsB, kubeList())
}

// edgeNet are the fake networks of one test: the dials made, and the deadlines
// of the TCP probes.
type edgeNet struct {
	mu        sync.Mutex
	dns, tcp  []string
	deadlines []time.Duration
}

func (n *edgeNet) sorted(list []string) []string {
	n.mu.Lock()
	defer n.mu.Unlock()
	out := append([]string{}, list...)
	sort.Strings(out)
	return out
}

// fakeEdgeNet answers a DNS query only on the "<network> <address>" keys of
// answering, as a fake name server that behaves as its value names; every other
// DNS dial is refused at once. A TCP probe connects only to the addresses of
// open and to port 6443, the control, but at an address open holds with a "-"
// in front; every other one is refused at once. Nothing waits on the clock.
func fakeEdgeNet(t *testing.T, answering map[string]nsBehaviour, open ...string) *edgeNet {
	t.Helper()
	n := &edgeNet{}
	fakeNameServers(t, answering)
	inner := nameServersDial
	nameServersDial = func(ctx context.Context, network, address string) (net.Conn, error) {
		key := network + " " + address
		n.mu.Lock()
		n.dns = append(n.dns, key)
		n.mu.Unlock()
		if _, ok := answering[key]; !ok {
			return nil, errors.New("connection refused")
		}
		return inner(ctx, network, address)
	}
	saved := edgeListenersDial
	t.Cleanup(func() { edgeListenersDial = saved })
	edgeListenersDial = func(ctx context.Context, address string) (net.Conn, error) {
		n.mu.Lock()
		n.tcp = append(n.tcp, address)
		if deadline, ok := ctx.Deadline(); ok {
			n.deadlines = append(n.deadlines, time.Until(deadline))
		} else {
			n.deadlines = append(n.deadlines, 0)
		}
		n.mu.Unlock()
		if slices.Contains(open, address) || strings.HasSuffix(address, ":6443") && !slices.Contains(open, "-"+address) {
			near, far := net.Pipe()
			_ = far.Close()
			return near, nil
		}
		return nil, errors.New("connection refused")
	}
	return n
}

// edgesAnswer are the edge addresses answering over UDP and TCP, with extra
// keys merged in.
func edgesAnswer(extra map[string]nsBehaviour) map[string]nsBehaviour {
	out := map[string]nsBehaviour{}
	for _, ip := range []string{efEdgeA, efEdgeB} {
		out["udp "+ip+":53"] = nsBehaviour{}
		out["tcp "+ip+":53"] = nsBehaviour{}
	}
	for k, v := range extra {
		out[k] = v
	}
	return out
}

func TestEdgeListenersCheck(t *testing.T) {
	if _, ok := registry[edgeListenersID]; !ok || edgeListenersID != "NET-G13" {
		t.Fatalf("check %s is not registered", edgeListenersID)
	}
	if edgeListenersTimeout != 5*time.Second {
		t.Fatalf("each TCP probe must be bounded by 5 seconds, it is %s", edgeListenersTimeout)
	}
	if want := []int{53, 80, 443, 8080, 8443}; !reflect.DeepEqual(edgePublicPorts, want) {
		t.Fatalf("the public ports are %v, want the ports the edge security group opens %v", edgePublicPorts, want)
	}
	if edgeLabel != "catalyst.openova.io/node-role" {
		t.Fatalf("the edge pool label is %q", edgeLabel)
	}
	// fails runs the check on scenario and wants a FAIL whose reason holds each
	// part of want.
	fails := func(t *testing.T, scenario string, want ...string) *runner {
		t.Helper()
		r := runCheck(t, scenario, edgeListenersCheck{}, &CheckContext{}, discovered()...)
		got := r.run.Checks[0]
		if got.Status != Fail {
			t.Fatalf("want FAIL, got %+v", got)
		}
		for _, w := range want {
			if !strings.Contains(got.Reason, w) {
				t.Errorf("want the reason to hold %q, got %q", w, got.Reason)
			}
		}
		return r
	}

	t.Run("public ports on the edge nodes only, closed elsewhere, and answering edges pass", func(t *testing.T) {
		n := fakeEdgeNet(t, edgesAnswer(nil))
		r := runCheck(t, "edge-listeners", edgeListenersCheck{}, &CheckContext{}, discovered()...)
		if got := r.run.Checks[0]; got.Status != Pass {
			t.Fatalf("want PASS, got %+v", got)
		}
		ids := []string{}
		for _, s := range r.run.Steps[1:] {
			ids = append(ids, s.ID)
		}
		if want := []string{"NET-G13.1", "NET-G13.2", "NET-G13.3"}; !reflect.DeepEqual(ids, want) {
			t.Fatalf("the steps are %q, want one per region and the edge addresses: %q", ids, want)
		}
		ev := r.run.Steps[1].Evidence
		if !reflect.DeepEqual(ev["edgeNodes"], []string{"a-edge1"}) || !reflect.DeepEqual(ev["otherAddresses"], []string{"203.0.113.1"}) {
			t.Errorf("the evidence of region a is %v", ev)
		}
		wantHolders := []edgeHolder{
			{Pod: "kube-system/cilium-envoy-a", Node: "a-edge1", Port: 443, Protocol: "TCP", Edge: true},
			{Pod: "openova-system/dnsdist-a-edge1", Node: "a-edge1", Port: 53, Protocol: "TCP", Edge: true},
			{Pod: "openova-system/dnsdist-a-edge1", Node: "a-edge1", Port: 53, Protocol: "UDP", Edge: true},
		}
		if got := ev["holders"]; !reflect.DeepEqual(got, wantHolders) {
			t.Errorf("the holders of region a are %+v, want %+v", got, wantHolders)
		}
		probes, _ := r.run.Steps[2].Evidence["probes"].([]edgeProbe)
		if len(probes) != 6 || probes[0].Address != "203.0.113.2" || probes[0].Transport != "udp" || probes[0].Answered {
			t.Errorf("region b probes its one shared address once per port: %+v", probes)
		}
		// Only the addresses of the nodes that are no edge nodes are probed;
		// the edge addresses are asked for the SOA of the Sovereign.
		wantDNS := []string{"tcp 198.51.100.1:53", "tcp 198.51.100.2:53", "udp 198.51.100.1:53", "udp 198.51.100.2:53",
			"udp 203.0.113.1:53", "udp 203.0.113.2:53"}
		if got := n.sorted(n.dns); !reflect.DeepEqual(got, wantDNS) {
			t.Errorf("the DNS dials are %q, want %q", got, wantDNS)
		}
		wantTCP := []string{}
		for _, ip := range []string{"203.0.113.1", "203.0.113.2"} {
			for _, port := range []string{"443", "53", "6443", "80", "8080", "8443"} {
				wantTCP = append(wantTCP, ip+":"+port)
			}
		}
		sort.Strings(wantTCP)
		if got := n.sorted(n.tcp); !reflect.DeepEqual(got, wantTCP) {
			t.Errorf("the TCP probes are %q, want %q", got, wantTCP)
		}
		for _, d := range n.deadlines {
			if d <= 4*time.Second || d > edgeListenersTimeout {
				t.Errorf("a TCP probe is bounded by %s, want the bound of %s", d, edgeListenersTimeout)
			}
		}
		queries, _ := r.run.Steps[3].Evidence["queries"].([]nameServersQuery)
		if len(queries) != 4 || !reflect.DeepEqual(r.run.Steps[3].Evidence["edges"], []string{efEdgeA, efEdgeB}) {
			t.Fatalf("the evidence of the edge addresses is %v", r.run.Steps[3].Evidence)
		}
		for _, q := range queries {
			if q.Error != "" || q.Rcode != "NOERROR" || q.Name != "sov.test." || q.Answers != 1 {
				t.Errorf("query %+v: want an SOA answer for sov.test.", q)
			}
		}
	})

	t.Run("a public port held on a node that is no edge node fails", func(t *testing.T) {
		fakeEdgeNet(t, edgesAnswer(nil))
		r := fails(t, "edge-listeners-off-edge",
			"Pod kube-system/gw-stray holds public port 8080/TCP on node a-cp1, which is no edge node",
			"Pod default/init-stray holds public port 8443/TCP on node a-cp1, which is no edge node")
		if got := failedSteps(r); len(got) != 1 || !strings.HasPrefix(got[0], "region region-a:") {
			t.Errorf("want only region a failed, got %q", got)
		}
	})

	t.Run("a region without an edge node fails as not measured", func(t *testing.T) {
		fakeEdgeNet(t, edgesAnswer(nil))
		r := fails(t, "edge-listeners-no-edge")
		want := []string{"region region-b has no node labelled catalyst.openova.io/node-role=edge: not measured"}
		if got := failedSteps(r); !reflect.DeepEqual(got, want) {
			t.Errorf("want only region b failed as not measured, got %q", got)
		}
	})

	t.Run("no Pod holding host port 53 over TCP on an edge node fails", func(t *testing.T) {
		fakeEdgeNet(t, edgesAnswer(nil))
		r := fails(t, "edge-listeners-no-dns-tcp", "region region-b: [no Pod on edge node b-edge1 holds host port 53/TCP (dnsdist)]")
		if got := failedSteps(r); len(got) != 1 {
			t.Errorf("want one failed step, got %q", got)
		}
	})

	t.Run("no Pod holding host port 53 over UDP on an edge node fails", func(t *testing.T) {
		fakeEdgeNet(t, edgesAnswer(nil))
		r := fails(t, "edge-listeners-no-dns-udp", "region region-b: [no Pod on edge node b-edge1 holds host port 53/UDP (dnsdist)]")
		if got := failedSteps(r); len(got) != 1 {
			t.Errorf("want one failed step, got %q", got)
		}
	})

	t.Run("a second edge node without dnsdist fails", func(t *testing.T) {
		fakeEdgeNet(t, edgesAnswer(nil))
		r := fails(t, "edge-listeners-second-edge",
			"no Pod on edge node b-edge2 holds host port 53/UDP (dnsdist)",
			"no Pod on edge node b-edge2 holds host port 53/TCP (dnsdist)")
		if got := failedSteps(r); len(got) != 1 || !strings.HasPrefix(got[0], "region region-b:") || strings.Contains(got[0], "b-edge1") {
			t.Errorf("want only region b failed on b-edge2, got %q", got)
		}
	})

	t.Run("an edge address answering refused fails", func(t *testing.T) {
		fakeEdgeNet(t, edgesAnswer(map[string]nsBehaviour{"udp " + efEdgeA + ":53": {rcode: 5}}))
		fails(t, "edge-listeners", efEdgeA+":53 over udp: the answer is REFUSED")
	})

	t.Run("an edge address answering nxdomain fails", func(t *testing.T) {
		fakeEdgeNet(t, edgesAnswer(map[string]nsBehaviour{"tcp " + efEdgeA + ":53": {rcode: 3}}))
		fails(t, "edge-listeners", efEdgeA+":53 over tcp: the answer is NXDOMAIN")
	})

	t.Run("an edge address answering noerror with no record fails", func(t *testing.T) {
		fakeEdgeNet(t, edgesAnswer(map[string]nsBehaviour{"udp " + efEdgeB + ":53": {empty: true}}))
		fails(t, "edge-listeners", efEdgeB+":53 over udp: NOERROR with no answer record")
	})

	t.Run("a node that is no edge node answering on port 53 over udp fails", func(t *testing.T) {
		fakeEdgeNet(t, edgesAnswer(map[string]nsBehaviour{"udp 203.0.113.1:53": {rcode: 5}}))
		fails(t, "edge-listeners", "203.0.113.1 answers on port 53 over udp from outside: the port is open on a node that is no edge node")
	})

	t.Run("a node that is no edge node accepting a connection on a public port fails", func(t *testing.T) {
		fakeEdgeNet(t, edgesAnswer(nil), "203.0.113.2:443")
		r := fails(t, "edge-listeners", "203.0.113.2 answers on port 443 over tcp from outside")
		if got := failedSteps(r); len(got) != 1 || !strings.HasPrefix(got[0], "region region-b:") {
			t.Errorf("want only region b failed, got %q", got)
		}
	})

	t.Run("silent public ports at an address no control reaches are not judged", func(t *testing.T) {
		fakeEdgeNet(t, edgesAnswer(nil), "-203.0.113.2:6443")
		r := fails(t, "edge-listeners", "203.0.113.2: not judged: port 6443, which must be open there, does not answer from here either, so a silent port says nothing: connection refused")
		if got := failedSteps(r); len(got) != 1 || !strings.HasPrefix(got[0], "region region-b:") {
			t.Errorf("want only region b not judged, got %q", got)
		}
	})

	t.Run("an edge address answering servfail fails", func(t *testing.T) {
		fakeEdgeNet(t, edgesAnswer(map[string]nsBehaviour{"tcp " + efEdgeB + ":53": {rcode: 2}}))
		fails(t, "edge-listeners", efEdgeB+":53 over tcp: the answer is SERVFAIL")
	})

	t.Run("an edge address that does not answer fails", func(t *testing.T) {
		answering := edgesAnswer(nil)
		delete(answering, "udp "+efEdgeA+":53")
		fakeEdgeNet(t, answering)
		fails(t, "edge-listeners", efEdgeA+":53 over udp: no answer within 5s: connection refused")
	})

	t.Run("a registry without an edge address for each region fails", func(t *testing.T) {
		fakeEdgeNet(t, edgesAnswer(nil))
		fails(t, "edge-listeners-one-edge", "the network registry lists 1 edge address(es) for 2 regions")
	})

	t.Run("a region without the registry fails", func(t *testing.T) {
		fakeEdgeNet(t, edgesAnswer(nil))
		fails(t, "edge-listeners-no-registry", "region region-a has no ConfigMap flux-system/sovereign-network-registry")
	})

	t.Run("a run that did not learn the name fails", func(t *testing.T) {
		fakeEdgeNet(t, edgesAnswer(nil))
		got := runCheck(t, "edge-listeners", edgeListenersCheck{}, &CheckContext{}, priorStep("D0", "D0.1", Pass, "")).run.Checks[0]
		if got.Status != Fail || !strings.Contains(got.Reason, "step D0.1 recorded no sovereignFQDN") {
			t.Errorf("want FAIL for a run without the name, got %+v", got)
		}
	})
}

func TestEdgeHoldersSkipsFinishedPods(t *testing.T) {
	// The Pods as kubectl prints them: JSON lists decode as []any.
	var list struct {
		Items []kube.Object `json:"items"`
	}
	if err := json.Unmarshal([]byte(kubeList(
		edgePod("default", "failed", "n1", false, "Failed", edgePort(80, 80, "")),
		edgePod("default", "running", "n1", false, "Running", edgePort(80, 80, "TCP")),
	)), &list); err != nil {
		t.Fatal(err)
	}
	pods := list.Items
	want := []edgeHolder{{Pod: "default/running", Node: "n1", Port: 80, Protocol: "TCP"}}
	if got := edgeHolders(pods, map[string]bool{}); !reflect.DeepEqual(got, want) {
		t.Errorf("the holders are %+v, want %+v", got, want)
	}
}
