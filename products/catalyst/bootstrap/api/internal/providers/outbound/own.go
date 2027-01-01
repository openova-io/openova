// own.go: the networks of this installation, read from its own cluster.

package outbound

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"sync"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/jobauth"
)

const (
	// keepFor is how long one reading of the cluster is used.
	keepFor = time.Minute
	// readTimeout bounds one reading.
	readTimeout = 10 * time.Second
	// envServiceHost is set in every Pod: the address of the API's Service.
	envServiceHost = "KUBERNETES_SERVICE_HOST"
)

// installation reads the networks this process belongs to.
type installation struct {
	client     func() (kubernetes.Interface, error)
	interfaces func() ([]net.Addr, error)

	mu    sync.Mutex
	kept  []netip.Prefix
	until time.Time
}

var own = &installation{client: jobauth.InCluster, interfaces: net.InterfaceAddrs}

// networks are the addresses of this process and, in a cluster, the ranges of
// its Pods and Services and the addresses of its nodes. What can not be read
// is an error and never an empty answer.
func (i *installation) networks(ctx context.Context) ([]netip.Prefix, error) {
	i.mu.Lock()
	defer i.mu.Unlock()
	if time.Now().Before(i.until) {
		return i.kept, nil
	}
	addrs, err := i.interfaces()
	if err != nil {
		return nil, fmt.Errorf("the addresses of this process: %w", err)
	}
	var mine []netip.Prefix
	for _, a := range addrs {
		if n, ok := a.(*net.IPNet); ok {
			if ip, ok := netip.AddrFromSlice(n.IP); ok {
				mine = append(mine, one(ip))
			}
		}
	}
	nets := mine
	if host := os.Getenv(envServiceHost); host != "" {
		ctx, cancel := context.WithTimeout(ctx, readTimeout)
		defer cancel()
		client, err := i.client()
		if err != nil {
			return nil, fmt.Errorf("the client of the cluster: %w", err)
		}
		nodes, err := nodeNetworks(ctx, client)
		if err != nil {
			return nil, err
		}
		// The ranges the nodes state are the ones in use only when this Pod
		// is in one of them: a network that gives Pods other addresses than
		// their node states is not known here.
		if !anyIn(mine, nodes) {
			return nil, errors.New("this Pod's address is in no range that a node states")
		}
		services, err := serviceNetworks(ctx, client, host)
		if err != nil {
			return nil, err
		}
		nets = append(append(nets, nodes...), services...)
	}
	i.kept, i.until = nets, time.Now().Add(keepFor)
	return nets, nil
}

// one is the network of the address a alone.
func one(a netip.Addr) netip.Prefix {
	a = a.Unmap().WithZone("")
	return netip.PrefixFrom(a, a.BitLen())
}

func anyIn(mine, nets []netip.Prefix) bool {
	for _, m := range mine {
		if m.Addr().IsGlobalUnicast() && in(m.Addr(), nets) {
			return true
		}
	}
	return false
}

// nodeNetworks are the addresses of the nodes and their ranges of Pods.
func nodeNetworks(ctx context.Context, client kubernetes.Interface) ([]netip.Prefix, error) {
	list, err := client.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("the nodes: %w", err)
	}
	if len(list.Items) == 0 {
		return nil, errors.New("the cluster names no node")
	}
	var out []netip.Prefix
	for _, n := range list.Items {
		for _, a := range n.Status.Addresses {
			if ip, err := netip.ParseAddr(a.Address); err == nil { // else a host name
				out = append(out, one(ip))
			}
		}
		ranges := n.Spec.PodCIDRs
		if len(ranges) == 0 && n.Spec.PodCIDR != "" {
			ranges = []string{n.Spec.PodCIDR}
		}
		if len(ranges) == 0 {
			return nil, fmt.Errorf("the node %s states no range of Pods", n.Name)
		}
		for _, r := range ranges {
			p, err := netip.ParsePrefix(r)
			if err != nil {
				return nil, fmt.Errorf("the range of Pods of the node %s: %w", n.Name, err)
			}
			out = append(out, p.Masked())
		}
	}
	return out, nil
}

// serviceNetworks are the ranges of the cluster's Services. An API that does
// not serve them, or not to this account, still tells every Service: then it is
// each address in use and the /16 around the API's own.
func serviceNetworks(ctx context.Context, client kubernetes.Interface, apiHost string) ([]netip.Prefix, error) {
	var out []netip.Prefix
	ranges, err := client.NetworkingV1().ServiceCIDRs().List(ctx, metav1.ListOptions{})
	switch {
	case err == nil:
		for _, r := range ranges.Items {
			for _, c := range r.Spec.CIDRs {
				p, err := netip.ParsePrefix(c)
				if err != nil {
					return nil, fmt.Errorf("the range of Services %s: %w", r.Name, err)
				}
				out = append(out, p.Masked())
			}
		}
		if len(out) > 0 {
			return out, nil
		}
	case !apierrors.IsNotFound(err) && !apierrors.IsForbidden(err):
		return nil, fmt.Errorf("the ranges of the Services: %w", err)
	}
	host, err := netip.ParseAddr(apiHost)
	if err != nil {
		return nil, fmt.Errorf("the address of the API's Service: %w", err)
	}
	around := one(host)
	if host = host.Unmap(); host.Is4() {
		around = netip.PrefixFrom(host, 16).Masked()
	}
	out = append(out, around)
	services, err := client.CoreV1().Services(metav1.NamespaceAll).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("the Services: %w", err)
	}
	for _, s := range services.Items {
		for _, a := range append([]string{s.Spec.ClusterIP}, s.Spec.ClusterIPs...) {
			if ip, err := netip.ParseAddr(a); err == nil { // else "" or "None"
				out = append(out, one(ip))
			}
		}
	}
	return out, nil
}
