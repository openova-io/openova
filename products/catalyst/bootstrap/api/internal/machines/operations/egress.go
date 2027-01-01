package operations

import (
	"fmt"
	"net"
	"net/url"
	"strconv"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// CiliumNetworkPolicyKind is the kind of the egress policy of an SSH-mode Job.
var CiliumNetworkPolicyKind = schema.GroupVersionKind{Group: "cilium.io", Version: "v2", Kind: "CiliumNetworkPolicy"}

// The labels Cilium gives every endpoint, and those of the cluster DNS.
const (
	labelPodNamespace = "k8s:io.kubernetes.pod.namespace"
	dnsNamespace      = "kube-system"
	dnsApp            = "kube-dns"
	// sshPort is the port an SSH-mode Job reaches its machine on; a test never reaches it.
	sshPort = 22
	// openBaoPlainPort and openBaoTLSPort are the ports of the secrets store OpenBao:
	// the plain listener, up until the listener stage is tls, and the TLS listener
	// (SEC-330). A test never reaches either.
	openBaoPlainPort = 8200
	openBaoTLSPort   = 8202
)

// isOpenBaoPort reports whether p is a port of the secrets store OpenBao.
func isOpenBaoPort(p int32) bool {
	return p == openBaoPlainPort || p == openBaoTLSPort
}

// Egress builds the network policy of one SSH-mode Job, named as the Job and selecting
// its Pods only. Once a policy selects a Pod, Cilium drops every egress that no policy
// selecting the Pod allows. This one allows the machine's address on port 22, OpenBao,
// the evidence store and the cluster DNS; the namespace-wide policy allow-machine-ops of
// the network-policies chart selects the Pod too, and what it allows adds to this. An
// address that is not an IP, or an endpoint that is not a URL with a host, is an error:
// the Job is not started. The policy is owned by its Job, so it goes with the Job.
func (s Settings) Egress(job, address string) (*unstructured.Unstructured, error) {
	return s.EgressOn(job, address, "22")
}

// EgressOn is Egress with the machine's port: 22 for SSH, 5986 for HTTPS remote
// management (see RemotePort).
func (s Settings) EgressOn(job, address, port string) (*unstructured.Unstructured, error) {
	cidr, err := cidrOf(address)
	if err != nil {
		return nil, err
	}
	rules := []interface{}{map[string]interface{}{"toCIDR": []interface{}{cidr}, "toPorts": ports(port)}}
	for _, endpoint := range []string{s.OpenBaoAddress, s.EvidenceEndpoint} {
		rule, err := egressTo(endpoint)
		if err != nil {
			return nil, err
		}
		rules = append(rules, rule)
	}
	return s.jobPolicy(job, append(rules, dnsRule())), nil
}

// TestEgress builds the network policy of the Job of one test run on one machine: the
// machine's address on the ports of its TestScope and on no other port, the evidence store
// and the cluster DNS. It allows neither port 22 nor OpenBao: a test opens no session on
// the machine and needs no credential. An address that is not an IP, an empty port list, a
// port outside 1 to 65535, the port 22 or a port of OpenBao (8200, 8202) is an error and
// the Job is not started.
func (s Settings) TestEgress(job, address string, allowed []int32) (*unstructured.Unstructured, error) {
	cidr, err := cidrOf(address)
	if err != nil {
		return nil, err
	}
	if len(allowed) == 0 {
		return nil, fmt.Errorf("the test of %s names no port", address)
	}
	list := make([]interface{}, 0, len(allowed))
	for _, p := range allowed {
		if p < 1 || p > 65535 {
			return nil, fmt.Errorf("the port %d is not 1 to 65535", p)
		}
		if p == sshPort {
			return nil, fmt.Errorf("the port %d is the SSH port, which a test never reaches", p)
		}
		if isOpenBaoPort(p) {
			return nil, fmt.Errorf("the port %d is a port of the secrets store OpenBao, which a test never reaches", p)
		}
		list = append(list, map[string]interface{}{"port": strconv.Itoa(int(p)), "protocol": "TCP"})
	}
	rules := []interface{}{map[string]interface{}{"toCIDR": []interface{}{cidr}, "toPorts": []interface{}{map[string]interface{}{"ports": list}}}}
	evidence, err := egressTo(s.EvidenceEndpoint)
	if err != nil {
		return nil, err
	}
	return s.jobPolicy(job, append(rules, evidence, dnsRule())), nil
}

// cidrOf is the single-address CIDR of an IP address.
func cidrOf(address string) (string, error) {
	if message := addressMessage(address); message != "" {
		return "", fmt.Errorf("the address %q is not accepted: %s", address, message)
	}
	ip := net.ParseIP(address)
	if ip.To4() == nil {
		return ip.String() + "/128", nil
	}
	return ip.String() + "/32", nil
}

// dnsRule allows the cluster DNS on port 53.
func dnsRule() map[string]interface{} {
	dns := []interface{}{map[string]interface{}{
		"ports": []interface{}{map[string]interface{}{"port": "53", "protocol": "UDP"}, map[string]interface{}{"port": "53", "protocol": "TCP"}},
		"rules": map[string]interface{}{"dns": []interface{}{map[string]interface{}{"matchPattern": "*"}}},
	}}
	return map[string]interface{}{
		"toEndpoints": []interface{}{map[string]interface{}{"matchLabels": map[string]interface{}{labelPodNamespace: dnsNamespace, "k8s-app": dnsApp}}},
		"toPorts":     dns,
	}
}

// jobPolicy is the policy named as the Job that selects the Job's Pods only.
func (s Settings) jobPolicy(job string, rules []interface{}) *unstructured.Unstructured {
	u := &unstructured.Unstructured{Object: map[string]interface{}{"spec": map[string]interface{}{
		"endpointSelector": map[string]interface{}{"matchLabels": map[string]interface{}{LabelJobName: job}},
		"egress":           rules,
	}}}
	u.SetGroupVersionKind(CiliumNetworkPolicyKind)
	u.SetNamespace(s.JobNamespace)
	u.SetName(job)
	u.SetLabels(map[string]string{"app.kubernetes.io/name": "machine-runner", LabelManagedBy: ManagedBy})
	return u
}

// egressTo is the egress rule to one HTTP endpoint on its port: a Service of the cluster
// (<name>.<namespace>.svc) by the namespace of its Pods, an IP by CIDR, a name by FQDN.
func egressTo(endpoint string) (map[string]interface{}, error) {
	u, err := url.Parse(endpoint)
	if err != nil || u.Hostname() == "" || (u.Scheme != "https" && u.Scheme != "http") {
		return nil, fmt.Errorf("the endpoint %q is not an http or https URL with a host", endpoint)
	}
	port := u.Port()
	if port == "" {
		port = map[string]string{"https": "443", "http": "80"}[u.Scheme]
	}
	host := u.Hostname()
	service := strings.TrimSuffix(strings.TrimSuffix(host, ".cluster.local"), ".svc")
	switch parts := strings.Split(service, "."); {
	case service != host && len(parts) == 2 && parts[0] != "" && parts[1] != "":
		return map[string]interface{}{
			"toEndpoints": []interface{}{map[string]interface{}{"matchLabels": map[string]interface{}{labelPodNamespace: parts[1]}}},
			"toPorts":     ports(port),
		}, nil
	case net.ParseIP(host) != nil:
		bits := "/32"
		if net.ParseIP(host).To4() == nil {
			bits = "/128"
		}
		return map[string]interface{}{"toCIDR": []interface{}{host + bits}, "toPorts": ports(port)}, nil
	}
	return map[string]interface{}{"toFQDNs": []interface{}{map[string]interface{}{"matchName": host}}, "toPorts": ports(port)}, nil
}

func ports(port string) []interface{} {
	return []interface{}{map[string]interface{}{"ports": []interface{}{map[string]interface{}{"port": port, "protocol": "TCP"}}}}
}
