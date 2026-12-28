package suite

import (
	"context"
	"errors"
	"fmt"
	"net"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/openova-io/openova/tests/acceptance/sovereign/internal/kube"
)

// Check NET-G13, the public listeners of the Sovereign are on its edge nodes
// only.
//
// The public ports are the ones the edge security group opens to every
// source: 53 over UDP and TCP (the name server, dnsdist) and 80, 443, 8080 and
// 8443 over TCP (the gateway). The edge nodes are the nodes with the label
// catalyst.openova.io/node-role=edge. A Pod holds a public port on its node
// when a container port carries it as hostPort, or when the Pod runs in the
// node's network (spec.hostNetwork) and the container port is that port. For
// each region:
//
//   - the region has edge nodes; every Pod that is placed on a node and not
//     finished (status.phase neither Succeeded nor Failed) and holds a public
//     port runs on an edge node; and EACH edge node carries a Pod that holds
//     host port 53 over UDP and one over TCP (the balancer forwards to every
//     edge node);
//   - from the gate run's machine, outside every network of the Sovereign,
//     the outside address of every node that is no edge node gets no reply to
//     a query on port 53 over UDP and accepts no connection on a public port
//     over TCP: the general security group keeps them closed. The address is
//     the node's ExternalIP; for a control plane without one it is the
//     recorded address (nodesOutsideAddresses). The evidence names the nodes
//     whose outside address nobody states: they are judged by their Pods only.
//     So a region can pass without a dial: when no node outside its edge pool
//     has a known address. The evidence then holds a note that says so.
//     An address counts as closed only when the same machine reaches its port
//     6443; else it is not judged and the step fails (closedNotJudged).
//
// A last step reads the edge addresses of the network registry
// (flux-system/sovereign-network-registry, as check ENTRY reads them): each
// region has one, and each answers an SOA query for the Sovereign's domain
// over UDP and over TCP within the query bound, with a NOERROR reply that
// carries at least one answer (REFUSED, NXDOMAIN and an empty NOERROR fail).
// That is the address the parent's glue names.
//
// The evidence holds the edge nodes, the holders of public ports, and every
// probe. The check creates nothing.
const edgeListenersID = "NET-G13"

// edgeLabel is the label of the nodes of the edge pool.
const edgeLabel = "catalyst.openova.io/node-role"

// edgePublicPorts are the ports the edge security group opens to every source.
var edgePublicPorts = []int{53, 80, 443, 8080, 8443}

// edgeListenersTimeout bounds each TCP probe of a port that must stay closed.
var edgeListenersTimeout = 5 * time.Second

// edgeListenersDial opens the TCP connection of one probe. The tests replace it.
var edgeListenersDial = func(ctx context.Context, address string) (net.Conn, error) {
	return (&net.Dialer{}).DialContext(ctx, "tcp", address)
}

// edgeHolder is one Pod that holds a public port on its node.
type edgeHolder struct {
	Pod      string `json:"pod"`
	Node     string `json:"node"`
	Port     int    `json:"port"`
	Protocol string `json:"protocol"`
	Edge     bool   `json:"edge"`
}

// edgeProbe is one probe from outside of an address that must stay closed.
type edgeProbe struct {
	Address   string `json:"address"`
	Transport string `json:"transport"`
	Port      int    `json:"port"`
	Answered  bool   `json:"answered"`
	Error     string `json:"error,omitempty"`
}

type edgeListenersCheck struct{}

func init() { RegisterCheck(edgeListenersCheck{}) }

func (edgeListenersCheck) ID() string { return edgeListenersID }

func (edgeListenersCheck) Run(ctx context.Context, cc *CheckContext, rec StepRecorder) error {
	fqdn := strings.TrimSuffix(sovereignFQDN(cc.Prior), ".")
	if fqdn == "" {
		return errors.New("the run did not learn the name of the Sovereign: step D0.1 recorded no sovereignFQDN")
	}
	if len(cc.Regions) == 0 {
		return errors.New("the run reaches no region")
	}
	for i, region := range cc.Regions {
		name := "the public ports of region " + region.ID + " are held on its edge nodes only and are closed on every other node"
		rec.Step(edgeListenersID+"."+strconv.Itoa(i+1), name, func(ev Evidence) error {
			nodes, err := region.GetList(ctx, "nodes", "")
			if err != nil {
				return err
			}
			edges := []string{}
			isEdge := map[string]bool{}
			rest := []kube.Object{}
			for _, node := range nodes {
				if node.Str("metadata", "labels", edgeLabel) == "edge" {
					isEdge[node.Name()] = true
					edges = append(edges, node.Name())
					continue
				}
				rest = append(rest, node)
			}
			sort.Strings(edges)
			ev["edgeNodes"] = edges
			if len(edges) == 0 {
				return fmt.Errorf("region %s has no node labelled %s=edge: not measured", region.ID, edgeLabel)
			}
			others, err := nodesOutsideAddresses(ctx, region.ID, rest, configMapsOf(ctx, region), ev)
			ev["otherAddresses"] = others
			if err != nil {
				return err
			}
			pods, err := region.GetList(ctx, "pods", "")
			if err != nil {
				return err
			}
			holders := edgeHolders(pods, isEdge)
			ev["holders"] = holders
			failures := []string{}
			dns := map[string]bool{}
			for _, h := range holders {
				if !h.Edge {
					failures = append(failures, fmt.Sprintf("Pod %s holds public port %d/%s on node %s, which is no edge node", h.Pod, h.Port, h.Protocol, h.Node))
				} else if h.Port == nameServersPort {
					dns[h.Node+"/"+h.Protocol] = true
				}
			}
			// The balancer forwards 53 to EVERY edge node of the region, so each
			// one must hold it over both transports.
			for _, node := range edges {
				for _, transport := range []string{"UDP", "TCP"} {
					if !dns[node+"/"+transport] {
						failures = append(failures, fmt.Sprintf("no Pod on edge node %s holds host port 53/%s (dnsdist)", node, transport))
					}
				}
			}
			probes := probeClosed(ctx, others, fqdn+".")
			ev["probes"] = probes
			for _, p := range probes {
				if p.Answered {
					failures = append(failures, fmt.Sprintf("%s answers on port %d over %s from outside: the port is open on a node that is no edge node", p.Address, p.Port, p.Transport))
				}
			}
			// Silence is "closed" only at an address a control reached.
			controls := map[string]string{}
			ev["controls"] = controls
			for i, why := range edgeControls(ctx, others) {
				controls[others[i]] = "port " + strconv.Itoa(peerPortsControlPort) + " answers"
				if why != "" {
					controls[others[i]] = why
					failures = append(failures, why)
				}
			}
			if len(others) == 0 {
				ev["note"] = "no node outside the edge pool has a known outside address: the nodes are judged by their Pods only"
			}
			if len(failures) > 0 {
				return fmt.Errorf("region %s: %v", region.ID, failures)
			}
			return nil
		})
	}
	name := "the edge address of every region answers an SOA query for the Sovereign's domain on public port 53 over UDP and TCP"
	rec.Step(edgeListenersID+"."+strconv.Itoa(len(cc.Regions)+1), name, func(ev Evidence) error {
		edges, err := registryEdges(ctx, cc.Regions[0])
		ev["edges"] = edges
		if err != nil {
			return err
		}
		if len(edges) < len(cc.Regions) {
			return fmt.Errorf("the network registry lists %d edge address(es) for %d regions: a region has no edge address", len(edges), len(cc.Regions))
		}
		queries := []nameServersQuery{}
		failures := []string{}
		for _, ip := range edges {
			target := net.JoinHostPort(ip, strconv.Itoa(nameServersPort))
			for _, transport := range []string{"udp", "tcp"} {
				got := askNameServer(ctx, transport, target, fqdn+".", dnsTypeSOA)
				got.Address = ip
				queries = append(queries, got)
				where := target + " over " + transport
				switch {
				case got.Error != "":
					failures = append(failures, fmt.Sprintf("%s: no answer within %s: %s", where, nameServersTimeout, got.Error))
				case got.Rcode != "NOERROR":
					failures = append(failures, fmt.Sprintf("%s: the answer is %s, not NOERROR: no name server of the zone answers behind the edge address", where, got.Rcode))
				case got.Answers < 1:
					failures = append(failures, fmt.Sprintf("%s: NOERROR with no answer record: the SOA of the zone is not served behind the edge address", where))
				}
			}
		}
		ev["queries"] = queries
		if len(failures) > 0 {
			return fmt.Errorf("%v", failures)
		}
		return nil
	})
	return nil
}

// edgeHolders are the holders of public ports among pods, sorted. A Pod that
// is not placed on a node or has finished holds nothing.
func edgeHolders(pods []kube.Object, isEdge map[string]bool) []edgeHolder {
	public := map[int]bool{}
	for _, p := range edgePublicPorts {
		public[p] = true
	}
	out := []edgeHolder{}
	for _, pod := range pods {
		node := pod.Str("spec", "nodeName")
		phase := pod.Str("status", "phase")
		if node == "" || phase == "Succeeded" || phase == "Failed" {
			continue
		}
		hostNetwork, _ := pod.Get("spec", "hostNetwork").(bool)
		containers := pod.Objects("spec", "initContainers")
		containers = append(containers, pod.Objects("spec", "containers")...)
		for _, c := range containers {
			for _, port := range c.Objects("ports") {
				held := port.Int("hostPort")
				if held == 0 && hostNetwork {
					held = port.Int("containerPort")
				}
				if !public[held] {
					continue
				}
				protocol := port.Str("protocol")
				if protocol == "" {
					protocol = "TCP"
				}
				out = append(out, edgeHolder{
					Pod: pod.Namespace() + "/" + pod.Name(), Node: node,
					Port: held, Protocol: protocol, Edge: isEdge[node],
				})
			}
		}
	}
	sort.Slice(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if a.Pod != b.Pod {
			return a.Pod < b.Pod
		}
		if a.Port != b.Port {
			return a.Port < b.Port
		}
		return a.Protocol < b.Protocol
	})
	return out
}

// edgeControls says for each address why the silence of its public ports proves
// nothing, or "" (closedNotJudged). The controls run at once.
func edgeControls(ctx context.Context, addresses []string) []string {
	out := make([]string, len(addresses))
	var wg sync.WaitGroup
	for i, address := range addresses {
		wg.Add(1)
		go func() {
			defer wg.Done()
			out[i] = closedNotJudged(ctx, func(ctx context.Context, target string) error {
				conn, err := edgeListenersDial(ctx, target)
				if err != nil {
					return err
				}
				_ = conn.Close()
				return nil
			}, address, peerPortsControlPort, edgePublicPorts)
		}()
	}
	wg.Wait()
	return out
}

// probeClosed probes each address from outside: a DNS query for zone on port
// 53 over UDP, and a TCP connection to each public port. The probes of all
// addresses run at once, so the run waits one bound, not one per probe. The
// result is in the order of addresses, then UDP first, then the ports.
func probeClosed(ctx context.Context, addresses []string, zone string) []edgeProbe {
	probes := []edgeProbe{}
	for _, ip := range addresses {
		probes = append(probes, edgeProbe{Address: ip, Transport: "udp", Port: nameServersPort})
		for _, port := range edgePublicPorts {
			probes = append(probes, edgeProbe{Address: ip, Transport: "tcp", Port: port})
		}
	}
	var wg sync.WaitGroup
	for i := range probes {
		wg.Add(1)
		go func(p *edgeProbe) {
			defer wg.Done()
			target := net.JoinHostPort(p.Address, strconv.Itoa(p.Port))
			if p.Transport == "udp" {
				got := askNameServer(ctx, "udp", target, zone, dnsTypeSOA)
				p.Answered, p.Error = got.Error == "", got.Error
				return
			}
			dctx, cancel := context.WithTimeout(ctx, edgeListenersTimeout)
			defer cancel()
			conn, err := edgeListenersDial(dctx, target)
			if err != nil {
				p.Error = err.Error()
				return
			}
			_ = conn.Close()
			p.Answered = true
		}(&probes[i])
	}
	wg.Wait()
	return probes
}
