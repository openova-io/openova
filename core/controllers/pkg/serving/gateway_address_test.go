package serving

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
)

func lbStatus(ingress ...interface{}) map[string]interface{} {
	return map[string]interface{}{"loadBalancer": map[string]interface{}{"ingress": ingress}}
}

func TestGatewayInsideAddresses(t *testing.T) {
	ip := func(a string) interface{} { return map[string]interface{}{"ip": a} }
	cases := []struct {
		name   string
		status map[string]interface{}
		want   []string
	}{
		{"every edge node in the order of the status", lbStatus(ip("192.0.2.11"), ip("192.0.2.12")), []string{"192.0.2.11", "192.0.2.12"}},
		{"a cloud balancer known by its host name", lbStatus(map[string]interface{}{"hostname": "lb.example"}), []string{"lb.example"}},
		{"an empty entry is passed over", lbStatus(map[string]interface{}{}, ip("2001:db8::1")), []string{"2001:db8::1"}},
		{"no address yet is an error, not the ClusterIP", lbStatus(), nil},
		{"no status is an error, not the ClusterIP", nil, nil},
	}
	for _, c := range cases {
		svc := gatewayService("kube-system", "cilium-gateway-cilium-gateway", map[string]interface{}{"port": int64(443)})
		svc.Object["status"] = c.status
		if c.status == nil {
			delete(svc.Object, "status")
		}
		got, err := GatewayInsideAddresses(svc)
		if !reflect.DeepEqual(got, c.want) || (err == nil) != (c.want != nil) {
			t.Errorf("%s: got %v, %v, want %v", c.name, got, err, c.want)
		}
		for _, a := range got {
			if a == "10.43.0.7" || strings.HasSuffix(a, ".svc.cluster.local") {
				t.Errorf("%s: returned the ClusterIP or its name: %q", c.name, a)
			}
		}
	}
}

func TestProbeRoute_WithoutAnAddressIsGatewayUnreachable(t *testing.T) {
	svc := gatewayService("kube-system", "cilium-gateway-cilium-gateway", map[string]interface{}{"port": int64(443)})
	delete(svc.Object, "status")
	fp := &fakeProber{code: 200}
	v := ProbeRoute(context.Background(), newDyn(svc), fp, route("acme", "wp", nil, []interface{}{"wp.acme.example"}, mainGateway), "/")
	if v.Status != "Unknown" || v.Reason != ReasonGatewayUnreachable || !strings.Contains(v.Message, "from inside: gateway Service kube-system/cilium-gateway-cilium-gateway has no load balancer address") {
		t.Fatalf("verdict = %+v, want Unknown naming the Service without an address", v)
	}
	if len(fp.calls) != 0 {
		t.Fatalf("probed %+v without an address", fp.calls)
	}
}

// byAddr answers each address on its own.
type byAddr struct {
	answers map[string]error
	calls   []string
}

func (b *byAddr) Probe(_ context.Context, p Probe) (int, error) {
	b.calls = append(b.calls, p.Addr)
	if err := b.answers[p.Addr]; err != nil {
		return 0, err
	}
	return http.StatusOK, nil
}

func TestProbeRoute_AsksTheNextAddressOnlyWhenOneIsNotReached(t *testing.T) {
	down := &UnreachableError{Addr: "192.0.2.11:443", Err: errors.New("i/o timeout")}
	cases := []struct {
		name   string
		first  error
		status string
		calls  int
	}{
		{"one edge node down", down, "True", 2},
		{"the first one answers", nil, "True", 1},
		{"a failure on the standing connection is the gateway's answer", errors.New("connection reset by peer"), "False", 1},
	}
	for _, c := range cases {
		svc := gatewayService("kube-system", "cilium-gateway-cilium-gateway", map[string]interface{}{"port": int64(443)})
		svc.Object["status"] = lbStatus(map[string]interface{}{"ip": "192.0.2.11"}, map[string]interface{}{"ip": "192.0.2.12"})
		b := &byAddr{answers: map[string]error{"192.0.2.11:443": c.first}}
		v := ProbeRoute(context.Background(), newDyn(svc), b, route("acme", "wp", nil, []interface{}{"wp.acme.example"}, mainGateway), "/")
		if v.Status != c.status || len(b.calls) != c.calls {
			t.Errorf("%s: verdict = %+v after %v, want %s after %d", c.name, v, b.calls, c.status, c.calls)
		}
	}
}

// The production prober over real loopback sockets: it tells "no connection"
// from "connected and failed".
func TestHTTPProber_TellsUnreachableFromNotServing(t *testing.T) {
	ok := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusFound) }))
	defer ok.Close()
	if code, err := (HTTPProber{}).Probe(context.Background(), Probe{Addr: ok.Listener.Addr().String(), Host: "wp.acme.example"}); err != nil || code != http.StatusFound {
		t.Fatalf("a serving gateway: %d, %v, want 302", code, err)
	}

	hangUp := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) }))
	defer hangUp.Close()
	var unreachable *UnreachableError
	if _, err := (HTTPProber{}).Probe(context.Background(), Probe{Addr: hangUp.Listener.Addr().String(), Host: "wp.acme.example"}); err == nil || errors.As(err, &unreachable) {
		t.Fatalf("a connection that is closed without an answer: %v, want an error that is not an UnreachableError", err)
	}

	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	closed := l.Addr().String()
	_ = l.Close()
	if _, err := (HTTPProber{}).Probe(context.Background(), Probe{Addr: closed, Host: "wp.acme.example"}); !errors.As(err, &unreachable) || unreachable.Addr != closed {
		t.Fatalf("nothing listens: %v, want an UnreachableError for %s", err, closed)
	}
}
