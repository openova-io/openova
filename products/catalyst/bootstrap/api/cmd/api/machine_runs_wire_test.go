package main

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/go-chi/chi/v5"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	kfake "k8s.io/client-go/kubernetes/fake"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/audit"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/auth"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/k8scache"
)

// machineRunStream stands for the durable audit stream: it acknowledges every
// event and keeps it.
type machineRunStream struct {
	mu     sync.Mutex
	events []audit.Event
}

func (s *machineRunStream) Publish(_ context.Context, ev audit.Event) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.events = append(s.events, ev)
	return nil
}

// TestMachineRunRoutesWriteTheAuditStream: the run routes registered by
// registerSessionSovereign record each change of a run on the handler's audit
// bus. A cancellation through the registered route answers 200, the run is
// updated, and the stream holds the intent and then the result of the
// operation machine-run, with its detail and the result ok.
func TestMachineRunRoutesWriteTheAuditStream(t *testing.T) {
	t.Setenv("SOVEREIGN_FQDN", "")
	var gvr schema.GroupVersionResource
	for _, k := range k8scache.DefaultKinds {
		if k.Name == k8scache.KindMachineRun {
			gvr = k.GVR
		}
	}
	if gvr.Resource == "" {
		t.Fatalf("DefaultKinds holds no kind %s", k8scache.KindMachineRun)
	}
	scheme := runtime.NewScheme()
	scheme.AddKnownTypeWithName(gvr.GroupVersion().WithKind("MachineRun"), &unstructured.Unstructured{})
	scheme.AddKnownTypeWithName(gvr.GroupVersion().WithKind("MachineRunList"), &unstructured.UnstructuredList{})
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(scheme, map[schema.GroupVersionResource]string{gvr: "MachineRunList"})
	run := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": gvr.GroupVersion().String(), "kind": "MachineRun",
		"metadata": map[string]any{"name": "r-wait", "namespace": "shop"},
		"spec": map[string]any{"kind": "patch", "policyRef": map[string]any{"kind": "PatchPolicy", "name": "weekly"},
			"requestedBy": "owner@example.invalid", "ring": "canary"},
	}}
	if err := dyn.Tracker().Create(gvr, run, "shop"); err != nil {
		t.Fatal(err)
	}
	f, err := k8scache.NewFactory(k8scache.Config{
		Logger:   slog.New(slog.NewTextHandler(io.Discard, nil)),
		Registry: k8scache.NewRegistry(),
		Clusters: []k8scache.ClusterRef{{ID: "c1", DynamicClient: dyn, CoreClient: kfake.NewSimpleClientset()}},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(f.Stop)
	if err := f.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	d := goldenDeps()
	d.h.SetK8sCache(f, nil, "")
	stream := &machineRunStream{}
	bus := audit.NewBus(audit.BusConfig{Publisher: stream})
	d.h.SetAuditBus(bus)
	r := chi.NewRouter()
	registerSessionSovereign(r, d)

	req := httptest.NewRequest(http.MethodPost, "/api/v1/sovereigns/c1/machine-runs/shop/r-wait/cancellation", strings.NewReader(""))
	req = req.WithContext(context.WithValue(req.Context(), auth.ClaimsKey, &auth.Claims{Email: "owner@example.invalid", Tier: "owner"}))
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("cancellation: %d %s, want 200", w.Code, w.Body.String())
	}
	answer := map[string]any{}
	if err := json.Unmarshal(w.Body.Bytes(), &answer); err != nil || answer["cancelRequested"] != true {
		t.Fatalf("answer %s (%v), want cancelRequested true", w.Body.String(), err)
	}
	if _, read := answer["approvalRequired"]; read {
		t.Fatalf("answer %s reports the policy, which no informer serves", w.Body.String())
	}
	live, err := dyn.Resource(gvr).Namespace("shop").Get(context.Background(), "r-wait", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if cancel, _, _ := unstructured.NestedBool(live.Object, "spec", "cancelRequested"); !cancel {
		t.Fatalf("the run on the cluster: spec %v, want cancelRequested true", live.Object["spec"])
	}

	stream.mu.Lock()
	events := append([]audit.Event(nil), stream.events...)
	stream.mu.Unlock()
	if len(events) != 2 || len(bus.List("", nil, 0)) != 2 {
		t.Fatalf("the stream holds %d events and the bus %d, want the intent and the result: %+v", len(events), len(bus.List("", nil, 0)), events)
	}
	intent, result := events[0], events[1]
	const detail = "machine-run cancel machineruns shop/r-wait"
	for _, ev := range []audit.Event{intent, result} {
		if ev.AuditType != "operation-machine-run" || ev.SovereignID != "c1" || ev.Actor == "" {
			t.Fatalf("event %+v, want the operation machine-run of the cluster c1 with its actor", ev)
		}
	}
	if intent.Phase != audit.PhaseIntent || intent.Detail != detail || intent.ID == "" {
		t.Fatalf("intent %+v, want phase intent, detail %q and an id", intent, detail)
	}
	if result.Phase != audit.PhaseResult || result.Result != "ok" || result.Detail != detail+" (intent "+intent.ID+")" {
		t.Fatalf("result %+v, want phase result, result ok and detail %q", result, detail+" (intent "+intent.ID+")")
	}
}
