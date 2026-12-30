package serving

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// notReachedFromInside opens the message of every verdict that says nothing
// about the application, because the check itself did not get to the gateway.
const notReachedFromInside = "the check could not reach the gateway from inside: "

const (
	// probeBudget bounds one route's probe over all of the gateway's addresses.
	// It fits into AnswerBudget, the limit of a whole answer to another region.
	probeBudget = 5 * time.Second
	// dialBudget bounds the connection to one address, so that one edge node
	// that is down leaves time for the next one.
	dialBudget = 1500 * time.Millisecond
)

// UnreachableError is a probe that got no connection to the gateway. It is a
// finding about the way to the gateway, never about the application behind it.
type UnreachableError struct {
	Addr string
	Err  error
}

func (e *UnreachableError) Error() string { return fmt.Sprintf("%s: %v", e.Addr, e.Err) }

// Unwrap returns the reason of the connection's failure.
func (e *UnreachableError) Unwrap() error { return e.Err }

// GatewayInsideAddresses is the one place that says at which addresses a Pod
// reaches a gateway from inside the cluster: the load balancer addresses in the
// status of the gateway's Service, in the order the status lists them.
//
//   - Gateway on the host network: Cilium's node IPAM writes the addresses of the
//     edge nodes there, and the proxy listens on their host ports. They answer
//     from every node; on a single-node installation it is that node's address.
//   - Gateway behind a cloud balancer: the balancer's address or host name.
//
// The ClusterIP is never returned, also when the status is still empty. With
// the gateway on the host network Cilium's operator limits the Service to the
// edge nodes (annotation service.cilium.io/node-selector), so the ClusterIP and
// the Service's DNS name, which resolves to it, time out from every other node.
func GatewayInsideAddresses(svc *unstructured.Unstructured) ([]string, error) {
	ingress, _, err := unstructured.NestedSlice(svc.Object, "status", "loadBalancer", "ingress")
	if err != nil {
		return nil, fmt.Errorf("gateway Service %s/%s: status.loadBalancer.ingress: %w", svc.GetNamespace(), svc.GetName(), err)
	}
	var out []string
	for _, entry := range ingress {
		m, _ := entry.(map[string]interface{})
		addr, _ := m["ip"].(string)
		if addr == "" {
			addr, _ = m["hostname"].(string)
		}
		if addr != "" {
			out = append(out, addr)
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("gateway Service %s/%s has no load balancer address in its status", svc.GetNamespace(), svc.GetName())
	}
	return out, nil
}

// probeGateway asks p at each address in turn until one accepts the connection;
// that one's answer or failure is the result. If none does, the error is an
// UnreachableError that names each address with its reason.
func probeGateway(ctx context.Context, prober Prober, addrs []string, port int64, p Probe) (int, error) {
	ctx, cancel := context.WithTimeout(ctx, probeBudget)
	defer cancel()
	var failed []string
	for _, a := range addrs {
		p.Addr = net.JoinHostPort(a, strconv.FormatInt(port, 10))
		code, err := prober.Probe(ctx, p)
		var unreachable *UnreachableError
		if !errors.As(err, &unreachable) {
			return code, err
		}
		failed = append(failed, unreachable.Error())
		if ctx.Err() != nil {
			break
		}
	}
	return 0, &UnreachableError{Addr: "no address answered", Err: errors.New(strings.Join(failed, "; "))}
}
