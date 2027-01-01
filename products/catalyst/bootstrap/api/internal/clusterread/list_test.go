package clusterread

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	kfake "k8s.io/client-go/kubernetes/fake"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/k8scache"
)

func TestHandleK8sList_Returns503WhenDisabled(t *testing.T) {
	a := &API{Log: quietLog()}
	r := newRouter(a)
	req := httptest.NewRequest("GET", "/api/v1/sovereigns/alpha/k8s/pod", nil)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503, got %d", rec.Code)
	}
}

func TestHandleK8sList_ReturnsItems(t *testing.T) {
	pod := newPod("default", "x")
	f := newFactoryWithPod(t, pod)
	a := newAPI(f)
	r := newRouter(a)

	req := httptest.NewRequest("GET", "/api/v1/sovereigns/alpha/k8s/pod", nil)
	// no X-Forwarded-User → SAR gating bypassed (anonymous).
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("expected 200, got %d body=%s", rec.Code, rec.Body.String())
	}
	var resp ListResponse
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp.Cluster != "alpha" || resp.Kind != "pod" {
		t.Fatalf("unexpected response shape: %+v", resp)
	}
	if len(resp.Items) != 1 {
		t.Fatalf("expected 1 item, got %d", len(resp.Items))
	}
	if rec.Header().Get("X-Cache-Stale-Seconds") == "" {
		t.Fatalf("expected X-Cache-Stale-Seconds header")
	}
}

func TestHandleK8sList_UnknownKindReturns404(t *testing.T) {
	f := newFactoryWithPod(t, nil)
	a := newAPI(f)
	r := newRouter(a)

	req := httptest.NewRequest("GET", "/api/v1/sovereigns/alpha/k8s/banana", nil)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404, got %d", rec.Code)
	}
	body := rec.Body.String()
	if !strings.Contains(body, "availableKinds") {
		t.Fatalf("404 body should advertise available kinds: %s", body)
	}
}

// TestHandleK8sList_NamespaceAliasFiltering — qa-loop iter-11 Fix #45
// Cluster-C. The handler accepts both `?ns=` (historic short form) and
// `?namespace=` (the kubectl/SPA-canonical form). When neither is set,
// every namespace's items are returned.
func TestHandleK8sList_NamespaceAliasFiltering(t *testing.T) {
	podA := newPod("qa-omantel", "qa-wp")
	podB := newPod("alloy", "alloy-host")
	f := newFactoryWithMultiplePods(t, podA, podB)
	a := newAPI(f)
	r := newRouter(a)

	type tc struct {
		name      string
		query     string
		wantCount int
		wantNS    string
	}
	cases := []tc{
		{"namespace_param_filters_to_qa_omantel", "?namespace=qa-omantel", 1, "qa-omantel"},
		{"ns_param_still_works", "?ns=qa-omantel", 1, "qa-omantel"},
		{"ns_wins_when_both_set", "?ns=alloy&namespace=qa-omantel", 1, "alloy"},
		{"no_filter_returns_all_namespaces", "", 2, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			req := httptest.NewRequest("GET", "/api/v1/sovereigns/alpha/k8s/pod"+c.query, nil)
			rec := httptest.NewRecorder()
			r.ServeHTTP(rec, req)
			if rec.Code != 200 {
				t.Fatalf("expected 200, got %d body=%s", rec.Code, rec.Body.String())
			}
			var resp ListResponse
			if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
				t.Fatalf("decode: %v", err)
			}
			if len(resp.Items) != c.wantCount {
				gotNS := []string{}
				for _, it := range resp.Items {
					gotNS = append(gotNS, it.GetNamespace()+"/"+it.GetName())
				}
				t.Fatalf("query=%q items=%d want=%d got=%v", c.query, len(resp.Items), c.wantCount, gotNS)
			}
			if c.wantCount == 1 && resp.Items[0].GetNamespace() != c.wantNS {
				t.Fatalf("query=%q expected namespace=%q got %q", c.query, c.wantNS, resp.Items[0].GetNamespace())
			}
		})
	}
}

// TestHandleK8sList_FanOutAcrossClusters — TBD-E6 / C3-010, 2026-05-18.
//
// Multi-region Sovereigns register N kubeconfigs in the k8sCache
// (primary + N-1 secondaries via the handover hook, PRs #1579 + #1581).
// /cloud?view=list&kind=nodes must enumerate items from every cluster
// THAT BELONGS TO THE REQUESTED DEPLOYMENT and stamp each row with its
// source cluster id.
//
// Pre-fix: HandleK8sList queried only the resolveChrootClusterID
// result (primary), returning 1 row on a 3-region Sovereign while the
// aggregate /dashboard chips correctly counted 3.
//
// #3987: the secondary's cluster id MUST follow the canonical
// "<primary>-<region>" convention (k8scache.LoadClustersFromDir stems +
// HandleSovereignSecondaryKubeconfig writer) so the deployment-scoped
// fan-out includes it. A bare unrelated id (a SIBLING deployment) must
// NOT be merged — one Sovereign's page showed the nodes of another.
func TestHandleK8sList_FanOutAcrossClusters(t *testing.T) {
	podA := newPod("default", "primary-pod")
	podB := newPod("default", "secondary-pod")
	// A THIRD pod in a SIBLING deployment's cluster — must NOT leak into
	// the requested deployment's page (#3987).
	podSibling := newPod("default", "sibling-pod")

	scheme := runtime.NewScheme()
	scheme.AddKnownTypeWithName(schema.GroupVersionKind{Version: "v1", Kind: "PodList"}, &unstructured.UnstructuredList{})
	scheme.AddKnownTypeWithName(schema.GroupVersionKind{Version: "v1", Kind: "Pod"}, &unstructured.Unstructured{})
	gvrList := map[schema.GroupVersionResource]string{
		{Version: "v1", Resource: "pods"}: "PodList",
	}
	dynA := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(scheme, gvrList, podA)
	dynB := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(scheme, gvrList, podB)
	dynSibling := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(scheme, gvrList, podSibling)
	const (
		primaryID   = "02bc518fcb1b4cb3"        // the requested deployment
		secondaryID = primaryID + "-region-b-1" // its OWN secondary region
		siblingID   = "3a2ee904b1d0366a"        // a DIFFERENT live deployment
	)
	cfg := k8scache.Config{
		Logger:   quietLog(),
		Registry: minimalRegistry(),
		Clusters: []k8scache.ClusterRef{
			{ID: primaryID, DynamicClient: dynA, CoreClient: kfake.NewSimpleClientset()},
			{ID: secondaryID, DynamicClient: dynB, CoreClient: kfake.NewSimpleClientset()},
			{ID: siblingID, DynamicClient: dynSibling, CoreClient: kfake.NewSimpleClientset()},
		},
	}
	f, err := k8scache.NewFactory(cfg)
	if err != nil {
		t.Fatalf("NewFactory: %v", err)
	}
	if err := f.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(f.Stop)
	// Wait for all clusters' pod informers to sync.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		ia, _, _ := f.List(primaryID, "pod", nil)
		ib, _, _ := f.List(secondaryID, "pod", nil)
		is, _, _ := f.List(siblingID, "pod", nil)
		if len(ia) == 1 && len(ib) == 1 && len(is) == 1 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}

	a := newAPI(f)
	r := newRouter(a)

	req := httptest.NewRequest("GET", "/api/v1/sovereigns/"+primaryID+"/k8s/pod", nil)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("expected 200, got %d body=%s", rec.Code, rec.Body.String())
	}
	var resp ListResponse
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	// Exactly 2 items: the deployment's primary + its own secondary. The
	// sibling deployment's pod MUST NOT appear (#3987 cross-deployment
	// leak guard).
	if len(resp.Items) != 2 {
		t.Fatalf("scoped fan-out expected 2 items (primary+own-secondary); got %d (%v)", len(resp.Items), resp.Items)
	}
	// Both this deployment's clusters MUST appear; the sibling MUST NOT.
	gotClusters := map[string]bool{}
	for _, c := range resp.Clusters {
		gotClusters[c] = true
	}
	if !gotClusters[primaryID] || !gotClusters[secondaryID] {
		t.Fatalf("expected Clusters=[%s,%s]; got %v", primaryID, secondaryID, resp.Clusters)
	}
	if gotClusters[siblingID] {
		t.Fatalf("#3987 LEAK: sibling deployment cluster %s appeared in %s's page: %v", siblingID, primaryID, resp.Clusters)
	}
	// Each row carries its source cluster stamp under top-level "cluster".
	stamps := map[string]bool{}
	for _, it := range resp.Items {
		if cid, ok, _ := unstructured.NestedString(it.Object, "cluster"); ok && cid != "" {
			stamps[cid] = true
		}
	}
	if !stamps[primaryID] || !stamps[secondaryID] {
		t.Fatalf("expected each row to carry source cluster id; got %v", stamps)
	}
	if stamps[siblingID] {
		t.Fatalf("#3987 LEAK: a row was stamped with sibling cluster %s", siblingID)
	}
}

// TestHandleK8sList_SingleClusterBackwardCompat — TBD-E6.
//
// Single-cluster Sovereigns MUST keep the pre-fan-out wire shape
// byte-for-byte: top-level Cluster=<id>, no Clusters header, no
// per-row cluster stamp. Guards against regressions in old UI clients
// that key off the legacy shape.
func TestHandleK8sList_SingleClusterBackwardCompat(t *testing.T) {
	pod := newPod("default", "x")
	f := newFactoryWithPod(t, pod)
	a := newAPI(f)
	r := newRouter(a)

	req := httptest.NewRequest("GET", "/api/v1/sovereigns/alpha/k8s/pod", nil)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("expected 200, got %d body=%s", rec.Code, rec.Body.String())
	}
	var resp ListResponse
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp.Cluster != "alpha" {
		t.Fatalf("expected Cluster=alpha, got %q", resp.Cluster)
	}
	if len(resp.Clusters) != 0 {
		t.Fatalf("single-cluster path must omit Clusters header; got %v", resp.Clusters)
	}
	if len(resp.Items) != 1 {
		t.Fatalf("expected 1 item, got %d", len(resp.Items))
	}
	// Backward compat: single-cluster path MUST NOT inject `cluster`
	// on each row (legacy UI clients don't expect the key).
	if _, ok, _ := unstructured.NestedString(resp.Items[0].Object, "cluster"); ok {
		t.Fatalf("single-cluster path must not stamp per-row cluster; got cluster=%v", resp.Items[0].Object["cluster"])
	}
}

// newFactoryWithMultiplePods builds an in-memory K8s cache pre-populated
// with N pods across N namespaces — exercises the namespace-filter path
// (single-ns cache wouldn't surface the bug).
func newFactoryWithMultiplePods(t *testing.T, pods ...*unstructured.Unstructured) *k8scache.Factory {
	t.Helper()
	scheme := runtime.NewScheme()
	scheme.AddKnownTypeWithName(schema.GroupVersionKind{Version: "v1", Kind: "PodList"}, &unstructured.UnstructuredList{})
	scheme.AddKnownTypeWithName(schema.GroupVersionKind{Version: "v1", Kind: "Pod"}, &unstructured.Unstructured{})
	gvrList := map[schema.GroupVersionResource]string{
		{Version: "v1", Resource: "pods"}: "PodList",
	}
	objs := make([]runtime.Object, 0, len(pods))
	for _, p := range pods {
		objs = append(objs, p)
	}
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(scheme, gvrList, objs...)
	core := kfake.NewSimpleClientset()
	cfg := k8scache.Config{
		Logger:   quietLog(),
		Registry: minimalRegistry(),
		Clusters: []k8scache.ClusterRef{
			{ID: "alpha", DynamicClient: dyn, CoreClient: core},
		},
	}
	f, err := k8scache.NewFactory(cfg)
	if err != nil {
		t.Fatalf("NewFactory: %v", err)
	}
	if err := f.Start(context.Background()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(f.Stop)
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		items, _, _ := f.List("alpha", "pod", nil)
		if len(items) >= len(pods) {
			return f
		}
		time.Sleep(20 * time.Millisecond)
	}
	return f
}

// TestFlattenK8sListItems_PodHoistsPhaseAndNodeName — confirm pod
// list items expose top-level `phase` + `nodeName` so the SPA + matrix
// don't have to dig through status.phase / spec.nodeName.
func TestFlattenK8sListItems_PodHoistsPhaseAndNodeName(t *testing.T) {
	pod := &unstructured.Unstructured{
		Object: map[string]interface{}{
			"apiVersion": "v1",
			"kind":       "Pod",
			"metadata":   map[string]interface{}{"name": "qa-wp-0", "namespace": "qa-omantel"},
			"spec":       map[string]interface{}{"nodeName": "hz-fsn-rtz-prod-1"},
			"status": map[string]interface{}{
				"phase": "Running",
				"conditions": []interface{}{
					map[string]interface{}{"type": "Ready", "status": "True"},
				},
			},
		},
	}
	out := FlattenItems("pod", []*unstructured.Unstructured{pod})
	if len(out) != 1 {
		t.Fatalf("expected 1 item, got %d", len(out))
	}
	got := out[0].Object
	if got["phase"] != "Running" {
		t.Errorf("expected top-level phase=Running, got %v", got["phase"])
	}
	if got["nodeName"] != "hz-fsn-rtz-prod-1" {
		t.Errorf("expected top-level nodeName=hz-fsn-rtz-prod-1, got %v", got["nodeName"])
	}
	if got["ready"] != true {
		t.Errorf("expected top-level ready=true, got %v", got["ready"])
	}
	// Original status.phase must still be present (back-compat).
	status := got["status"].(map[string]interface{})
	if status["phase"] != "Running" {
		t.Errorf("expected nested status.phase preserved, got %v", status["phase"])
	}
}

// TestFlattenK8sListItems_ServiceHoistsPortsAndType — Services expose
// top-level `ports` + `type` so the matrix asserts on TC-262 pass.
func TestFlattenK8sListItems_ServiceHoistsPortsAndType(t *testing.T) {
	svc := &unstructured.Unstructured{
		Object: map[string]interface{}{
			"apiVersion": "v1",
			"kind":       "Service",
			"metadata":   map[string]interface{}{"name": "qa-wp", "namespace": "qa-omantel"},
			"spec": map[string]interface{}{
				"type": "ClusterIP",
				"ports": []interface{}{
					map[string]interface{}{"port": int64(80), "targetPort": int64(8080)},
				},
			},
		},
	}
	out := FlattenItems("service", []*unstructured.Unstructured{svc})
	got := out[0].Object
	if got["type"] != "ClusterIP" {
		t.Errorf("expected top-level type=ClusterIP, got %v", got["type"])
	}
	ports, ok := got["ports"].([]interface{})
	if !ok || len(ports) != 1 {
		t.Errorf("expected top-level ports list of 1 entry, got %v", got["ports"])
	}
}

// TestFlattenK8sListItems_NodeHoistsRegion — Nodes expose top-level
// `region` + `zone` from labels so TC-261 (UI nodes filter by region)
// passes.
func TestFlattenK8sListItems_NodeHoistsRegion(t *testing.T) {
	node := &unstructured.Unstructured{
		Object: map[string]interface{}{
			"apiVersion": "v1",
			"kind":       "Node",
			"metadata": map[string]interface{}{
				"name": "hz-fsn-rtz-prod-1",
				"labels": map[string]interface{}{
					"topology.kubernetes.io/region": "hz-fsn-rtz-prod",
					"topology.kubernetes.io/zone":   "fsn1-dc14",
				},
			},
		},
	}
	out := FlattenItems("node", []*unstructured.Unstructured{node})
	got := out[0].Object
	if got["region"] != "hz-fsn-rtz-prod" {
		t.Errorf("expected region=hz-fsn-rtz-prod, got %v", got["region"])
	}
	if got["zone"] != "fsn1-dc14" {
		t.Errorf("expected zone=fsn1-dc14, got %v", got["zone"])
	}
}

// TestFlattenK8sListItems_EventV1HoistsLastTimestampAndReason — Events
// at events.k8s.io/v1 carry `eventTime` / `note` (instead of legacy
// core/v1 `lastTimestamp` / `message`); the flatten helper must read
// the v1 schema AND fall back to the legacy fields so TC-211's
// `must_contain: [items, lastTimestamp, reason]` passes regardless of
// which schema the apiserver emits. qa-loop iter-15 Fix #59.
func TestFlattenK8sListItems_EventV1HoistsLastTimestampAndReason(t *testing.T) {
	v1Event := &unstructured.Unstructured{
		Object: map[string]interface{}{
			"apiVersion":          "events.k8s.io/v1",
			"kind":                "Event",
			"metadata":            map[string]interface{}{"name": "qa-wp.evt", "namespace": "qa-omantel"},
			"eventTime":           "2026-05-10T10:30:00.000000Z",
			"note":                "Successfully assigned qa-omantel/qa-wp-0 to hz-fsn-rtz-prod-1",
			"reason":              "Scheduled",
			"reportingController": "default-scheduler",
			"regarding": map[string]interface{}{
				"kind":      "Pod",
				"name":      "qa-wp-0",
				"namespace": "qa-omantel",
			},
		},
	}
	out := FlattenItems("event", []*unstructured.Unstructured{v1Event})
	got := out[0].Object
	if got["lastTimestamp"] != "2026-05-10T10:30:00.000000Z" {
		t.Errorf("expected lastTimestamp from eventTime, got %v", got["lastTimestamp"])
	}
	if got["reason"] != "Scheduled" {
		t.Errorf("expected reason=Scheduled, got %v", got["reason"])
	}
	if got["message"] != "Successfully assigned qa-omantel/qa-wp-0 to hz-fsn-rtz-prod-1" {
		t.Errorf("expected message hoisted from note, got %v", got["message"])
	}
	if io, ok := got["involvedObject"].(map[string]interface{}); !ok || io["kind"] != "Pod" {
		t.Errorf("expected involvedObject hoisted from regarding, got %v", got["involvedObject"])
	}
}

// TestFlattenK8sListItems_EventV1SeriesPrefersLastObservedTime — Events
// that have repeated emit `series.lastObservedTime` (events.k8s.io/v1).
// That field wins over the single-occurrence `eventTime`.
func TestFlattenK8sListItems_EventV1SeriesPrefersLastObservedTime(t *testing.T) {
	v1Event := &unstructured.Unstructured{
		Object: map[string]interface{}{
			"apiVersion": "events.k8s.io/v1",
			"kind":       "Event",
			"metadata":   map[string]interface{}{"name": "qa-wp.evt", "namespace": "qa-omantel"},
			"eventTime":  "2026-05-10T10:00:00.000000Z",
			"reason":     "BackOff",
			"note":       "Back-off pulling image",
			"series": map[string]interface{}{
				"count":            int64(7),
				"lastObservedTime": "2026-05-10T10:30:00.000000Z",
			},
		},
	}
	out := FlattenItems("event", []*unstructured.Unstructured{v1Event})
	got := out[0].Object
	if got["lastTimestamp"] != "2026-05-10T10:30:00.000000Z" {
		t.Errorf("expected series.lastObservedTime to win over eventTime; got %v", got["lastTimestamp"])
	}
}

// TestFlattenK8sListItems_EventLegacyCoreV1Compat — older core/v1
// Events still flow through the apiserver translation layer; the
// flatten helper MUST keep surfacing them.
func TestFlattenK8sListItems_EventLegacyCoreV1Compat(t *testing.T) {
	legacyEvent := &unstructured.Unstructured{
		Object: map[string]interface{}{
			"apiVersion":     "v1",
			"kind":           "Event",
			"metadata":       map[string]interface{}{"name": "old.evt", "namespace": "qa-omantel"},
			"lastTimestamp":  "2026-05-09T08:00:00Z",
			"firstTimestamp": "2026-05-09T07:55:00Z",
			"reason":         "FailedScheduling",
			"message":        "0/3 nodes are available",
			"involvedObject": map[string]interface{}{
				"kind":      "Pod",
				"name":      "qa-wp-0",
				"namespace": "qa-omantel",
			},
		},
	}
	out := FlattenItems("event", []*unstructured.Unstructured{legacyEvent})
	got := out[0].Object
	if got["lastTimestamp"] != "2026-05-09T08:00:00Z" {
		t.Errorf("legacy lastTimestamp should still hoist; got %v", got["lastTimestamp"])
	}
	if got["reason"] != "FailedScheduling" {
		t.Errorf("expected reason=FailedScheduling, got %v", got["reason"])
	}
	if got["message"] != "0/3 nodes are available" {
		t.Errorf("legacy message should hoist; got %v", got["message"])
	}
	if io, ok := got["involvedObject"].(map[string]interface{}); !ok || io["name"] != "qa-wp-0" {
		t.Errorf("legacy involvedObject should hoist; got %v", got["involvedObject"])
	}
}

// TestFlattenK8sListItems_NodeFallbackLabels — when canonical
// topology.kubernetes.io labels are absent, the flatten helper falls
// back to failure-domain.beta + Hetzner location labels so legacy
// kubelets and multi-location Sovereigns still light up the matrix
// asserts (TC-260 / TC-261).
func TestFlattenK8sListItems_NodeFallbackLabels(t *testing.T) {
	node := &unstructured.Unstructured{
		Object: map[string]interface{}{
			"apiVersion": "v1",
			"kind":       "Node",
			"metadata": map[string]interface{}{
				"name": "hz-fsn-1",
				"labels": map[string]interface{}{
					"failure-domain.beta.kubernetes.io/region": "fsn1",
					"failure-domain.beta.kubernetes.io/zone":   "fsn1-dc14",
					"node.kubernetes.io/instance-type":         "cx21",
				},
			},
			"status": map[string]interface{}{
				"conditions": []interface{}{
					map[string]interface{}{"type": "Ready", "status": "True"},
				},
				"addresses": []interface{}{
					map[string]interface{}{"type": "InternalIP", "address": "10.0.0.5"},
					map[string]interface{}{"type": "Hostname", "address": "hz-fsn-1"},
				},
			},
		},
	}
	out := FlattenItems("node", []*unstructured.Unstructured{node})
	got := out[0].Object
	if got["region"] != "fsn1" {
		t.Errorf("expected region=fsn1 from failure-domain.beta, got %v", got["region"])
	}
	if got["zone"] != "fsn1-dc14" {
		t.Errorf("expected zone=fsn1-dc14 from failure-domain.beta, got %v", got["zone"])
	}
	if got["instanceType"] != "cx21" {
		t.Errorf("expected instanceType=cx21, got %v", got["instanceType"])
	}
	if got["ready"] != true {
		t.Errorf("expected ready=true, got %v", got["ready"])
	}
	if got["internalIP"] != "10.0.0.5" {
		t.Errorf("expected internalIP=10.0.0.5, got %v", got["internalIP"])
	}
}

// TestFlattenK8sListItems_DoesNotMutateInput — the cached Indexer
// returns the same pointer to every reader; the flatten helper MUST
// produce a fresh map so concurrent readers don't race on top-level
// key additions.
func TestFlattenK8sListItems_DoesNotMutateInput(t *testing.T) {
	in := &unstructured.Unstructured{
		Object: map[string]interface{}{
			"apiVersion": "v1",
			"kind":       "Pod",
			"metadata":   map[string]interface{}{"name": "x", "namespace": "y"},
			"spec":       map[string]interface{}{"nodeName": "n1"},
			"status":     map[string]interface{}{"phase": "Running"},
		},
	}
	_ = FlattenItems("pod", []*unstructured.Unstructured{in})
	if _, present := in.Object["phase"]; present {
		t.Errorf("expected source object NOT mutated; got phase key on input")
	}
	if _, present := in.Object["nodeName"]; present {
		t.Errorf("expected source object NOT mutated; got nodeName key on input")
	}
}
