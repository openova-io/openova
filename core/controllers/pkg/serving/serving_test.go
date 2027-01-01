package serving

import (
	"context"
	"errors"
	"strings"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynfake "k8s.io/client-go/dynamic/fake"
)

// fakeProber answers every probe with one status code or one error and
// records the targets it was asked for. No socket is opened.
type fakeProber struct {
	code  int
	err   error
	calls []Probe
}

func (f *fakeProber) Probe(_ context.Context, p Probe) (int, error) {
	f.calls = append(f.calls, p)
	return f.code, f.err
}

func route(ns, name string, labels map[string]interface{}, hosts []interface{}, parent map[string]interface{}) *unstructured.Unstructured {
	spec := map[string]interface{}{}
	if hosts != nil {
		spec["hostnames"] = hosts
	}
	if parent != nil {
		spec["parentRefs"] = []interface{}{parent}
	}
	return &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "gateway.networking.k8s.io/v1", "kind": "HTTPRoute",
		"metadata": map[string]interface{}{"name": name, "namespace": ns, "labels": labels},
		"spec":     spec,
	}}
}

func gatewayService(ns, name string, ports ...map[string]interface{}) *unstructured.Unstructured {
	ps := make([]interface{}, 0, len(ports))
	for _, p := range ports {
		ps = append(ps, p)
	}
	return &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "v1", "kind": "Service",
		"metadata": map[string]interface{}{"name": name, "namespace": ns},
		"spec":     map[string]interface{}{"clusterIP": "10.43.0.7", "ports": ps},
		"status":   lbStatus(map[string]interface{}{"ip": "192.0.2.11"}),
	}}
}

func newDyn(objs ...runtime.Object) *dynfake.FakeDynamicClient {
	return dynfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{
		HTTPRouteGVR: "HTTPRouteList", ServiceGVR: "ServiceList",
	}, objs...)
}

var mainGateway = map[string]interface{}{"name": "cilium-gateway", "namespace": "kube-system"}

func TestGatewayProbePort(t *testing.T) {
	cases := []struct {
		name    string
		ports   []map[string]interface{}
		port    int64
		tls, ok bool
	}{
		{"443 wins over 80 in any order", []map[string]interface{}{{"port": int64(80)}, {"port": int64(443)}}, 443, true, true},
		{"8443 is TLS", []map[string]interface{}{{"port": int64(8443)}}, 8443, true, true},
		{"a port named https is TLS", []map[string]interface{}{{"name": "https-alt", "port": int64(9443)}}, 9443, true, true},
		{"80 alone is plain", []map[string]interface{}{{"port": int64(80)}}, 80, false, true},
		{"8080 alone is plain", []map[string]interface{}{{"port": int64(8080)}}, 8080, false, true},
		{"the inner ports behind the firewall, TLS wins", []map[string]interface{}{{"name": "port-8081", "port": int64(8081)}, {"name": "port-8444", "port": int64(8444)}}, 8444, true, true},
		{"the inner 8081 alone is plain", []map[string]interface{}{{"name": "port-8081", "port": int64(8081)}}, 8081, false, true},
		{"the inner ports of the console's own Gateway, TLS wins", []map[string]interface{}{{"name": "port-8082", "port": int64(8082)}, {"name": "port-8445", "port": int64(8445)}}, 8445, true, true},
		{"the inner 8082 alone is plain", []map[string]interface{}{{"name": "port-8082", "port": int64(8082)}}, 8082, false, true},
		{"no usable port", []map[string]interface{}{{"port": int64(53)}}, 0, false, false},
	}
	for _, c := range cases {
		port, tls, ok := GatewayProbePort(gatewayService("kube-system", "cilium-gateway-cilium-gateway", c.ports...))
		if port != c.port || tls != c.tls || ok != c.ok {
			t.Errorf("%s: got (%d, %v, %v), want (%d, %v, %v)", c.name, port, tls, ok, c.port, c.tls, c.ok)
		}
	}
}

func TestProbeRoute_GoesThroughTheRegionGateway(t *testing.T) {
	dyn := newDyn(gatewayService("kube-system", "cilium-gateway-cilium-gateway",
		map[string]interface{}{"name": "port-80", "port": int64(80)},
		map[string]interface{}{"name": "port-443", "port": int64(443)}))
	rt := route("acme", "wp", nil, []interface{}{"wp.acme.omani.homes"}, mainGateway)
	fp := &fakeProber{code: 200}
	v := ProbeRoute(context.Background(), dyn, fp, rt, "/healthz")
	if v.Status != "True" || v.Reason != ReasonServing {
		t.Fatalf("verdict = %+v, want True/%s", v, ReasonServing)
	}
	if len(fp.calls) != 1 {
		t.Fatalf("prober called %d times, want 1", len(fp.calls))
	}
	want := Probe{Addr: "192.0.2.11:443", Host: "wp.acme.omani.homes", Path: "/healthz", TLS: true}
	if fp.calls[0] != want {
		t.Fatalf("probe target = %+v, want %+v", fp.calls[0], want)
	}
	if !strings.Contains(v.Message, "HTTP 200") || !strings.Contains(v.Message, "kube-system/cilium-gateway") {
		t.Errorf("message %q must name the status and the gateway", v.Message)
	}
}

// Behind the firewall waf-coraza the shared Gateway listens on its inner
// ports; an Application there is still probed, over TLS.
func TestProbeRoute_BehindTheFirewall(t *testing.T) {
	dyn := newDyn(gatewayService("kube-system", "cilium-gateway-cilium-gateway",
		map[string]interface{}{"name": "port-8081", "port": int64(8081)},
		map[string]interface{}{"name": "port-8444", "port": int64(8444)}))
	fp := &fakeProber{code: 200}
	v := ProbeRoute(context.Background(), dyn, fp, route("acme", "wp", nil, []interface{}{"wp.acme.omani.homes"}, mainGateway), "/healthz")
	if v.Status != "True" || v.Reason != ReasonServing {
		t.Fatalf("verdict = %+v, want True/%s", v, ReasonServing)
	}
	want := Probe{Addr: "192.0.2.11:8444", Host: "wp.acme.omani.homes", Path: "/healthz", TLS: true}
	if len(fp.calls) != 1 || fp.calls[0] != want {
		t.Fatalf("probes = %+v, want one: %+v", fp.calls, want)
	}
}

func TestProbeRoute_Verdicts(t *testing.T) {
	svc := gatewayService("kube-system", "cilium-gateway-cilium-gateway", map[string]interface{}{"port": int64(443)})
	good := route("acme", "wp", nil, []interface{}{"wp.acme.omani.homes"}, mainGateway)
	cases := []struct {
		name   string
		rt     *unstructured.Unstructured
		prober *fakeProber
		status string
		reason string
		inMsg  string
	}{
		{"5xx is not serving", good, &fakeProber{code: 503}, "False", ReasonEndpointNotServing, "HTTP 503"},
		{"a failure on the standing connection is not serving", good, &fakeProber{err: errors.New("connection reset by peer")}, "False", ReasonEndpointNotServing, "connection reset by peer"},
		{"no connection to the gateway is gateway unreachable", good, &fakeProber{err: &UnreachableError{Addr: "192.0.2.11:443", Err: errors.New("i/o timeout")}}, "Unknown", ReasonGatewayUnreachable, "the check could not reach the gateway from inside: no address answered: 192.0.2.11:443: i/o timeout"},
		{"below 500 is serving", good, &fakeProber{code: 404}, "True", ReasonServing, "HTTP 404"},
		{"no hostname is unverifiable", route("acme", "wp", nil, nil, mainGateway), &fakeProber{code: 200}, "Unknown", ReasonServingProbeUnverifiable, "no hostname"},
		{"no parent is unverifiable", route("acme", "wp", nil, []interface{}{"wp.acme.omani.homes"}, nil), &fakeProber{code: 200}, "Unknown", ReasonServingProbeUnverifiable, "no parent Gateway"},
		{"a parent without a name is unverifiable", route("acme", "wp", nil, []interface{}{"wp.acme.omani.homes"}, map[string]interface{}{"namespace": "kube-system"}), &fakeProber{code: 200}, "Unknown", ReasonServingProbeUnverifiable, "names no Gateway"},
		{"a missing gateway Service is unverifiable", route("acme", "wp", nil, []interface{}{"wp.acme.omani.homes"}, map[string]interface{}{"name": "other", "namespace": "kube-system"}), &fakeProber{code: 200}, "Unknown", ReasonServingProbeUnverifiable, "not readable"},
	}
	for _, c := range cases {
		v := ProbeRoute(context.Background(), newDyn(svc.DeepCopy()), c.prober, c.rt, "/")
		if v.Status != c.status || v.Reason != c.reason || !strings.Contains(v.Message, c.inMsg) {
			t.Errorf("%s: verdict = %+v, want %s/%s with %q", c.name, v, c.status, c.reason, c.inMsg)
		}
	}
}

func TestProbeRoute_ParentWithoutNamespaceUsesTheRouteNamespace(t *testing.T) {
	dyn := newDyn(gatewayService("acme", "cilium-gateway-own", map[string]interface{}{"port": int64(80)}))
	fp := &fakeProber{code: 200}
	v := ProbeRoute(context.Background(), dyn, fp, route("acme", "wp", nil, []interface{}{"wp.acme.omani.homes"}, map[string]interface{}{"name": "own"}), "/")
	if v.Status != "True" || len(fp.calls) != 1 || fp.calls[0].Addr != "192.0.2.11:80" || fp.calls[0].TLS {
		t.Fatalf("verdict = %+v calls = %+v, want a plain probe of acme/cilium-gateway-own:80", v, fp.calls)
	}
}

func TestProbeRoutes_FindsEachRouteOnceByEitherLabel(t *testing.T) {
	both := route("acme", "wp", map[string]interface{}{InstanceLabel: "wp", "helm.toolkit.fluxcd.io/name": "wp"}, []interface{}{"wp.acme.omani.homes"}, mainGateway)
	fluxOnly := route("acme", "wp-admin", map[string]interface{}{"helm.toolkit.fluxcd.io/name": "wp"}, []interface{}{"admin.acme.omani.homes"}, mainGateway)
	other := route("acme", "blog", map[string]interface{}{InstanceLabel: "blog"}, []interface{}{"blog.acme.omani.homes"}, mainGateway)
	dyn := newDyn(both, fluxOnly, other, gatewayService("kube-system", "cilium-gateway-cilium-gateway", map[string]interface{}{"port": int64(443)}))
	fp := &fakeProber{code: 200}
	vs := ProbeRoutes(context.Background(), dyn, fp, "acme", "wp", "/")
	if len(vs) != 2 || len(fp.calls) != 2 {
		t.Fatalf("verdicts = %+v calls = %+v, want one per route of release wp (2)", vs, fp.calls)
	}
	for _, c := range fp.calls {
		if c.Host == "blog.acme.omani.homes" {
			t.Fatalf("probed a route of another release: %+v", c)
		}
	}
	if got := ProbeRoutes(context.Background(), dyn, fp, "acme", "absent", "/"); len(got) != 0 {
		t.Fatalf("a release without routes must give no verdicts, got %+v", got)
	}
}

func TestKindAbsent(t *testing.T) {
	if !kindAbsent(apierrors.NewNotFound(schema.GroupResource{Group: "gateway.networking.k8s.io", Resource: "httproutes"}, "")) {
		t.Error("NotFound must read as an absent kind")
	}
	if kindAbsent(errors.New("connection refused")) || kindAbsent(nil) {
		t.Error("a transport error or no error is not an absent kind")
	}
}

func TestWorst(t *testing.T) {
	tru := func(m string) Verdict { return Verdict{Status: "True", Reason: ReasonServing, Message: m} }
	unk := Verdict{Status: "Unknown", Reason: ReasonServingProbeUnverifiable, Message: "u"}
	fls := Verdict{Status: "False", Reason: ReasonEndpointNotServing, Message: "f"}
	if v := Worst(nil); v.Status != "Unknown" || v.Reason != ReasonNoFunctionalProbe {
		t.Errorf("no verdicts = %+v, want Unknown/%s", v, ReasonNoFunctionalProbe)
	}
	if v := Worst([]Verdict{tru("a"), unk, fls}); v != fls {
		t.Errorf("False must win, got %+v", v)
	}
	if v := Worst([]Verdict{tru("a"), unk}); v != unk {
		t.Errorf("Unknown must beat True, got %+v", v)
	}
	gone := Verdict{Status: "Unknown", Reason: ReasonGatewayUnreachable, Message: "g"}
	if v := Worst([]Verdict{unk, tru("a"), gone, unk}); v != gone {
		t.Errorf("an unreachable gateway must not hide behind another Unknown, got %+v", v)
	}
	if v := Worst([]Verdict{gone, fls}); v != fls {
		t.Errorf("False must beat an unreachable gateway, got %+v", v)
	}
	if v := Worst([]Verdict{tru("b"), tru("a")}); v.Status != "True" || v.Message != "a; b" {
		t.Errorf("all True = %+v, want True with the messages sorted", v)
	}
}

// TestSyncStandbys_Claims — only a writer that requires synchronous
// replication makes a claim; with no lookup a standby outside this region is
// Unknown, never assumed present.
func TestSyncStandbys_Claims(t *testing.T) {
	cluster := func(name string, spec map[string]interface{}) *unstructured.Unstructured {
		return &unstructured.Unstructured{Object: map[string]interface{}{
			"apiVersion": "postgresql.cnpg.io/v1", "kind": "Cluster",
			"metadata": map[string]interface{}{"name": name, "namespace": "acme",
				"labels": map[string]interface{}{InstanceLabel: "wp"}},
			"spec": spec,
		}}
	}
	sync := map[string]interface{}{"synchronous": map[string]interface{}{"number": int64(1), "standbyNamesPre": []interface{}{"wp-db-a"}}}
	dyn := dynfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{
		CNPGClusterGVR: "ClusterList",
	}, cluster("async", map[string]interface{}{}),
		cluster("replica", map[string]interface{}{"replica": map[string]interface{}{"enabled": true}, "postgresql": sync}),
		cluster("writer", map[string]interface{}{"postgresql": sync}))
	vs := SyncStandbys(context.Background(), dyn, "acme", "wp", nil)
	if len(vs) != 1 || vs[0].Status != "Unknown" || vs[0].Reason != ReasonSynchronousStandbyUnobserved ||
		!strings.Contains(vs[0].Message, "primary acme/writer requires 1") {
		t.Fatalf("verdicts = %+v, want one Unknown/%s for acme/writer", vs, ReasonSynchronousStandbyUnobserved)
	}
	if vs := SyncStandbys(context.Background(), dyn, "acme", "other", nil); len(vs) != 0 {
		t.Fatalf("a release with no Cluster: verdicts = %+v, want none", vs)
	}
}
