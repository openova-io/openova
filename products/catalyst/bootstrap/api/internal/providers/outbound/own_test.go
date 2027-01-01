package outbound

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"testing"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"
)

func node(name, address string, pods ...string) *corev1.Node {
	return &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: corev1.NodeSpec{PodCIDRs: pods},
		Status: corev1.NodeStatus{Addresses: []corev1.NodeAddress{{Type: corev1.NodeHostName, Address: name}, {Type: corev1.NodeInternalIP, Address: address}}}}
}

func inCluster(t *testing.T, client kubernetes.Interface) {
	t.Helper()
	t.Setenv(envServiceHost, "10.43.0.1")
	before := own
	own = &installation{
		client: func() (kubernetes.Interface, error) { return client, nil },
		interfaces: func() ([]net.Addr, error) {
			return []net.Addr{&net.IPNet{IP: net.ParseIP("127.0.0.1"), Mask: net.CIDRMask(8, 32)}, &net.IPNet{IP: net.ParseIP("10.244.0.5"), Mask: net.CIDRMask(32, 32)}}, nil
		},
	}
	t.Cleanup(func() { own = before })
}

func judge(t *testing.T, want map[string]bool) {
	t.Helper()
	for address, allowed := range want {
		err := Check(context.Background(), netip.MustParseAddr(address))
		if allowed && err != nil || !allowed && !errors.Is(err, ErrRefused) {
			t.Errorf("Check(%s) = %v, want allowed %t", address, err, allowed)
		}
	}
}

// TestTheClustersOwnNetworks: Pods, Services and nodes of this cluster are
// refused in both families; a private address beside them is not.
func TestTheClustersOwnNetworks(t *testing.T) {
	client := fake.NewClientset(node("a", "192.168.1.10", "10.244.0.0/24", "fd42::/64"), node("b", "192.168.1.11", "10.244.1.0/24"),
		&networkingv1.ServiceCIDR{ObjectMeta: metav1.ObjectMeta{Name: "kubernetes"}, Spec: networkingv1.ServiceCIDRSpec{CIDRs: []string{"10.43.0.0/16", "fd43::/112"}}})
	inCluster(t, client)
	judge(t, map[string]bool{
		"10.244.0.5": false, "10.244.1.9": false, "fd42::9": false, "::ffff:10.244.1.9": false, "64:ff9b::af4:109": false,
		"10.43.0.1": false, "10.43.200.1": false, "::ffff:10.43.0.1": false, "fd43::1": false,
		"192.168.1.10": false, "192.168.1.11": false, "::ffff:192.168.1.11": false,
		"192.168.1.12": true, "10.245.0.1": true, "10.44.0.1": true, "203.0.113.7": true, "fd44::1": true,
	})
	reads := 0
	for _, a := range client.Actions() {
		if a.GetResource().Resource == "nodes" {
			reads++
		}
	}
	if reads != 1 {
		t.Errorf("the nodes were read %d times within a minute", reads)
	}
}

// TestAnAPIWithoutRangesOfServices: every Service's address and the network
// around the API's own.
func TestAnAPIWithoutRangesOfServices(t *testing.T) {
	kind := schema.GroupResource{Group: "networking.k8s.io", Resource: "servicecidrs"}
	for name, answer := range map[string]error{
		"not served": apierrors.NewNotFound(kind, ""), "not allowed": apierrors.NewForbidden(kind, "", errors.New("no")), "none": nil,
	} {
		t.Run(name, func(t *testing.T) {
			client := fake.NewClientset(node("a", "192.168.1.10", "10.244.0.0/24"),
				&corev1.Service{ObjectMeta: metav1.ObjectMeta{Namespace: "x", Name: "far"}, Spec: corev1.ServiceSpec{ClusterIP: "10.99.7.7", ClusterIPs: []string{"10.99.7.7", "fd43::7"}}},
				&corev1.Service{ObjectMeta: metav1.ObjectMeta{Namespace: "x", Name: "headless"}, Spec: corev1.ServiceSpec{ClusterIP: "None"}})
			if answer != nil {
				client.PrependReactor("list", "servicecidrs", func(clienttesting.Action) (bool, runtime.Object, error) { return true, nil, answer })
			}
			inCluster(t, client)
			judge(t, map[string]bool{"10.43.0.1": false, "10.43.9.9": false, "10.99.7.7": false, "fd43::7": false, "10.99.7.8": true})
		})
	}
}

// TestWhatCanNotBeReadAllowsNothing: an address elsewhere is not allowed
// either, and the answer is no refusal of that address.
func TestWhatCanNotBeReadAllowsNothing(t *testing.T) {
	good := node("a", "192.168.1.10", "10.244.0.0/24")
	broken := func(resource string) kubernetes.Interface {
		c := fake.NewClientset(good.DeepCopy())
		c.PrependReactor("list", resource, func(clienttesting.Action) (bool, runtime.Object, error) { return true, nil, errors.New("away") })
		return c
	}
	for name, client := range map[string]kubernetes.Interface{
		"no node":                 fake.NewClientset(),
		"a node without a range":  fake.NewClientset(good.DeepCopy(), node("b", "192.168.1.11")),
		"a range that is none":    fake.NewClientset(node("a", "192.168.1.10", "x")),
		"Pods are somewhere else": fake.NewClientset(node("a", "192.168.1.10", "10.42.0.0/24")),
		"the nodes":               broken("nodes"),
		"the Services' ranges":    broken("servicecidrs"),
		"the Services":            broken("services"),
	} {
		t.Run(name, func(t *testing.T) {
			inCluster(t, client)
			if err := Check(context.Background(), netip.MustParseAddr("203.0.113.7")); err == nil || errors.Is(err, ErrRefused) {
				t.Errorf("Check = %v", err)
			}
		})
	}
}
