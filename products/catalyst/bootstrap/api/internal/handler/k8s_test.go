// k8s_test.go — handler-level tests for the K8s data plane (issue #321).
//
// Tests use fake clients exclusively; no real cluster.
package handler

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	kfake "k8s.io/client-go/kubernetes/fake"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/k8scache"
)

func quietLog() *slog.Logger {
	return slog.New(slog.NewJSONHandler(io.Discard, &slog.HandlerOptions{Level: slog.LevelError}))
}

func newPod(ns, name string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       "Pod",
		"metadata": map[string]any{
			"namespace":       ns,
			"name":            name,
			"resourceVersion": "1",
		},
	}}
}

func minimalRegistry() *k8scache.Registry {
	r := k8scache.NewRegistry()
	_ = r.Add(k8scache.Kind{
		Name:       "pod",
		GVR:        schema.GroupVersionResource{Version: "v1", Resource: "pods"},
		Namespaced: true,
	})
	return r
}

func newFactoryWithPod(t *testing.T, pod *unstructured.Unstructured) *k8scache.Factory {
	t.Helper()
	scheme := runtime.NewScheme()
	scheme.AddKnownTypeWithName(schema.GroupVersionKind{Version: "v1", Kind: "PodList"}, &unstructured.UnstructuredList{})
	scheme.AddKnownTypeWithName(schema.GroupVersionKind{Version: "v1", Kind: "Pod"}, &unstructured.Unstructured{})
	gvrList := map[schema.GroupVersionResource]string{
		{Version: "v1", Resource: "pods"}: "PodList",
	}
	var dyn *dynamicfake.FakeDynamicClient
	if pod != nil {
		dyn = dynamicfake.NewSimpleDynamicClientWithCustomListKinds(scheme, gvrList, pod)
	} else {
		dyn = dynamicfake.NewSimpleDynamicClientWithCustomListKinds(scheme, gvrList)
	}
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
	// Wait briefly for sync.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if pod != nil {
			items, _, _ := f.List("alpha", "pod", nil)
			if len(items) >= 1 {
				return f
			}
		} else {
			// no-pod path — sync map should still flip.
			s := f.Synced()
			if v, ok := s["alpha"]; ok && v["pod"] {
				return f
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	return f
}

func newRouter(h *Handler) http.Handler {
	r := chi.NewRouter()
	r.Get("/api/v1/sovereigns/{id}/k8s/{kind}", h.HandleK8sList)
	r.Get("/api/v1/sovereigns/{id}/k8s/stream", h.HandleK8sStream)
	r.Get("/api/v1/sovereigns/{id}/k8s/sync", h.HandleK8sSync)
	r.Get("/healthz", h.Health)
	r.Get("/readyz", h.Ready)
	return r
}

func TestHandleK8sSync_ReturnsPerKindMap(t *testing.T) {
	f := newFactoryWithPod(t, nil)
	h := &Handler{log: quietLog()}
	h.SetK8sCache(f, k8scache.NewSARCache(), "X-Forwarded-User")
	r := newRouter(h)

	req := httptest.NewRequest("GET", "/api/v1/sovereigns/alpha/k8s/sync", nil)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("expected 200, got %d", rec.Code)
	}
}

// TestHealth_AlwaysOK — /healthz is liveness; it MUST return 200
// regardless of k8scache state (issue #530). The previous
// implementation returned 503 when a Sovereign was registered but
// its informers had not yet synced, which caused kubelet to
// crashloop the catalyst-api Pod during fresh provisions. This test
// exercises both the cold (no k8scache) and warm (k8scache wired)
// paths with the same expectation.
func TestHealth_AlwaysOK(t *testing.T) {
	t.Run("k8scache_disabled", func(t *testing.T) {
		h := &Handler{log: quietLog()}
		r := newRouter(h)
		req := httptest.NewRequest("GET", "/healthz", nil)
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		if rec.Code != 200 {
			t.Fatalf("expected 200, got %d", rec.Code)
		}
		if rec.Body.String() != "ok" {
			t.Fatalf("expected ok, got %q", rec.Body.String())
		}
	})
	t.Run("k8scache_wired", func(t *testing.T) {
		f := newFactoryWithPod(t, nil)
		h := &Handler{log: quietLog()}
		h.SetK8sCache(f, k8scache.NewSARCache(), "X-Forwarded-User")
		r := newRouter(h)
		req := httptest.NewRequest("GET", "/healthz", nil)
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		// Liveness MUST be 200 even when informers are still syncing.
		if rec.Code != 200 {
			t.Fatalf("expected 200 (liveness), got %d", rec.Code)
		}
	})
}

// TestReadyz_PlainTextWhenK8sCacheDisabled — readiness when k8scache
// is unwired (test/CI env) is unconditionally 200; nothing to wait for.
func TestReadyz_PlainTextWhenK8sCacheDisabled(t *testing.T) {
	h := &Handler{log: quietLog()}
	r := newRouter(h)
	req := httptest.NewRequest("GET", "/readyz", nil)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("expected 200, got %d", rec.Code)
	}
	if rec.Body.String() != "ok" {
		t.Fatalf("expected ok, got %q", rec.Body.String())
	}
}

// TestReadyz_JSONWhenAcceptHeaderSet — Accept: application/json
// returns the structured per-cluster sync map. With no Sovereigns
// registered (factory created from empty cluster list) the response
// is 200 + Ready=true.
func TestReadyz_JSONWhenAcceptHeaderSet(t *testing.T) {
	f := newFactoryWithPod(t, nil)
	h := &Handler{log: quietLog()}
	h.SetK8sCache(f, k8scache.NewSARCache(), "X-Forwarded-User")
	r := newRouter(h)

	req := httptest.NewRequest("GET", "/readyz", nil)
	req.Header.Set("Accept", "application/json")
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	body := rec.Body.String()
	if !strings.Contains(body, `"sovereigns"`) {
		t.Fatalf("expected JSON body with sovereigns field: %s", body)
	}
}

func TestHandleK8sStream_EmitsEvent(t *testing.T) {
	pod := newPod("default", "x")
	f := newFactoryWithPod(t, pod)
	h := &Handler{log: quietLog()}
	h.SetK8sCache(f, k8scache.NewSARCache(), "X-Forwarded-User")
	r := newRouter(h)

	srv := httptest.NewServer(r)
	defer srv.Close()

	// Subscribe with initialState=1 so we don't have to race a Create.
	resp, err := http.Get(srv.URL + "/api/v1/sovereigns/alpha/k8s/stream?kinds=pod&initialState=1")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("expected 200, got %d", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/event-stream") {
		t.Fatalf("expected SSE content-type, got %q", ct)
	}

	// Read SSE frames in a goroutine; main goroutine times out after
	// 3s. The httptest client doesn't expose SetReadDeadline so we
	// cancel via the response Body close from another goroutine.
	gotEvent := false
	doneCh := make(chan bool, 1)
	go func() {
		br := bufio.NewReader(resp.Body)
		for {
			line, err := br.ReadString('\n')
			if err != nil {
				doneCh <- false
				return
			}
			if strings.HasPrefix(line, "data: ") {
				payload := strings.TrimPrefix(line, "data: ")
				payload = strings.TrimSpace(payload)
				var ev struct {
					Type string `json:"type"`
					Kind string `json:"kind"`
				}
				if err := json.Unmarshal([]byte(payload), &ev); err == nil && ev.Kind == "pod" && ev.Type == "ADDED" {
					doneCh <- true
					return
				}
			}
		}
	}()
	select {
	case got := <-doneCh:
		gotEvent = got
	case <-time.After(3 * time.Second):
		_ = resp.Body.Close()
	}
	if !gotEvent {
		t.Fatalf("never received initial ADDED event for pod")
	}
}

// TestHandleK8sStream_ChrootFanOutAcrossAliasMismatchedSecondary — #5571.
//
// End-to-end proof that /k8s/stream fans the SSE initial-state snapshot
// out across EVERY registered cluster on a chroot, even when the
// self-registered primary carries the "sovereign-<fqdn>" alias
// (buildChrootClusterRef's fallback when CATALYST_SELF_DEPLOYMENT_ID
// isn't stamped — documented there as the TYPICAL post-cutover shape) and
// the secondary kubeconfig is registered under the unrelated real-depID
// convention ("<depID>-<region>"). Before the #5571 fix,
// deploymentScopedClusterIDs prefix-matched "<resolvedID>-" against the
// registered cluster ids; "sovereign-<fqdn>-" never matches
// "<depID>-<region>", so the secondary region's objects never reached the
// stream — the Cloud NetworkPolicy/CiliumNetworkPolicy pages silently
// rendered one region's set with no region label to reveal the omission.
func TestHandleK8sStream_ChrootFanOutAcrossAliasMismatchedSecondary(t *testing.T) {
	t.Setenv("SOVEREIGN_FQDN", "t99.omani.works")

	const (
		selfAlias   = "sovereign-t99.omani.works"
		realDepID   = "7bb723da8da06047"
		secondaryID = realDepID + "-me-east-215-b-1"
	)

	podA := newPod("default", "region-a-pod")
	podB := newPod("default", "region-b-pod")

	scheme := runtime.NewScheme()
	scheme.AddKnownTypeWithName(schema.GroupVersionKind{Version: "v1", Kind: "PodList"}, &unstructured.UnstructuredList{})
	scheme.AddKnownTypeWithName(schema.GroupVersionKind{Version: "v1", Kind: "Pod"}, &unstructured.Unstructured{})
	gvrList := map[schema.GroupVersionResource]string{
		{Version: "v1", Resource: "pods"}: "PodList",
	}
	dynA := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(scheme, gvrList, podA)
	dynB := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(scheme, gvrList, podB)

	cfg := k8scache.Config{
		Logger:   quietLog(),
		Registry: minimalRegistry(),
		Clusters: []k8scache.ClusterRef{
			{ID: selfAlias, DynamicClient: dynA, CoreClient: kfake.NewSimpleClientset()},
			{ID: secondaryID, DynamicClient: dynB, CoreClient: kfake.NewSimpleClientset()},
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
		ia, _, _ := f.List(selfAlias, "pod", nil)
		ib, _, _ := f.List(secondaryID, "pod", nil)
		if len(ia) == 1 && len(ib) == 1 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}

	h := &Handler{log: quietLog()}
	h.SetK8sCache(f, k8scache.NewSARCache(), "X-Forwarded-User")
	r := newRouter(h)

	srv := httptest.NewServer(r)
	defer srv.Close()

	// The URL id doesn't have to match either registered cluster — the
	// chroot path aliases any unresolved id onto the self-registered
	// cluster (resolveChrootClusterID), same as a real browser hitting
	// /sovereigns/<mother-issued-id>/k8s/stream post-cutover.
	resp, err := http.Get(srv.URL + "/api/v1/sovereigns/anything/k8s/stream?kinds=pod&initialState=1")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("expected 200, got %d", resp.StatusCode)
	}

	seenClusters := map[string]bool{}
	seenNames := map[string]bool{}
	doneCh := make(chan struct{})
	go func() {
		defer close(doneCh)
		br := bufio.NewReader(resp.Body)
		for {
			line, err := br.ReadString('\n')
			if err != nil {
				return
			}
			if !strings.HasPrefix(line, "data: ") {
				continue
			}
			payload := strings.TrimSpace(strings.TrimPrefix(line, "data: "))
			var ev struct {
				Cluster string `json:"cluster"`
				Kind    string `json:"kind"`
				Type    string `json:"type"`
				Object  struct {
					Metadata struct {
						Name string `json:"name"`
					} `json:"metadata"`
				} `json:"object"`
			}
			if err := json.Unmarshal([]byte(payload), &ev); err != nil {
				continue
			}
			if ev.Kind != "pod" || ev.Type != "ADDED" {
				continue
			}
			seenClusters[ev.Cluster] = true
			seenNames[ev.Object.Metadata.Name] = true
			if seenClusters[selfAlias] && seenClusters[secondaryID] {
				return
			}
		}
	}()
	select {
	case <-doneCh:
	case <-time.After(3 * time.Second):
		_ = resp.Body.Close()
	}

	if !seenClusters[selfAlias] {
		t.Fatalf("expected an event from the self-registered alias cluster %q; got clusters=%v names=%v",
			selfAlias, seenClusters, seenNames)
	}
	if !seenClusters[secondaryID] {
		t.Fatalf("#5571 REGRESSION: no event from the alias-mismatched secondary cluster %q — "+
			"the stream fanned out to only ONE region; got clusters=%v names=%v",
			secondaryID, seenClusters, seenNames)
	}
	if !seenNames["region-a-pod"] || !seenNames["region-b-pod"] {
		t.Fatalf("expected both region-a-pod and region-b-pod; got names=%v", seenNames)
	}
}

// keep metav1 imported even if a future test refactor drops the
// explicit reference.
var _ = metav1.GetOptions{}
