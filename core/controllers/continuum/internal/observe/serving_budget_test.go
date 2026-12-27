package observe

import (
	"context"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"

	"github.com/openova-io/openova/core/controllers/pkg/serving"
)

// viaListener sends every probe, whatever gateway address it names, to one
// loopback listener through the production prober.
type viaListener struct{ addr string }

func (v viaListener) Probe(ctx context.Context, p serving.Probe) (int, error) {
	p.Addr = v.addr
	return (serving.HTTPProber{}).Probe(ctx, p)
}

// silentGateway takes every connection and never answers on it.
func silentGateway(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	held := make(chan []net.Conn, 1)
	go func() {
		var conns []net.Conn
		for {
			c, err := l.Accept()
			if err != nil {
				held <- conns
				return
			}
			conns = append(conns, c)
		}
	}()
	t.Cleanup(func() {
		_ = l.Close()
		for _, c := range <-held {
			_ = c.Close()
		}
	})
	return l.Addr().String()
}

// secondRoute is one more HTTPRoute of the member servingObserver holds.
func secondRoute(name string) runtime.Object {
	return &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "gateway.networking.k8s.io/v1", "kind": "HTTPRoute",
		"metadata": map[string]interface{}{"name": name, "namespace": "acme",
			"labels": map[string]interface{}{"helm.toolkit.fluxcd.io/name": "wp-mgmt-b"}},
		"spec": map[string]interface{}{"hostnames": []interface{}{name + ".acme.example"},
			"parentRefs": []interface{}{map[string]interface{}{"name": "cilium-gateway", "namespace": "kube-system"}}},
	}}
}

// A gateway that takes the connection and never answers holds each probe until
// its limit, and a member with several routes adds the probes up. The region
// still answers with a reason inside the budget the asking side outwaits.
func TestServingHandler_AGatewayThatNeverAnswersGetsAReasonWithinTheBudget(t *testing.T) {
	t.Parallel()
	o, _ := servingObserver(200, secondRoute("wp-api"), secondRoute("wp-files"))
	o.Prober = viaListener{silentGateway(t)}
	start := time.Now()
	code, m := getServing(t, o, http.MethodGet, "namespace=acme&app=wp&helmRelease=acme/wp-mgmt-b")
	took := time.Since(start)
	if took >= serving.AskTimeout-time.Second {
		t.Errorf("the answer took %s, the asking side stops waiting at %s", took, serving.AskTimeout)
	}
	msg, _ := m["message"].(string)
	if code != http.StatusOK || m["reason"] != serving.ReasonEndpointNotServing || !strings.Contains(msg, "https://wp") {
		t.Errorf("code=%d body=%v, want 200 with %s and the address that never answered", code, m, serving.ReasonEndpointNotServing)
	}
}
