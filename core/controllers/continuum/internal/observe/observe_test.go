package observe

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynfake "k8s.io/client-go/dynamic/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/openova-io/openova/core/controllers/continuum/internal/transition"
	"github.com/openova-io/openova/core/controllers/pkg/serving"
)

const region = "hw-me-east-215-a-rtz-prod"

func objects() []runtime.Object {
	hr := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "helm.toolkit.fluxcd.io/v2", "kind": "HelmRelease",
		"metadata": map[string]interface{}{"name": "wp", "namespace": "acme", "generation": int64(3),
			"labels": map[string]interface{}{LabelApp: "wp", LabelRegion: region}},
		"spec": map[string]interface{}{"releaseName": "wp", "targetNamespace": "acme",
			"values": map[string]interface{}{"openova": map[string]interface{}{"topology": map[string]interface{}{"primary": "hw-me-east-215-b-rtz-prod"}}}},
		"status": map[string]interface{}{"observedGeneration": int64(3),
			"conditions": []interface{}{map[string]interface{}{"type": "Ready", "status": "True", "message": "upgrade succeeded"}}},
	}}
	db := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "postgresql.cnpg.io/v1", "kind": "Cluster",
		"metadata": map[string]interface{}{"name": "wordpress-db-a", "namespace": "acme",
			"labels": map[string]interface{}{"app.kubernetes.io/instance": "wp"}},
		"spec": map[string]interface{}{"replica": map[string]interface{}{"self": "wordpress-db-a", "primary": "wordpress-db-b", "source": "wordpress-db-b"}},
		"status": map[string]interface{}{"phase": "Cluster in healthy state", "demotionToken": "TOKEN",
			"conditions": []interface{}{map[string]interface{}{"type": "Ready", "status": "True"}}},
	}}
	app := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "apps.openova.io/v1", "kind": "Application",
		"metadata": map[string]interface{}{"name": "wp", "namespace": "acme"},
		"status": map[string]interface{}{"regions": []interface{}{map[string]interface{}{"name": region,
			"conditions": []interface{}{map[string]interface{}{"type": "Serving", "status": "False"}}}}},
	}}
	return []runtime.Object{hr, db, app}
}

func newObserver() *Observer {
	dyn := dynfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{
		HelmReleaseGVR: "HelmReleaseList", CNPGClusterGVR: "ClusterList", ApplicationGVR: "ApplicationList",
	}, objects()...)
	return &Observer{Dyn: dyn, Region: region}
}

func TestObserve_ReadsNativeStatusVerbatim(t *testing.T) {
	o := newObserver()
	got := o.Observe(context.Background(), []Target{{Namespace: "acme", App: "wp", Stateful: true}})["acme/wp"]
	if !got.Observed || !got.ReleaseReady || got.AppliedPrimary != "hw-me-east-215-b-rtz-prod" {
		t.Fatalf("HelmRelease: %+v", got)
	}
	if !got.DB.Found || got.DB.Primary || got.DB.DemotionToken != "TOKEN" || !got.DB.Ready {
		t.Fatalf("CNPG: %+v", got.DB)
	}
	if got.Serving != transition.False {
		t.Fatalf("Serving must be read from the Application, got %v", got.Serving)
	}
	missing := o.Observe(context.Background(), []Target{{Namespace: "acme", App: "nope"}})["acme/nope"]
	if missing.Observed || missing.ReleaseReady {
		t.Fatalf("absent HelmRelease must not read as Ready: %+v", missing)
	}
}

// A read that failed is not "there is none": no other region is promoted on it.
func TestObserve_ADatabaseThatCouldNotBeReadIsNotAbsent(t *testing.T) {
	refused := errors.New("the server is currently unable to handle the request")
	gone := apierrors.NewNotFound(schema.GroupResource{Resource: "any"}, "wp")
	byName := Target{Namespace: "acme", App: "wp", Stateful: true, HelmRelease: "acme/wp"}
	byLabel := Target{Namespace: "acme", App: "wp", Stateful: true}
	for _, tc := range []struct {
		resource string
		target   Target
		err      error
		unread   bool
	}{
		{"clusters", byLabel, refused, true},
		{"clusters", byLabel, gone, false},
		{"helmreleases", byLabel, refused, true},
		{"helmreleases", byName, refused, true},
		{"helmreleases", byName, gone, false},
	} {
		o := newObserver()
		o.Dyn.(*dynfake.FakeDynamicClient).PrependReactor("*", tc.resource, func(k8stesting.Action) (bool, runtime.Object, error) {
			return true, nil, tc.err
		})
		if got := o.Observe(context.Background(), []Target{tc.target})["acme/wp"].DB; got.Found || got.Unread != tc.unread {
			t.Errorf("%s of %+v: %v: %+v", tc.resource, tc.target, tc.err, got)
		}
	}
	if got := newObserver().Observe(context.Background(), []Target{byLabel})["acme/wp"].DB; !got.Found || got.Unread {
		t.Errorf("read: %+v", got)
	}
}

// TestObserve_ServingReasonReachesThePeers: the reason of an Unknown Serving
// condition decides whether a move goes on, so it is read and crosses the peer
// protocol. No Application in this region = Unknown without a reason.
func TestObserve_ServingReasonReachesThePeers(t *testing.T) {
	objs := objects()
	app := objs[len(objs)-1].(*unstructured.Unstructured)
	if err := unstructured.SetNestedSlice(app.Object, []interface{}{map[string]interface{}{"name": region,
		"conditions": []interface{}{map[string]interface{}{"type": "Serving", "status": "Unknown", "reason": serving.ReasonGatewayUnreachable}}}},
		"status", "regions"); err != nil {
		t.Fatal(err)
	}
	dyn := dynfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{
		HelmReleaseGVR: "HelmReleaseList", CNPGClusterGVR: "ClusterList", ApplicationGVR: "ApplicationList",
	}, objs...)
	srv := httptest.NewServer(Handler(&Observer{Dyn: dyn, Region: region}))
	defer srv.Close()
	p := Peers{URLFor: func(string) string { return srv.URL }}
	got, _, err := p.Fetch(context.Background(), region, []Target{{Namespace: "acme", App: "wp"}, {Namespace: "acme", App: "nope"}})
	if err != nil {
		t.Fatal(err)
	}
	if ms := got["acme/wp"]; ms.Serving != transition.Unknown || ms.ServingReason != serving.ReasonGatewayUnreachable {
		t.Fatalf("Serving = %v/%q, want Unknown/%s", ms.Serving, ms.ServingReason, serving.ReasonGatewayUnreachable)
	}
	if ms := got["acme/nope"]; ms.Serving != transition.Unknown || ms.ServingReason != "" {
		t.Fatalf("no Application: Serving = %v/%q, want Unknown without a reason", ms.Serving, ms.ServingReason)
	}
}

func TestPeers_FetchOverHTTP(t *testing.T) {
	srv := httptest.NewServer(Handler(newObserver()))
	defer srv.Close()
	p := Peers{URLFor: func(string) string { return srv.URL }}
	got, rb, err := p.Fetch(context.Background(), region, []Target{{Namespace: "acme", App: "wp", Stateful: true}})
	if err != nil {
		t.Fatal(err)
	}
	if got["acme/wp"].DB.DemotionToken != "TOKEN" || got["acme/wp"].Serving != transition.False {
		t.Fatalf("round trip lost fields: %+v", got["acme/wp"])
	}
	if rb != nil {
		t.Fatalf("an observer without a reboot reader reports none, got %+v", rb)
	}
	if _, _, err := p.Fetch(context.Background(), "some-other-region", nil); err == nil {
		t.Fatal("an answer from a different region must be rejected")
	}
}

// A platform pair: the bootstrap-kit slot HelmRelease (no application-controller
// labels, contract arriving via valuesFrom) is observed by reference, and the
// applied primary is read from the rendered Cluster's annotation.
func TestObserve_PlatformMember_ByHelmReleaseRef(t *testing.T) {
	hr := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "helm.toolkit.fluxcd.io/v2", "kind": "HelmRelease",
		"metadata": map[string]interface{}{"name": "bp-cnpg-pair", "namespace": "flux-system", "generation": int64(7)},
		"spec": map[string]interface{}{"releaseName": "cnpg-pair", "targetNamespace": "cnpg",
			"valuesFrom": []interface{}{map[string]interface{}{"kind": "ConfigMap", "name": "bp-cnpg-pair-topology"}},
			"values":     map[string]interface{}{"cnpgPair": map[string]interface{}{"enabled": true}}},
		"status": map[string]interface{}{"observedGeneration": int64(7),
			"conditions": []interface{}{map[string]interface{}{"type": "Ready", "status": "True"}}},
	}}
	db := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "postgresql.cnpg.io/v1", "kind": "Cluster",
		"metadata": map[string]interface{}{"name": "cnpg-pair-bp-cnpg-pair-primary", "namespace": "cnpg",
			"labels":      map[string]interface{}{"app.kubernetes.io/instance": "cnpg-pair"},
			"annotations": map[string]interface{}{AnnotationTopologyPrimary: "hw-me-east-215-b-rtz-prod"}},
		"spec": map[string]interface{}{"replica": map[string]interface{}{"self": "cnpg-pair-bp-cnpg-pair-primary", "primary": "cnpg-pair-bp-cnpg-pair-replica"}},
		"status": map[string]interface{}{"phase": "Cluster in healthy state", "demotionToken": "TOK",
			"conditions": []interface{}{map[string]interface{}{"type": "Ready", "status": "True"}}},
	}}
	mk := func(objs ...runtime.Object) *Observer {
		dyn := dynfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{
			HelmReleaseGVR: "HelmReleaseList", CNPGClusterGVR: "ClusterList", ApplicationGVR: "ApplicationList",
		}, objs...)
		return &Observer{Dyn: dyn, Region: region}
	}
	tg := Target{Namespace: "cnpg", App: "cnpg-pair", Stateful: true, HelmRelease: "flux-system/bp-cnpg-pair"}
	got := mk(hr, db).Observe(context.Background(), []Target{tg})["cnpg/cnpg-pair"]
	if !got.Observed || !got.ReleaseReady || got.AppliedPrimary != "hw-me-east-215-b-rtz-prod" {
		t.Fatalf("platform member: %+v", got)
	}
	if got.DB.Primary || got.DB.DemotionToken != "TOK" || got.DB.Cluster != "cnpg-pair-bp-cnpg-pair-primary" {
		t.Fatalf("CNPG: %+v", got.DB)
	}
	// Without the annotation nothing is inferred: the applied primary is unknown.
	bare := db.DeepCopy()
	unstructured.RemoveNestedField(bare.Object, "metadata", "annotations")
	if got := mk(hr, bare).Observe(context.Background(), []Target{tg})["cnpg/cnpg-pair"]; got.AppliedPrimary != "" {
		t.Fatalf("no annotation must read as not applied, got %q", got.AppliedPrimary)
	}
	// The target (with its HelmRelease) survives the peer query encoding.
	back := ParseTargets(EncodeTargets([]Target{tg, {Namespace: "acme", App: "wp"}}))
	if len(back) != 2 || back[0] != tg || back[1].HelmRelease != "" {
		t.Fatalf("encode/parse: %+v", back)
	}
}

// The state of an interrupted demotion, read from the Cluster's own status:
// the operator's reading of each instance (instancesReportedState[].isPrimary)
// and whether it is switching the Cluster to a replica.
func TestDBStatusOf_RunningPrimaryAndSwitching(t *testing.T) {
	c := func(status map[string]interface{}) *unstructured.Unstructured {
		return &unstructured.Unstructured{Object: map[string]interface{}{
			"metadata": map[string]interface{}{"name": "db-b"},
			"spec":     map[string]interface{}{"replica": map[string]interface{}{"self": "db-b", "primary": "db-a"}},
			"status":   status,
		}}
	}
	standby := DBStatusOf(c(map[string]interface{}{"instancesReportedState": map[string]interface{}{
		"db-b-1": map[string]interface{}{"isPrimary": false, "timeLineID": int64(3)}}}))
	if standby.RunningPrimary != transition.False || standby.Switching || standby.Primary {
		t.Fatalf("a standby instance: %+v", standby)
	}
	running := DBStatusOf(c(map[string]interface{}{"switchReplicaClusterStatus": map[string]interface{}{"inProgress": true},
		"instancesReportedState": map[string]interface{}{
			"db-b-1": map[string]interface{}{"isPrimary": false}, "db-b-2": map[string]interface{}{"isPrimary": true}}}))
	if running.RunningPrimary != transition.True || !running.Switching {
		t.Fatalf("a running primary being demoted: %+v", running)
	}
	if none := DBStatusOf(c(map[string]interface{}{})); none.RunningPrimary != transition.Unknown {
		t.Fatalf("no reported instance is Unknown, never False: %+v", none)
	}
}

type fixedReboot struct{ s transition.RebootStatus }

func (f fixedReboot) Read(context.Context, time.Time) transition.RebootStatus { return f.s }

func TestPeers_CarryTheRebootAgent(t *testing.T) {
	o := newObserver()
	o.Reboot = fixedReboot{transition.RebootStatus{Agent: true, Holdable: true, Holder: "w5cce4d", Draining: []string{"w5cce4d"}}}
	srv := httptest.NewServer(Handler(o))
	defer srv.Close()
	_, rb, err := Peers{URLFor: func(string) string { return srv.URL }}.Fetch(context.Background(), region, nil)
	if err != nil {
		t.Fatal(err)
	}
	if rb == nil || !rb.Agent || len(rb.Draining) != 1 || rb.Draining[0] != "w5cce4d" {
		t.Fatalf("the reboot agent did not cross: %+v", rb)
	}
}

// fakeProber answers every functional probe with one status code and records
// the targets it was asked for (no socket is opened).
type fakeProber struct {
	code  int
	calls []serving.Probe
}

func (f *fakeProber) Probe(_ context.Context, p serving.Probe) (int, error) {
	f.calls = append(f.calls, p)
	return f.code, nil
}

// servingObserver is region b after a planned move: the member's HelmRelease
// (labelled by the application-controller), its HTTPRoute and the region's
// gateway Service. The Application itself lives only in the writer region.
func servingObserver(code int, extra ...runtime.Object) (*Observer, *fakeProber) {
	hr := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "helm.toolkit.fluxcd.io/v2", "kind": "HelmRelease",
		"metadata": map[string]interface{}{"name": "wp-mgmt-b", "namespace": "acme", "generation": int64(1),
			"labels": map[string]interface{}{LabelApp: "wp", LabelRegion: "hw-me-east-215-b-rtz-prod"}},
		"spec": map[string]interface{}{"targetNamespace": "acme"},
	}}
	rt := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "gateway.networking.k8s.io/v1", "kind": "HTTPRoute",
		"metadata": map[string]interface{}{"name": "wp", "namespace": "acme",
			"labels": map[string]interface{}{"helm.toolkit.fluxcd.io/name": "wp-mgmt-b"}},
		"spec": map[string]interface{}{"hostnames": []interface{}{"wp.acme.omani.homes"},
			"parentRefs": []interface{}{map[string]interface{}{"name": "cilium-gateway", "namespace": "kube-system"}}},
	}}
	svc := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "v1", "kind": "Service",
		"metadata": map[string]interface{}{"name": "cilium-gateway-cilium-gateway", "namespace": "kube-system"},
		"status":   map[string]interface{}{"loadBalancer": map[string]interface{}{"ingress": []interface{}{map[string]interface{}{"ip": "192.0.2.11"}}}},
		"spec": map[string]interface{}{"clusterIP": "10.43.0.7", "ports": []interface{}{
			map[string]interface{}{"name": "port-80", "port": int64(80)},
			map[string]interface{}{"name": "port-443", "port": int64(443)},
		}},
	}}
	dyn := dynfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{
		HelmReleaseGVR: "HelmReleaseList", CNPGClusterGVR: "ClusterList", ApplicationGVR: "ApplicationList",
		serving.HTTPRouteGVR: "HTTPRouteList", serving.ServiceGVR: "ServiceList",
	}, append([]runtime.Object{hr, rt, svc}, extra...)...)
	fp := &fakeProber{code: code}
	return &Observer{Dyn: dyn, Region: "hw-me-east-215-b-rtz-prod", Prober: fp}, fp
}

func getServing(t *testing.T, o *Observer, method, query string) (int, map[string]interface{}) {
	t.Helper()
	rr := httptest.NewRecorder()
	ServingHandler(o).ServeHTTP(rr, httptest.NewRequest(method, "/v1/serving?"+query, nil))
	var m map[string]interface{}
	_ = json.Unmarshal(rr.Body.Bytes(), &m)
	return rr.Code, m
}

func TestServingHandler_ProbesThroughThisRegionsGateway(t *testing.T) {
	o, fp := servingObserver(200)
	code, m := getServing(t, o, http.MethodGet, "namespace=acme&app=wp&helmRelease=acme/wp-mgmt-b&path=/healthz")
	if code != 200 || m["region"] != "hw-me-east-215-b-rtz-prod" || m["status"] != "True" || m["reason"] != serving.ReasonServing {
		t.Fatalf("code=%d body=%v, want 200 with region b's True/%s", code, m, serving.ReasonServing)
	}
	want := serving.Probe{Addr: "192.0.2.11:443", Host: "wp.acme.omani.homes", Path: "/healthz", TLS: true}
	if len(fp.calls) != 1 || fp.calls[0] != want {
		t.Fatalf("probes = %+v, want exactly %+v", fp.calls, want)
	}
	// Without helmRelease the member's HelmReleases are found by the
	// application-controller's labels for THIS region, and the path defaults to "/".
	o, fp = servingObserver(200)
	if code, m = getServing(t, o, http.MethodGet, "namespace=acme&app=wp"); code != 200 || m["status"] != "True" || len(fp.calls) != 1 || fp.calls[0].Path != "/" {
		t.Fatalf("by label: code=%d body=%v probes=%+v", code, m, fp.calls)
	}
}

func TestServingHandler_Verdicts(t *testing.T) {
	o, _ := servingObserver(503)
	if code, m := getServing(t, o, http.MethodGet, "namespace=acme&app=wp&helmRelease=acme/wp-mgmt-b"); code != 200 || m["status"] != "False" || m["reason"] != serving.ReasonEndpointNotServing {
		t.Fatalf("503: code=%d body=%v, want False/%s", code, m, serving.ReasonEndpointNotServing)
	}
	o, fp := servingObserver(200)
	code, m := getServing(t, o, http.MethodGet, "namespace=acme&app=wp&helmRelease=acme/absent")
	if code != 200 || m["status"] != "Unknown" || m["reason"] != serving.ReasonServingProbeUnverifiable || len(fp.calls) != 0 {
		t.Fatalf("absent HelmRelease: code=%d body=%v probes=%+v, want Unknown/%s and no probe", code, m, fp.calls, serving.ReasonServingProbeUnverifiable)
	}
	if msg, _ := m["message"].(string); !strings.HasPrefix(msg, "region hw-me-east-215-b-rtz-prod: ") {
		t.Fatalf("message %q must name the region that answered", msg)
	}
	if code, _ := getServing(t, o, http.MethodPost, "namespace=acme&app=wp"); code != http.StatusMethodNotAllowed {
		t.Fatalf("POST: code=%d, want 405", code)
	}
	if code, _ := getServing(t, o, http.MethodGet, "namespace=acme"); code != http.StatusBadRequest {
		t.Fatalf("missing app: code=%d, want 400", code)
	}
}

// cnpgCluster is a CNPG Cluster in acme installed by release.
func cnpgCluster(name, release string, spec map[string]interface{}, ready string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "postgresql.cnpg.io/v1", "kind": "Cluster",
		"metadata": map[string]interface{}{"name": name, "namespace": "acme",
			"labels": map[string]interface{}{"app.kubernetes.io/instance": release}},
		"spec": spec,
		"status": map[string]interface{}{"phase": "Setting up primary",
			"conditions": []interface{}{map[string]interface{}{"type": "Ready", "status": ready}}},
	}}
}

// regionAClusters is region a's GET /v1/clusters holding wp-db-a, the
// synchronous standby of region b's writer; ready is its Ready status.
func regionAClusters(t *testing.T, ready string) *httptest.Server {
	t.Helper()
	sb := cnpgCluster("wp-db-a", "wp-mgmt-a", map[string]interface{}{
		"replica": map[string]interface{}{"self": "wp-db-a", "primary": "wp-db-b", "source": "wp-db-b"}}, ready)
	dyn := dynfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{
		HelmReleaseGVR: "HelmReleaseList", CNPGClusterGVR: "ClusterList", ApplicationGVR: "ApplicationList",
	}, sb)
	srv := httptest.NewServer(ClusterHandler(&Observer{Dyn: dyn, Region: region}))
	t.Cleanup(srv.Close)
	return srv
}

// TestServingHandler_D7_StatefulPrimaryNeedsItsSynchronousStandby — region b
// after a planned move: its CNPG Cluster is now the writer and requires one
// synchronous standby, which lives in region a. The endpoint answering is not
// enough: region b is True only when region a's standby streams, False when
// it does not (every commit blocks), Unknown when region a cannot be asked,
// never True. A database-only member (no HTTPRoute) is checked the same way,
// so it never reads NoFunctionalProbeDeclared.
func TestServingHandler_D7_StatefulPrimaryNeedsItsSynchronousStandby(t *testing.T) {
	regionB := "hw-me-east-215-b-rtz-prod"
	sync := map[string]interface{}{"instances": int64(1),
		"replica": map[string]interface{}{"self": "wp-db-b", "primary": "wp-db-b", "source": "wp-db-a"},
		"postgresql": map[string]interface{}{"synchronous": map[string]interface{}{"method": "first", "number": int64(1),
			"dataDurability": "required", "maxStandbyNamesFromCluster": int64(0), "standbyNamesPre": []interface{}{"wp-db-a"}}}}
	dbOnly := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "helm.toolkit.fluxcd.io/v2", "kind": "HelmRelease",
		"metadata": map[string]interface{}{"name": "db-mgmt-b", "namespace": "acme", "generation": int64(1),
			"labels": map[string]interface{}{LabelApp: "db", LabelRegion: regionB}},
		"spec": map[string]interface{}{"targetNamespace": "acme"},
	}}
	for _, tc := range []struct {
		name, query string
		standby     string // Ready of region a's standby; "" = region a does not answer
		status      string
		reason      string
		inMessage   string
		probes      int // endpoint probes made (the route answers 200)
	}{
		{"standby streams", "app=wp&helmRelease=acme/wp-mgmt-b", "True", "True", serving.ReasonServing, "has 1 of 1 required", 1},
		{"standby not ready", "app=wp&helmRelease=acme/wp-mgmt-b", "False", "False", serving.ReasonSynchronousStandbyMissing, "every commit blocks", 1},
		{"region a silent", "app=wp&helmRelease=acme/wp-mgmt-b", "", "Unknown", serving.ReasonSynchronousStandbyUnobserved, "standby wp-db-a is not observable", 1},
		{"database only", "app=db&helmRelease=acme/db-mgmt-b", "False", "False", serving.ReasonSynchronousStandbyMissing, "primary acme/db-b requires 1", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o, fp := servingObserver(200, cnpgCluster("wp-db-b", "acme-wp-mgmt-b", sync, "True"),
				dbOnly, cnpgCluster("db-b", "acme-db-mgmt-b", sync, "True"))
			addr := "http://127.0.0.1:1" // nothing listens: region a does not answer
			if tc.standby != "" {
				addr = regionAClusters(t, tc.standby).URL
			}
			o.Standbys = Peers{URLFor: func(string) string { return addr }}.Standbys(regionB, []string{region, regionB})
			code, m := getServing(t, o, http.MethodGet, "namespace=acme&"+tc.query)
			msg, _ := m["message"].(string)
			if code != 200 || m["status"] != tc.status || m["reason"] != tc.reason || !strings.Contains(msg, tc.inMessage) {
				t.Fatalf("code=%d body=%v, want %s/%s carrying %q", code, m, tc.status, tc.reason, tc.inMessage)
			}
			if len(fp.calls) != tc.probes {
				t.Fatalf("endpoint probes = %+v, want %d", fp.calls, tc.probes)
			}
		})
	}
}

// TestServingHandler_RefusesAPathThatChangesTheHost — the path is appended to
// the route hostname, so one that does not start with "/" is refused before
// any probe.
func TestServingHandler_RefusesAPathThatChangesTheHost(t *testing.T) {
	for _, p := range []string{"@other.host/x", ".other.host/", "x"} {
		o, fp := servingObserver(200)
		code, _ := getServing(t, o, http.MethodGet, "namespace=acme&app=wp&helmRelease=acme/wp-mgmt-b&path="+url.QueryEscape(p))
		if code != http.StatusBadRequest || len(fp.calls) != 0 {
			t.Fatalf("path %q: code=%d probes=%+v, want 400 and no probe", p, code, fp.calls)
		}
	}
}
