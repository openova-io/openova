package operations

import (
	"fmt"
	"net"
	"net/url"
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
)

// Egress builds the network policy of one SSH-mode Job, named as the Job and selecting
// its Pods only. Once a policy selects a Pod, Cilium drops every egress that no policy
// selecting the Pod allows. This one allows the machine's address on port 22, OpenBao,
// the evidence store and the cluster DNS; the namespace-wide policy allow-machine-ops of
// the network-policies chart selects the Pod too, and what it allows adds to this. An
// address that is not an IP, or an endpoint that is not a URL with a host, is an error:
// the Job is not started. The policy is owned by its Job, so it goes with the Job.
func (s Settings) Egress(job, address string) (*unstructured.Unstructured, error) {
	ip := net.ParseIP(address)
	if ip == nil {
		return nil, fmt.Errorf("the address %q is not an IP address", address)
	}
	bits := "/32"
	if ip.To4() == nil {
		bits = "/128"
	}
	rules := []interface{}{map[string]interface{}{"toCIDR": []interface{}{ip.String() + bits}, "toPorts": ports("22")}}
	for _, endpoint := range []string{s.OpenBaoAddress, s.EvidenceEndpoint} {
		rule, err := egressTo(endpoint)
		if err != nil {
			return nil, err
		}
		rules = append(rules, rule)
	}
	dns := []interface{}{map[string]interface{}{
		"ports": []interface{}{map[string]interface{}{"port": "53", "protocol": "UDP"}, map[string]interface{}{"port": "53", "protocol": "TCP"}},
		"rules": map[string]interface{}{"dns": []interface{}{map[string]interface{}{"matchPattern": "*"}}},
	}}
	rules = append(rules, map[string]interface{}{
		"toEndpoints": []interface{}{map[string]interface{}{"matchLabels": map[string]interface{}{labelPodNamespace: dnsNamespace, "k8s-app": dnsApp}}},
		"toPorts":     dns,
	})
	u := &unstructured.Unstructured{Object: map[string]interface{}{"spec": map[string]interface{}{
		"endpointSelector": map[string]interface{}{"matchLabels": map[string]interface{}{LabelJobName: job}},
		"egress":           rules,
	}}}
	u.SetGroupVersionKind(CiliumNetworkPolicyKind)
	u.SetNamespace(s.JobNamespace)
	u.SetName(job)
	u.SetLabels(map[string]string{"app.kubernetes.io/name": "machine-runner", LabelManagedBy: ManagedBy})
	return u, nil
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
