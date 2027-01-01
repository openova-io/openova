package operations

import (
	"net"
	"slices"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
)

// MessageAddressRefused ends a target whose address is an IP address and not the
// address of one machine of its own.
const MessageAddressRefused = "primary-address-not-a-machine"

// addressMessage checks the address of a machine before a Job connects to it. It
// gives "" for the address of one machine, else the message its target ends with:
// a loopback, unspecified, link-local, multicast or broadcast address names no
// machine of the owner.
func addressMessage(address string) string {
	ip := net.ParseIP(address)
	switch {
	case ip == nil:
		return MessageNotAnAddress
	case ip.IsLoopback(), ip.IsUnspecified(), ip.IsLinkLocalUnicast(), ip.IsMulticast(), ip.Equal(net.IPv4bcast):
		return MessageAddressRefused
	}
	return ""
}

// clusterHolds says which part of the cluster already has an address: a Node
// other than own, the range of the Pods of a Node, or the range of the
// Services. A machine that joins has an address outside all of them. "" means
// none has it.
func clusterHolds(address, own string, nodes []corev1.Node, services []networkingv1.ServiceCIDR) string {
	ip := net.ParseIP(address)
	in := func(ranges []string) bool {
		return slices.ContainsFunc(ranges, func(r string) bool {
			_, n, err := net.ParseCIDR(r)
			return err == nil && n.Contains(ip)
		})
	}
	for _, n := range nodes {
		for _, a := range n.Status.Addresses {
			if n.Name != own && ip.Equal(net.ParseIP(a.Address)) {
				return "the node " + n.Name
			}
		}
		if in(append([]string{n.Spec.PodCIDR}, n.Spec.PodCIDRs...)) {
			return "the Pods of the node " + n.Name
		}
	}
	for _, s := range services {
		if in(s.Spec.CIDRs) {
			return "the Services of the cluster"
		}
	}
	return ""
}
