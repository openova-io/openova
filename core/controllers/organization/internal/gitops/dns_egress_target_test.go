package gitops

import (
	"fmt"
	"sort"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

// dnsServers are the name-service pods an Organization's pods ask: the
// cluster's CoreDNS, and the CoreDNS of the Organization's own vCluster under
// the label the syncer gives its pod.
var dnsServers = map[string]bool{
	"kube-system/kube-dns":          true,
	"kube-system/vcluster-kube-dns": true,
}

type dnsPorts []struct {
	Port    any `json:"port"`
	EndPort int `json:"endPort"`
}

type dnsEgressPolicy struct {
	Kind     string `json:"kind"`
	Metadata struct {
		Name string `json:"name"`
	} `json:"metadata"`
	Spec struct {
		Egress []map[string]any `json:"egress"`
	} `json:"spec"`
}

// opensDNSPort says whether the ports of one egress rule include port 53, and
// whether the rule states ports at all. A rule without ports opens every port;
// a named port is taken as 53, for its number is the pod's to choose.
func opensDNSPort(ports dnsPorts) (opens, stated bool) {
	if len(ports) == 0 {
		return true, false
	}
	for _, p := range ports {
		number := 0
		if _, err := fmt.Sscanf(fmt.Sprint(p.Port), "%d", &number); err != nil {
			return true, true
		}
		if number == 0 || number == 53 || (number < 53 && p.EndPort >= 53) {
			return true, true
		}
	}
	return false, true
}

func remarshal(t *testing.T, in, out any) {
	t.Helper()
	b, err := yaml.Marshal(in)
	if err != nil {
		t.Fatal(err)
	}
	if err := yaml.Unmarshal(b, out); err != nil {
		t.Fatalf("%v\n%s", err, b)
	}
}

// dnsEgressOf returns the destinations every egress rule of a policy opens
// port 53 to, and a fault for each rule that opens it to anything but the
// name-service pods or the policy's own namespace.
func dnsEgressOf(t *testing.T, p dnsEgressPolicy) (targets, faults []string) {
	t.Helper()
	for i, rule := range p.Spec.Egress {
		fault := func(format string, a ...any) {
			faults = append(faults, fmt.Sprintf("%s/%s egress rule %d: ", p.Kind, p.Metadata.Name, i)+fmt.Sprintf(format, a...))
		}
		// Bring both kinds to one shape: a list of ports, a list of peers.
		portsKey, peersKey := "ports", "to"
		if p.Kind != "NetworkPolicy" {
			portsKey, peersKey = "toPorts", "toEndpoints"
		}
		var ports dnsPorts
		if p.Kind == "NetworkPolicy" {
			remarshal(t, rule[portsKey], &ports)
		} else {
			var groups []struct {
				Ports dnsPorts `json:"ports"`
			}
			remarshal(t, rule[portsKey], &groups)
			for _, g := range groups {
				if len(g.Ports) == 0 {
					ports = nil
					break
				}
				ports = append(ports, g.Ports...)
			}
		}
		opens, stated := opensDNSPort(ports)
		if !opens {
			continue
		}
		for key := range rule {
			if key != portsKey && key != peersKey {
				fault("opens port 53 by %s, not to named pods", key)
			}
		}
		peers, _ := rule[peersKey].([]any)
		if len(peers) == 0 {
			fault("opens port 53 and names no destination pods")
		}
		for _, raw := range peers {
			target := dnsPeer(t, p.Kind, raw)
			targets = append(targets, target)
			if dnsServers[target] || (target == "own namespace" && !stated) {
				continue
			}
			fault("opens port 53 to %s", target)
		}
	}
	return targets, faults
}

// dnsPeer names one destination: "<namespace>/<k8s-app>", "own namespace", or
// the raw peer when it is neither.
func dnsPeer(t *testing.T, kind string, raw any) string {
	t.Helper()
	other := fmt.Sprintf("%v", raw)
	peer, ok := raw.(map[string]any)
	if !ok {
		return other
	}
	if kind != "NetworkPolicy" {
		if len(peer) == 0 && kind == "CiliumNetworkPolicy" {
			return "own namespace"
		}
		var s fenceSelector
		remarshal(t, peer, &s)
		ns, app := s.MatchLabels["k8s:io.kubernetes.pod.namespace"], s.MatchLabels["k8s-app"]
		if ns == "" || app == "" {
			return other
		}
		return ns + "/" + app
	}
	if peer["ipBlock"] != nil {
		return other
	}
	pods, hasPods := peer["podSelector"]
	namespaces, hasNamespaces := peer["namespaceSelector"]
	if hasPods && !hasNamespaces {
		return "own namespace"
	}
	var ps, ns fenceSelector
	remarshal(t, pods, &ps)
	remarshal(t, namespaces, &ns)
	name, app := ns.MatchLabels["kubernetes.io/metadata.name"], ps.MatchLabels["k8s-app"]
	if name == "" || app == "" {
		return other
	}
	return name + "/" + app
}

// TestRender_EveryPolicyOpensDNSToNamedPodsOnly reads every file the
// controller renders for an Organization (the vCluster tree, the host tree and
// the copies of both for the other regions) and every network policy in it. No
// egress rule may open port 53, alone, in a range or by stating no port, to
// anything but the name-service pods or the policy's own namespace. The name
// service must stay reachable: the host policy keeps both its paths.
func TestRender_EveryPolicyOpensDNSToNamedPodsOnly(t *testing.T) {
	t.Parallel()
	want := map[string]string{
		"vcluster/host-apps/agent-pod-fence.yaml/agent-pod-fence":                           "kube-system/kube-dns",
		RegionBaselineHostAppsDir + "/agent-pod-fence.yaml/agent-pod-fence":                 "kube-system/kube-dns",
		"vcluster/apps/networkpolicy.yaml/allow-same-org":                                   "kube-system/kube-dns, kube-system/vcluster-kube-dns, own namespace",
		"vcluster/host-apps/ciliumnetworkpolicy.yaml/allow-gateway-and-apiserver":           "kube-system/kube-dns, own namespace",
		RegionBaselineAppsDir + "/networkpolicy.yaml/allow-same-org":                        "kube-system/kube-dns, kube-system/vcluster-kube-dns, own namespace",
		RegionBaselineHostAppsDir + "/ciliumnetworkpolicy.yaml/allow-gateway-and-apiserver": "kube-system/kube-dns, own namespace",
	}
	for _, plan := range []string{"s", "m", "l"} {
		got := map[string]string{}
		for path, body := range fenceRender(t, plan, []string{"shared"}) {
			for _, doc := range strings.Split(string(body), "\n---\n") {
				if !strings.Contains(doc, "NetworkPolicy") {
					continue
				}
				var p dnsEgressPolicy
				if err := yaml.Unmarshal([]byte(doc), &p); err != nil {
					t.Fatalf("%s: %v", path, err)
				}
				if !strings.HasSuffix(p.Kind, "NetworkPolicy") {
					continue
				}
				targets, faults := dnsEgressOf(t, p)
				for _, f := range faults {
					t.Errorf("plan %s, %s: %s", plan, path, f)
				}
				if len(targets) > 0 {
					sort.Strings(targets)
					got[path+"/"+p.Metadata.Name] = strings.Join(targets, ", ")
				}
			}
		}
		for key, targets := range want {
			if got[key] != targets {
				t.Errorf("plan %s: %s opens port 53 to %q, want %q", plan, key, got[key], targets)
			}
		}
		for key, targets := range got {
			t.Logf("plan %s: %s opens port 53 to: %s", plan, key, targets)
			if _, known := want[key]; !known {
				t.Errorf("plan %s: %s opens port 53 to %q and is not in this test's list", plan, key, targets)
			}
		}
	}
}

// TestDNSEgressOf_RefusesAnUnnamedDestination proves the reader above on rules
// it must refuse and on rules it must accept.
func TestDNSEgressOf_RefusesAnUnnamedDestination(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, kind, egress string
		faults             int
	}{
		{"no destination", "NetworkPolicy", `[{ports: [{protocol: UDP, port: 53}, {protocol: TCP, port: 53}]}]`, 1},
		{"empty rule", "NetworkPolicy", `[{}]`, 1},
		{"address block", "NetworkPolicy", `[{to: [{ipBlock: {cidr: 0.0.0.0/0}}], ports: [{port: 53}]}]`, 1},
		{"every namespace", "NetworkPolicy", `[{to: [{namespaceSelector: {}}], ports: [{port: 53}]}]`, 1},
		{"every pod of kube-system", "NetworkPolicy", `[{to: [{namespaceSelector: {matchLabels: {kubernetes.io/metadata.name: kube-system}}}], ports: [{port: 53}]}]`, 1},
		{"port range", "NetworkPolicy", `[{ports: [{port: 1, endPort: 100}]}]`, 1},
		{"named port", "NetworkPolicy", `[{ports: [{port: dns}]}]`, 1},
		{"other port", "NetworkPolicy", `[{ports: [{port: 443}]}]`, 0},
		{"name-service pods", "NetworkPolicy", `[{to: [{namespaceSelector: {matchLabels: {kubernetes.io/metadata.name: kube-system}}, podSelector: {matchLabels: {k8s-app: kube-dns}}}], ports: [{port: 53}]}]`, 0},
		{"cilium, no destination", "CiliumNetworkPolicy", `[{toPorts: [{ports: [{port: "53", protocol: UDP}]}]}]`, 1},
		{"cilium, world", "CiliumNetworkPolicy", `[{toEntities: [world], toPorts: [{ports: [{port: "53"}]}]}]`, 2},
		{"cilium, world on every port", "CiliumNetworkPolicy", `[{toEntities: [world]}]`, 2},
		{"cilium, address block", "CiliumNetworkPolicy", `[{toCIDR: [0.0.0.0/0], toPorts: [{ports: [{port: "53"}]}]}]`, 2},
		{"cilium, own namespace", "CiliumNetworkPolicy", `[{toEndpoints: [{}]}]`, 0},
		{"cilium, cluster-wide empty selector", "CiliumClusterwideNetworkPolicy", `[{toEndpoints: [{}]}]`, 1},
		{"cilium, name-service pods", "CiliumNetworkPolicy", `[{toEndpoints: [{matchLabels: {k8s:io.kubernetes.pod.namespace: kube-system, k8s-app: kube-dns}}], toPorts: [{ports: [{port: "53"}]}]}]`, 0},
	} {
		p := dnsEgressPolicy{Kind: tc.kind}
		if err := yaml.Unmarshal([]byte(tc.egress), &p.Spec.Egress); err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if _, faults := dnsEgressOf(t, p); len(faults) != tc.faults {
			t.Errorf("%s: %d faults, want %d: %v", tc.name, len(faults), tc.faults, faults)
		}
	}
}
