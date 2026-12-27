// compliance_test.go — unit + integration coverage for slice S
// (#1096) score aggregator.
//
// Test matrix:
//
//	The score rules and the read model are tested in internal/compliance;
//	this file tests the HTTP and SSE surface over them.
//
//	end-to-end via fake k8scache.Factory:
//	  - PolicyReport ingest → resource score recorded + published
//	  - synthetic SyntheticReport ingest → resource score recorded
//	  - rollups: app + env + org + sovereign all computed
//	  - HTTP /scorecard returns the rolled shape
//	  - HTTP /policies returns weight + violation tally + the engine's mode
//	  - HTTP /violations returns paginated rows, filtered by policy
//	  - publishScore writes one score per changed scope on each event
//
// Pre-existing CI failures noted in canon §7 are unaffected — this
// file does not import from the failing test files.
package handler

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/compliance"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/compliance/adapters"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/k8scache"
)

// ── Helpers ──────────────────────────────────────────────────────────────

func quietComplianceLogger() *slog.Logger {
	return slog.New(slog.NewJSONHandler(io.Discard, &slog.HandlerOptions{Level: slog.LevelError}))
}

// scoreLog records every score publishScore writes (the scored hook of the
// handler), as JSON under the key scope.id.
type scoreLog struct {
	mu      sync.Mutex
	entries map[string][]byte
	puts    map[string]int // the writes of each key since the last takePuts
}

func newScoreLog() *scoreLog { return &scoreLog{entries: map[string][]byte{}, puts: map[string]int{}} }

func (f *scoreLog) record(_ string, s Score) {
	body, err := json.Marshal(s)
	if err != nil {
		panic(err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	key := s.Scope + "." + s.ID
	f.entries[key] = body
	f.puts[key]++
}

// takePuts returns the writes of each key since the last call.
func (f *scoreLog) takePuts() map[string]int {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := f.puts
	f.puts = map[string]int{}
	return out
}

func (f *scoreLog) Get(key string) ([]byte, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	v, ok := f.entries[key]
	return v, ok
}

func (f *scoreLog) Keys() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]string, 0, len(f.entries))
	for k := range f.entries {
		out = append(out, k)
	}
	return out
}

// ── End-to-end via the watch loop + Factory ──────────────────────────────

// mkPolicyReport produces a Kyverno-shaped *unstructured.Unstructured
// for use as the SSE event payload.
func mkPolicyReport(ns, name string, results []map[string]any) *unstructured.Unstructured {
	r := make([]any, len(results))
	for i, x := range results {
		r[i] = x
	}
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "wgpolicyk8s.io/v1alpha2",
		"kind":       "PolicyReport",
		"metadata": map[string]any{
			"namespace": ns,
			"name":      name,
		},
		"results": r,
	}}
}

// mkSyntheticReport produces a SyntheticReport-shaped event payload
// matching the JSON tags in evaluators.SyntheticReport.
func mkSyntheticReport(policy, result, kind, ns, name string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"policy": policy,
		"rule":   policy,
		"result": result,
		"resource": map[string]any{
			"apiVersion": "apps/v1",
			"kind":       kind,
			"name":       name,
		},
		"namespace": ns,
		"message":   "",
		"time":      time.Now().Format(time.RFC3339),
	}}
}

// newComplianceTestRig starts a compliance handler on a factory of its own. No
// cluster has a model: a test that needs scores publishes the model of the
// checks it reports first (CMP-042: a cluster with no model has no score).
func newComplianceTestRig(t *testing.T) (*Handler, *ComplianceHandler, *scoreLog, *k8scache.Factory) {
	t.Helper()
	f := newComplianceFactory(t)
	scores := newScoreLog()
	c := NewComplianceHandler(ComplianceConfig{
		SSEHeartbeatInterval: 100 * time.Millisecond,
		ViolationsPageSize:   10,
		ViolationsMaxPage:    100,
	}, quietComplianceLogger(), f)
	c.scored = scores.record

	h := NewWithPDM(quietComplianceLogger(), &fakePDM{})
	h.SetK8sCache(f, k8scache.NewSARCache(), "X-Forwarded-User")
	h.SetComplianceHandler(c)
	c.Start(context.Background())
	t.Cleanup(c.Stop)
	wctx, wcancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer wcancel()
	if err := c.WaitReady(wctx); err != nil {
		t.Fatalf("compliance handler not ready: %v", err)
	}
	return h, c, scores, f
}

// newComplianceFactory is a factory with the minimal registry of the
// aggregator's kinds; events are injected with Publish.
func newComplianceFactory(t *testing.T) *k8scache.Factory {
	t.Helper()
	cfg := k8scache.Config{
		Logger:   quietComplianceLogger(),
		Registry: k8scache.NewRegistry(),
	}
	// Minimal registry — only the kinds the aggregator subscribes to.
	_ = cfg.Registry.Add(k8scache.Kind{
		Name:       "policyreport",
		GVR:        schema.GroupVersionResource{Group: "wgpolicyk8s.io", Version: "v1alpha2", Resource: "policyreports"},
		Namespaced: true,
	})
	_ = cfg.Registry.Add(k8scache.Kind{
		Name:       "clusterpolicyreport",
		GVR:        schema.GroupVersionResource{Group: "wgpolicyk8s.io", Version: "v1alpha2", Resource: "clusterpolicyreports"},
		Namespaced: false,
	})
	_ = cfg.Registry.Add(k8scache.Kind{
		Name:       "deployment",
		GVR:        schema.GroupVersionResource{Group: "apps", Version: "v1", Resource: "deployments"},
		Namespaced: true,
	})
	f, err := k8scache.NewFactory(cfg)
	if err != nil {
		t.Fatalf("NewFactory: %v", err)
	}
	t.Cleanup(f.Stop)
	return f
}

// publishToFactory injects an event onto the Factory's fanout — the
// same path the real informer uses. Lets tests drive the watch loop
// without spinning up a fake apiserver.
func publishToFactory(f *k8scache.Factory, kind string, obj *unstructured.Unstructured) {
	f.Publish(k8scache.Event{
		Cluster: "acme",
		Kind:    kind,
		Type:    k8scache.EventAdded,
		Object:  obj,
		At:      time.Now(),
	})
}

// waitFor polls until cond returns true OR the deadline passes.
func waitFor(t *testing.T, dur time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(dur)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("waitFor: condition not met within %s", dur)
}

func TestCompliance_IngestPolicyReportAndPublish(t *testing.T) {
	_, c, scores, f := newComplianceTestRig(t)
	publishModel(f, k8scache.EventAdded, testComplianceModel(kyverno("probes-present", "flux-managed"), 1))

	// First seed a Deployment so the resolver knows its labels.
	dep := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "apps/v1",
		"kind":       "Deployment",
		"metadata": map[string]any{
			"namespace": "ns1",
			"name":      "billing",
			"labels": map[string]any{
				"catalyst.openova.io/application":  "billing",
				"catalyst.openova.io/environment":  "acme-prod",
				"catalyst.openova.io/organization": "acme",
			},
		},
	}}
	publishToFactory(f, "deployment", dep)

	// Now a PolicyReport for the Deployment.
	report := mkPolicyReport("ns1", "billing-report", []map[string]any{
		{
			"policy":  "probes-present",
			"rule":    "probes-present",
			"result":  "pass",
			"message": "ok",
			"resources": []any{
				map[string]any{"kind": "Deployment", "namespace": "ns1", "name": "billing"},
			},
		},
		{
			"policy":  "flux-managed",
			"rule":    "flux-managed",
			"result":  "fail",
			"message": "no managed-by label",
			"resources": []any{
				map[string]any{"kind": "Deployment", "namespace": "ns1", "name": "billing"},
			},
		},
	})
	publishToFactory(f, "policyreport", report)

	want := []string{
		"resource.deployment/ns1/billing",
		"application.billing",
		"environment.acme-prod",
		"organization.acme",
		"sovereign.acme",
	}
	// The watch records them one at a time: wait for all of them.
	missing := ""
	waitFor(t, 1*time.Second, func() bool {
		for _, k := range want {
			if _, ok := scores.Get(k); !ok {
				if k != missing {
					missing = k
					t.Logf("waiting for score key %q", k)
				}
				return false
			}
		}
		return true
	})

	keys := scores.Keys()
	for _, k := range want {
		if _, ok := scores.Get(k); !ok {
			t.Errorf("missing score key %q (got: %v)", k, keys)
		}
	}

	// Verify resource score = 50 (1 of 2 checks of weight 1 passes).
	body, _ := scores.Get("resource.deployment/ns1/billing")
	var s Score
	if err := json.Unmarshal(body, &s); err != nil {
		t.Fatalf("unmarshal score: %v", err)
	}
	if s.Total == nil || *s.Total != 50 {
		t.Fatalf("score: want 50, got %v", s.Total)
	}
	if s.Violations != 1 {
		t.Fatalf("violations: want 1, got %d", s.Violations)
	}
	_ = c // unused
}

func TestCompliance_IngestSyntheticReport(t *testing.T) {
	_, _, scores, f := newComplianceTestRig(t)
	publishModel(f, k8scache.EventAdded, testComplianceModel(map[string]compliance.Source{"flux-managed": compliance.SourceEvaluator}, 1))

	report := mkSyntheticReport("flux-managed", "fail", "Deployment", "ns1", "billing")
	publishToFactory(f, k8scache.KindComplianceEvaluator, report)

	waitFor(t, 1*time.Second, func() bool {
		_, ok := scores.Get("resource.deployment/ns1/billing")
		return ok
	})
	body, _ := scores.Get("resource.deployment/ns1/billing")
	var s Score
	_ = json.Unmarshal(body, &s)
	if s.PolicyResults["flux-managed"] != "fail" {
		t.Fatalf("synthetic ingest: expected fail, got %v", s.PolicyResults)
	}
}

// complianceScoreSeriesExists reports whether metricComplianceScore currently
// holds a series with the given `id` label — WITHOUT instantiating it (unlike
// WithLabelValues, which would resurrect a just-deleted series at 0 and make
// the assertion meaningless). Collects the vec directly and scans labels.
func complianceScoreSeriesExists(id string) bool {
	ch := make(chan prometheus.Metric, 4096)
	metricComplianceScore.Collect(ch)
	close(ch)
	for m := range ch {
		var dm dto.Metric
		if m.Write(&dm) != nil {
			continue
		}
		for _, lp := range dm.Label {
			if lp.GetName() == "id" && lp.GetValue() == id {
				return true
			}
		}
	}
	return false
}

// TestCompliance_PruneOnPolicyReportDelete_5352 proves that a DELETED
// per-resource PolicyReport prunes BOTH the subject of the read model and the
// per-resource `catalyst_compliance_score` gauge series. Before #5352 the
// handler ignored ev.Type, so every churning pod/job left a permanent gauge
// series → unbounded registry growth → catalyst-api OOM (28× on hw288).
func TestCompliance_PruneOnPolicyReportDelete_5352(t *testing.T) {
	_, c, scores, f := newComplianceTestRig(t)
	publishModel(f, k8scache.EventAdded, testComplianceModel(kyverno("probes-present"), 1))

	const key = "pod/ns1/pod-xyz" // resourceKey(Pod, ns1, pod-xyz), kind lower-cased

	report := mkPolicyReport("ns1", "pod-xyz-report", []map[string]any{
		{
			"policy":  "probes-present",
			"rule":    "probes-present",
			"result":  "pass",
			"message": "ok",
			"resources": []any{
				map[string]any{"kind": "Pod", "namespace": "ns1", "name": "pod-xyz"},
			},
		},
	})
	publishToFactory(f, "policyreport", report)

	// Scored → subject + gauge series both exist.
	waitFor(t, 1*time.Second, func() bool {
		_, ok := scores.Get("resource." + key)
		return ok
	})
	if !complianceScoreSeriesExists(key) {
		t.Fatalf("precondition: gauge series for %q missing after ingest", key)
	}
	subject := compliance.SubjectKey{Cluster: "acme", Namespace: "ns1", Kind: "Pod", Name: "pod-xyz"}
	if _, present := c.model.Subject(subject); !present {
		t.Fatalf("precondition: subject %q missing after ingest", key)
	}

	// Pod torn down → Kyverno deletes its per-resource PolicyReport. The
	// informer delivers the final object body on the DELETED event.
	f.Publish(k8scache.Event{
		Cluster: "acme",
		Kind:    "policyreport",
		Type:    k8scache.EventDeleted,
		Object:  report,
		At:      time.Now(),
	})

	// #5352 — the subject AND the gauge series must both be pruned.
	waitFor(t, 1*time.Second, func() bool {
		_, present := c.model.Subject(subject)
		return !present
	})
	// The watch changes the read model first and drops the series after it.
	t.Logf("a wait that ends here without success is the #5352 regression: the gauge series for %q is still present after the PolicyReport delete, the leak is back", key)
	waitFor(t, 1*time.Second, func() bool { return !complianceScoreSeriesExists(key) })
}

// ── HTTP endpoint coverage ───────────────────────────────────────────────

func TestCompliance_ScorecardEndpoint(t *testing.T) {
	h, _, _, f := newComplianceTestRig(t)
	publishModel(f, k8scache.EventAdded, testComplianceModel(kyverno("probes-present", "flux-managed"), 1))

	// Seed a Deployment + PolicyReport.
	publishToFactory(f, "deployment", &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "apps/v1",
		"kind":       "Deployment",
		"metadata": map[string]any{
			"namespace": "ns1",
			"name":      "web",
			"labels": map[string]any{
				"catalyst.openova.io/application":  "web",
				"catalyst.openova.io/environment":  "acme-prod",
				"catalyst.openova.io/organization": "acme",
			},
		},
	}})
	publishToFactory(f, "policyreport", mkPolicyReport("ns1", "web-pr", []map[string]any{
		{"policy": "probes-present", "rule": "probes-present", "result": "pass",
			"resources": []any{map[string]any{"kind": "Deployment", "namespace": "ns1", "name": "web"}}},
		{"policy": "flux-managed", "rule": "flux-managed", "result": "pass",
			"resources": []any{map[string]any{"kind": "Deployment", "namespace": "ns1", "name": "web"}}},
	}))
	waitFor(t, 1*time.Second, func() bool {
		c := h.ComplianceHandler()
		return len(c.rollups("acme")) > 0
	})

	r := chi.NewRouter()
	r.Get("/api/v1/sovereigns/{id}/compliance/scorecard", h.HandleComplianceScorecard)
	req := httptest.NewRequest(http.MethodGet, "/api/v1/sovereigns/acme/compliance/scorecard", nil)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("scorecard: %d body=%s", rec.Code, rec.Body.String())
	}
	var resp ScorecardResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp.Sovereign.Total == nil || *resp.Sovereign.Total != 100 {
		t.Fatalf("sovereign rollup: want 100, got %+v", resp.Sovereign)
	}
	if len(resp.Applications) != 1 || resp.Applications[0].ID != "web" {
		t.Fatalf("applications: %+v", resp.Applications)
	}
}

func TestCompliance_PoliciesEndpoint(t *testing.T) {
	h, _, _, f := newComplianceTestRig(t)
	publishModel(f, k8scache.EventAdded, testComplianceModel(kyverno("flux-managed"), 1))
	publishToFactory(f, "clusterpolicy", mkClusterPolicy("flux-managed", "Enforce", ""))
	publishToFactory(f, "deployment", &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "apps/v1", "kind": "Deployment",
		"metadata": map[string]any{
			"namespace": "ns1", "name": "web",
			"labels": map[string]any{
				"catalyst.openova.io/application": "web",
				"catalyst.openova.io/environment": "acme-prod",
			},
		},
	}})
	publishToFactory(f, "policyreport", mkPolicyReport("ns1", "web-pr", []map[string]any{
		{"policy": "flux-managed", "rule": "flux-managed", "result": "fail",
			"resources": []any{map[string]any{"kind": "Deployment", "namespace": "ns1", "name": "web"}}},
	}))
	waitFor(t, 1*time.Second, func() bool {
		// Weight 1: every check of the test model weighs 1.
		for _, p := range h.ComplianceHandler().policiesFor(context.Background(), "acme") {
			if p.Name == "flux-managed" && p.Violations == 1 && p.Mode == "enforcing" && p.Weight == 1 {
				return true
			}
		}
		return false
	})

	r := chi.NewRouter()
	r.Get("/api/v1/sovereigns/{id}/compliance/policies", h.HandleCompliancePolicies)
	req := httptest.NewRequest(http.MethodGet, "/api/v1/sovereigns/acme/compliance/policies", nil)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("policies: %d %s", rec.Code, rec.Body.String())
	}
	var resp struct {
		Items []PolicyView `json:"items"`
		Count int          `json:"count"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &resp)
	gotFlux := false
	for _, p := range resp.Items {
		if p.Name == "flux-managed" {
			gotFlux = true
			if p.Violations != 1 {
				t.Errorf("flux-managed violations: want 1, got %d", p.Violations)
			}
			if p.Mode != "enforcing" {
				t.Errorf("flux-managed mode: want enforcing, got %s", p.Mode)
			}
		}
	}
	if !gotFlux {
		t.Fatalf("flux-managed missing from policies: %+v", resp.Items)
	}
}

func TestCompliance_ViolationsPagination(t *testing.T) {
	h, _, _, f := newComplianceTestRig(t)
	publishModel(f, k8scache.EventAdded, testComplianceModel(kyverno("a", "b", "c"), 1))
	publishToFactory(f, "deployment", &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "apps/v1", "kind": "Deployment",
		"metadata": map[string]any{
			"namespace": "ns1", "name": "web",
			"labels": map[string]any{"catalyst.openova.io/application": "web"},
		},
	}})
	// 3 failures.
	for _, p := range []string{"a", "b", "c"} {
		publishToFactory(f, "policyreport", mkPolicyReport("ns1", "pr-"+p, []map[string]any{
			{"policy": p, "rule": p, "result": "fail",
				"resources": []any{map[string]any{"kind": "Deployment", "namespace": "ns1", "name": "web"}}},
		}))
	}
	waitFor(t, 1*time.Second, func() bool {
		return len(h.ComplianceHandler().violationsFor("acme", "web", "")) == 3
	})

	r := chi.NewRouter()
	r.Get("/api/v1/sovereigns/{id}/compliance/violations", h.HandleComplianceViolations)
	req := httptest.NewRequest(http.MethodGet, "/api/v1/sovereigns/acme/compliance/violations?app=web&limit=2&offset=0", nil)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("violations: %d %s", rec.Code, rec.Body.String())
	}
	var resp struct {
		Items  []Violation `json:"items"`
		Total  int         `json:"total"`
		Offset int         `json:"offset"`
		Limit  int         `json:"limit"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &resp)
	if resp.Total != 3 || resp.Limit != 2 || len(resp.Items) != 2 {
		t.Fatalf("page1: total=%d limit=%d items=%d", resp.Total, resp.Limit, len(resp.Items))
	}
}

// TestCompliance_ResourceFindings — #4085 per-resource Compliance tab.
//
// GET /compliance/resource?kind&ns&name returns the resource's OWN
// per-policy findings (pass/fail/skip) joined with ClusterPolicy
// metadata (severity/category) so the resource detail view can render
// its own table instead of bouncing to the sovereign-wide dashboard.
func TestCompliance_ResourceFindings(t *testing.T) {
	h, _, _, f := newComplianceTestRig(t)
	publishModel(f, k8scache.EventAdded, testComplianceModel(kyverno("disallow-privileged-containers", "require-run-as-nonroot"), 1))

	// ClusterPolicy metadata so findings carry severity/category.
	publishToFactory(f, "clusterpolicy", &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "kyverno.io/v1", "kind": "ClusterPolicy",
		"metadata": map[string]any{
			"name": "disallow-privileged-containers",
			"annotations": map[string]any{
				"policies.kyverno.io/severity": "high",
				"policies.kyverno.io/category": "Pod Security Standards",
			},
		},
		"spec": map[string]any{"rules": []any{map[string]any{"name": "privileged"}}},
	}})
	publishToFactory(f, "deployment", &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "apps/v1", "kind": "Deployment",
		"metadata": map[string]any{
			"namespace": "ns1", "name": "web",
			"labels": map[string]any{"catalyst.openova.io/application": "web"},
		},
	}})
	// One fail + one pass for this resource.
	publishToFactory(f, "policyreport", mkPolicyReport("ns1", "pr-fail", []map[string]any{
		{"policy": "disallow-privileged-containers", "rule": "privileged", "result": "fail",
			"message":   "container runs privileged",
			"resources": []any{map[string]any{"kind": "Deployment", "namespace": "ns1", "name": "web"}}},
	}))
	publishToFactory(f, "policyreport", mkPolicyReport("ns1", "pr-pass", []map[string]any{
		{"policy": "require-run-as-nonroot", "rule": "nonroot", "result": "pass",
			"resources": []any{map[string]any{"kind": "Deployment", "namespace": "ns1", "name": "web"}}},
	}))
	// Wait for the state the assertions below read: BOTH reports
	// ingested. The watch goroutine handles events one at a time in
	// publish order, so pr-pass being in means the ClusterPolicy, the
	// Deployment and pr-fail are in too. Found alone turns true as soon
	// as pr-fail is stored, while pr-pass may still be queued: the test
	// then read one finding now and then (CI 2026-11-20, "expected 2
	// findings, got 1").
	waitFor(t, 1*time.Second, func() bool {
		return len(h.ComplianceHandler().resourceComplianceFor("acme", "Deployment", "ns1", "web").Findings) == 2
	})

	r := chi.NewRouter()
	r.Get("/api/v1/sovereigns/{id}/compliance/resource", h.HandleComplianceResource)
	req := httptest.NewRequest(http.MethodGet,
		"/api/v1/sovereigns/acme/compliance/resource?kind=Deployment&ns=ns1&name=web", nil)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("resource: %d %s", rec.Code, rec.Body.String())
	}
	var resp ResourceComplianceResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if !resp.Found {
		t.Fatalf("expected found=true, body=%s", rec.Body.String())
	}
	if len(resp.Findings) != 2 {
		t.Fatalf("expected 2 findings, got %d: %+v", len(resp.Findings), resp.Findings)
	}
	// Fail row sorts first (most actionable) and carries the joined
	// ClusterPolicy severity/category metadata.
	first := resp.Findings[0]
	if first.Result != "fail" {
		t.Fatalf("expected fail row first, got %q", first.Result)
	}
	if first.Policy != "disallow-privileged-containers" || first.Severity != "high" || first.Category != "Pod Security Standards" {
		t.Fatalf("fail row missing metadata: %+v", first)
	}
	if first.Message != "container runs privileged" {
		t.Fatalf("fail row missing message: %+v", first)
	}
	if resp.Violations != 1 {
		t.Fatalf("expected 1 violation, got %d", resp.Violations)
	}

	// Unknown resource → found=false + empty (non-nil) findings.
	req2 := httptest.NewRequest(http.MethodGet,
		"/api/v1/sovereigns/acme/compliance/resource?kind=Deployment&ns=ns1&name=nope", nil)
	rec2 := httptest.NewRecorder()
	r.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusOK {
		t.Fatalf("unknown resource: %d %s", rec2.Code, rec2.Body.String())
	}
	var resp2 ResourceComplianceResponse
	_ = json.Unmarshal(rec2.Body.Bytes(), &resp2)
	if resp2.Found {
		t.Fatalf("expected found=false for unknown resource")
	}
	if resp2.Findings == nil {
		t.Fatalf("findings must be non-nil ([]), got nil")
	}

	// Missing required params → 400.
	req3 := httptest.NewRequest(http.MethodGet,
		"/api/v1/sovereigns/acme/compliance/resource?kind=Deployment", nil)
	rec3 := httptest.NewRecorder()
	r.ServeHTTP(rec3, req3)
	if rec3.Code != http.StatusBadRequest {
		t.Fatalf("missing name: expected 400, got %d", rec3.Code)
	}
}

// TestCompliance_SovereignAlertCount — slice Z2 follow-up.
//
// SovereignAlertCount returns len(violationsFor(clusterID, "", "")). When
// no violations have been ingested it returns 0; on N failing
// (resource, policy) pairs it returns N. Nil receiver returns 0
// (catalyst-api Pods running without compliance wired keep the
// dashboard green).
func TestCompliance_SovereignAlertCount(t *testing.T) {
	h, _, _, f := newComplianceTestRig(t)
	publishModel(f, k8scache.EventAdded, testComplianceModel(kyverno("alpha", "bravo", "charlie"), 1))

	// Pre-violation: zero alerts.
	if got := h.ComplianceHandler().SovereignAlertCount("acme"); got != 0 {
		t.Fatalf("pre-violation alerts: got %d want 0", got)
	}

	publishToFactory(f, "deployment", &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "apps/v1", "kind": "Deployment",
		"metadata": map[string]any{
			"namespace": "ns1", "name": "web",
			"labels": map[string]any{"catalyst.openova.io/application": "web"},
		},
	}})
	for _, p := range []string{"alpha", "bravo", "charlie"} {
		publishToFactory(f, "policyreport", mkPolicyReport("ns1", "pr-"+p, []map[string]any{
			{"policy": p, "rule": p, "result": "fail",
				"resources": []any{map[string]any{"kind": "Deployment", "namespace": "ns1", "name": "web"}}},
		}))
	}
	waitFor(t, 1*time.Second, func() bool {
		return h.ComplianceHandler().SovereignAlertCount("acme") == 3
	})
	if got := h.ComplianceHandler().SovereignAlertCount("acme"); got != 3 {
		t.Fatalf("post-violation alerts: got %d want 3", got)
	}
	// Unknown cluster → 0 (no violations indexed).
	if got := h.ComplianceHandler().SovereignAlertCount("unknown"); got != 0 {
		t.Fatalf("unknown-cluster alerts: got %d want 0", got)
	}
}

// TestCompliance_SovereignAlertCount_NilReceiver — guards the
// nil-tolerant contract documented on SovereignAlertCount.
func TestCompliance_SovereignAlertCount_NilReceiver(t *testing.T) {
	t.Parallel()
	var c *ComplianceHandler
	if got := c.SovereignAlertCount("any"); got != 0 {
		t.Fatalf("nil-receiver alerts: got %d want 0", got)
	}
}

// TestCompliance_StreamSendsChangeFrames: a report sends, once its window
// ends, a change frame of kind finding that names the workload it judged.
func TestCompliance_StreamSendsChangeFrames(t *testing.T) {
	_, c, _, f := newComplianceTestRig(t)
	publishModel(f, k8scache.EventAdded, testComplianceModel(kyverno("p"), 1))
	ch, unsub := c.stream.Subscribe("acme")
	defer unsub()
	publishToFactory(f, "policyreport", mkPolicyReport("ns1", "x", []map[string]any{
		{"policy": "p", "rule": "p", "result": "fail",
			"resources": []any{map[string]any{"kind": "Deployment", "namespace": "ns1", "name": "x"}}},
	}))
	deadline := time.After(2 * time.Second)
	for {
		select {
		case fr := <-ch:
			data := string(fr.Data)
			if fr.Event != compliance.EventChange || !strings.Contains(data, `{"scope":"workload","id":"acme/ns1/Deployment/x"}`) {
				continue
			}
			if !strings.Contains(data, `"kinds":["finding"]`) || !strings.Contains(data, `{"scope":"namespace","id":"acme/ns1"}`) {
				t.Fatalf("change frame %s: want kind finding and the namespace acme/ns1", data)
			}
			return
		case <-deadline:
			t.Fatal("no change frame named the workload acme/ns1/Deployment/x within 2s")
		}
	}
}

func TestCompliance_HandlerNilReturns503(t *testing.T) {
	h := NewWithPDM(quietComplianceLogger(), &fakePDM{})
	r := chi.NewRouter()
	r.Get("/api/v1/sovereigns/{id}/compliance/scorecard", h.HandleComplianceScorecard)
	req := httptest.NewRequest(http.MethodGet, "/api/v1/sovereigns/acme/compliance/scorecard", nil)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status: %d, want 503", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "compliance handler not wired") {
		t.Fatalf("body: %s", rec.Body.String())
	}
}

func TestCompliance_KyvernoResourceFor_PerResultPreference(t *testing.T) {
	r := mkPolicyReport("ns", "pr", []map[string]any{
		{
			"policy": "p", "result": "pass",
			"resources": []any{map[string]any{"kind": "Pod", "namespace": "ns", "name": "alpha"}},
		},
	})
	results, _, _ := unstructured.NestedSlice(r.Object, "results")
	rmap := results[0].(map[string]any)
	kind, ns, name := adapters.ResourceFor(r, rmap)
	if kind != "Pod" || ns != "ns" || name != "alpha" {
		t.Fatalf("per-result extraction: kind=%s ns=%s name=%s", kind, ns, name)
	}
}

func TestCompliance_KyvernoResourceFor_FallbackScope(t *testing.T) {
	r := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "wgpolicyk8s.io/v1alpha2",
		"kind":       "PolicyReport",
		"metadata":   map[string]any{"namespace": "ns", "name": "pr"},
		"scope": map[string]any{
			"kind": "Pod", "namespace": "ns", "name": "beta",
		},
		"results": []any{
			map[string]any{"policy": "p", "result": "pass"}, // no per-result resources
		},
	}}
	results, _, _ := unstructured.NestedSlice(r.Object, "results")
	rmap := results[0].(map[string]any)
	kind, ns, name := adapters.ResourceFor(r, rmap)
	if kind != "Pod" || ns != "ns" || name != "beta" {
		t.Fatalf("scope fallback: kind=%s ns=%s name=%s", kind, ns, name)
	}
}

func TestCompliance_ResourceKey(t *testing.T) {
	if k := resourceKey("Deployment", "ns1", "billing"); k != "deployment/ns1/billing" {
		t.Fatalf("resourceKey: %s", k)
	}
}

func TestCompliance_LabelOr(t *testing.T) {
	lbls := map[string]string{"a": "", "b": "ok", "c": "no"}
	if got := labelOr(lbls, "a", "b", "c"); got != "ok" {
		t.Fatalf("labelOr: want ok, got %s", got)
	}
	if got := labelOr(lbls, "z"); got != "" {
		t.Fatalf("labelOr missing: %s", got)
	}
}

// TestHandleComplianceStream_ConnectedAtOnceWithoutASnapshot asserts the SSE
// /compliance/stream endpoint answers at once with its connected comment,
// which names the cluster, and sends no snapshot frame: on a quiet cluster the
// next line is the ping comment of the heartbeat, with no data line before it
// (CMP-053). The comment, flushed at once, keeps the fix of qa-loop iter-1
// TC-030: a probe of a quiet cluster no longer waits a heartbeat for a byte.
func TestHandleComplianceStream_ConnectedAtOnceWithoutASnapshot(t *testing.T) {
	h, _, _, _ := newComplianceTestRig(t)

	r := chi.NewRouter()
	compliance.Register(r, h.CompliancePosture())
	srv := httptest.NewServer(r)
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second) // a line that never comes fails the read, not the run
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"/api/v1/sovereigns/acme/compliance/stream", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status: %d", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/event-stream") {
		t.Fatalf("content-type: %q", ct)
	}

	br := bufio.NewReader(resp.Body)
	var got []string // the lines that are not empty, up to the first ping
	for len(got) == 0 || !strings.HasPrefix(got[len(got)-1], ": ping ") {
		line, err := br.ReadString('\n')
		if err != nil {
			t.Fatalf("read: %v after the lines %q", err, got)
		}
		if line = strings.TrimSuffix(line, "\n"); line != "" {
			got = append(got, line)
		}
	}
	if len(got) != 2 || got[0] != ": connected cluster=acme" {
		t.Fatalf("a quiet stream wrote %q up to its first ping; want only the comment \": connected cluster=acme\" before it", got)
	}
}

// ── qa-loop iter-1 prov #8 Fix #97 — handler shape regression tests ──

// TestCompliance_ScorecardEchoesRegion verifies the scorecard endpoint
// echoes the `?region=` query param back into the response body so a
// multi-region consumer (TC-050) can confirm the requested scope without
// re-parsing the URL.
func TestCompliance_ScorecardEchoesRegion(t *testing.T) {
	h, _, _, _ := newComplianceTestRig(t)
	r := chi.NewRouter()
	r.Get("/api/v1/sovereigns/{id}/compliance/scorecard", h.HandleComplianceScorecard)
	req := httptest.NewRequest(http.MethodGet,
		"/api/v1/sovereigns/acme/compliance/scorecard?region=hz-hel-rtz-prod", nil)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("scorecard: %d %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if !strings.Contains(body, "hz-hel-rtz-prod") {
		t.Fatalf("scorecard body must echo region; got %s", body)
	}
}

// TestCompliance_WithoutAReportNothingIsMeasured — no report was read: the
// scorecard names the Sovereign and gives neither a score nor an update time
// nor a region, and one resource has no update time either.
func TestCompliance_WithoutAReportNothingIsMeasured(t *testing.T) {
	t.Setenv("CATALYST_CONFIGURED_REGIONS", "region-a,region-b")
	h, _, _, _ := newComplianceTestRig(t)
	r := chi.NewRouter()
	r.Get("/api/v1/sovereigns/{id}/compliance/scorecard", h.HandleComplianceScorecard)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/sovereigns/acme/compliance/scorecard?region=region-a", nil))
	var doc map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &doc); err != nil || rec.Code != http.StatusOK {
		t.Fatalf("scorecard: %d %s %v", rec.Code, rec.Body.String(), err)
	}
	sov, _ := doc["sovereign"].(map[string]any)
	if sov["scope"] != "sovereign" || sov["id"] != "acme" {
		t.Fatalf("the Sovereign must be named: %s", rec.Body.String())
	}
	for _, key := range []string{"score", "total", "updatedAt"} {
		if v, ok := sov[key]; ok {
			t.Errorf("sovereign.%s = %v without any report, want it absent", key, v)
		}
	}
	if v, ok := doc["regions"]; ok {
		t.Errorf("regions = %v: configured regions are not observed ones", v)
	}
	if doc["regionMeasured"] != false {
		t.Errorf("regionMeasured = %v, want false: no report carries a region", doc["regionMeasured"])
	}
	raw, err := json.Marshal(h.ComplianceHandler().resourceComplianceFor("acme", "Deployment", "ns1", "web"))
	if err != nil || strings.Contains(string(raw), "updatedAt") {
		t.Errorf("a resource no report judged has no update time: %s %v", raw, err)
	}
}

// TestCompliance_ModeWithoutAPolicyObjectIsUnknown — a check of the model
// whose policy object was not read has no known mode.
func TestCompliance_ModeWithoutAPolicyObjectIsUnknown(t *testing.T) {
	h, _, _, f := newComplianceTestRig(t)
	publishModel(f, k8scache.EventAdded, testComplianceModel(kyverno("flux-managed"), 1))
	var got []PolicyView
	waitFor(t, time.Second, func() bool {
		got = h.ComplianceHandler().policiesFor(context.Background(), "acme")
		return len(got) == 1
	})
	if got[0].Mode != "unknown" {
		t.Fatalf("mode = %q without a policy object, want unknown", got[0].Mode)
	}
}

// mkClusterPolicy builds a legacy Kyverno ClusterPolicy event payload.
// action is spec.validationFailureAction ("" leaves it out); ruleAction
// is validate.failureAction of its one rule ("" leaves it out).
func mkClusterPolicy(name, action, ruleAction string) *unstructured.Unstructured {
	rule := map[string]any{"name": name + "-rule"}
	if ruleAction != "" {
		rule["validate"] = map[string]any{"failureAction": ruleAction}
	}
	spec := map[string]any{"rules": []any{rule}}
	if action != "" {
		spec["validationFailureAction"] = action
	}
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "kyverno.io/v1", "kind": "ClusterPolicy",
		"metadata": map[string]any{
			"name":        name,
			"annotations": map[string]any{"policies.kyverno.io/severity": "medium"},
		},
		"spec": spec,
	}}
}

// mkValidatingPolicy builds a ValidatingPolicy of group policies.kyverno.io
// with the given validationActions.
func mkValidatingPolicy(name string, actions ...any) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "policies.kyverno.io/v1", "kind": "ValidatingPolicy",
		"metadata": map[string]any{
			"name":        name,
			"annotations": map[string]any{"policies.kyverno.io/severity": "high"},
		},
		"spec": map[string]any{"validationActions": actions},
	}}
}

// TestCompliance_PolicyModeOfTheNewKinds — a ValidatingPolicy is listed with
// the mode of its validationActions, and a policy rewritten in place (CMP-062:
// same name, the legacy ClusterPolicy deleted and a ValidatingPolicy created
// by one Helm upgrade, in either order) stays listed with the mode of the
// object the engine has: the ClusterPolicy while it exists, then the
// ValidatingPolicy. It leaves the list only when neither exists.
func TestCompliance_PolicyModeOfTheNewKinds(t *testing.T) {
	h, _, _, f := newComplianceTestRig(t)
	modes := func() map[string]string {
		out := map[string]string{}
		for _, p := range h.ComplianceHandler().policiesFor(context.Background(), "acme") {
			out[p.Name] = p.Mode + "/" + p.Severity
		}
		return out
	}
	deleted := func(kind string, obj *unstructured.Unstructured) {
		f.Publish(k8scache.Event{Cluster: "acme", Kind: kind, Type: k8scache.EventDeleted, Object: obj, At: time.Now()})
	}

	publishToFactory(f, k8scache.KindValidatingPolicy, mkValidatingPolicy("new-enforced", "Deny"))
	publishToFactory(f, k8scache.KindValidatingPolicy, mkValidatingPolicy("new-audited", "Audit"))
	waitFor(t, 1*time.Second, func() bool { return len(modes()) == 2 })
	if got := modes(); got["new-enforced"] != "enforcing/high" || got["new-audited"] != "permissive/high" {
		t.Fatalf("ValidatingPolicy modes: want new-enforced enforcing/high and new-audited permissive/high, got %v", got)
	}

	// Order 1: the new object first, then the legacy object is deleted.
	publishToFactory(f, "clusterpolicy", mkClusterPolicy("moved-a", "Audit", ""))
	waitFor(t, 1*time.Second, func() bool { return modes()["moved-a"] == "permissive/medium" })
	publishToFactory(f, k8scache.KindValidatingPolicy, mkValidatingPolicy("moved-a", "Deny"))
	deleted("clusterpolicy", mkClusterPolicy("moved-a", "Audit", ""))
	waitFor(t, 1*time.Second, func() bool { return modes()["moved-a"] == "enforcing/high" })

	// Order 2: the legacy object is deleted first, then the new object comes.
	publishToFactory(f, "clusterpolicy", mkClusterPolicy("moved-b", "Enforce", ""))
	waitFor(t, 1*time.Second, func() bool { return modes()["moved-b"] == "enforcing/medium" })
	deleted("clusterpolicy", mkClusterPolicy("moved-b", "Enforce", ""))
	waitFor(t, 1*time.Second, func() bool { _, ok := modes()["moved-b"]; return !ok })
	publishToFactory(f, k8scache.KindValidatingPolicy, mkValidatingPolicy("moved-b", "Audit"))
	waitFor(t, 1*time.Second, func() bool { return modes()["moved-b"] == "permissive/high" })

	// The last object of a name gone: the name leaves the list.
	deleted(k8scache.KindValidatingPolicy, mkValidatingPolicy("moved-a", "Deny"))
	waitFor(t, 1*time.Second, func() bool { _, ok := modes()["moved-a"]; return !ok })
	if got := modes(); len(got) != 3 || got["moved-b"] != "permissive/high" {
		t.Fatalf("after the deletes: want new-enforced, new-audited and moved-b permissive/high, got %v", got)
	}
}

// TestCompliance_PoliciesModeFollowsEngineObject — each listed policy
// shows the mode of its engine object, and a changed object changes it.
func TestCompliance_PoliciesModeFollowsEngineObject(t *testing.T) {
	h, _, _, f := newComplianceTestRig(t)
	publishModel(f, k8scache.EventAdded, testComplianceModel(kyverno("audited"), 1))
	publishToFactory(f, "clusterpolicy", mkClusterPolicy("enforced", "Enforce", ""))
	publishToFactory(f, "clusterpolicy", mkClusterPolicy("rule-enforced", "Audit", "Enforce"))
	publishToFactory(f, "clusterpolicy", mkClusterPolicy("audited", "Audit", ""))
	publishToFactory(f, "policyreport", mkPolicyReport("ns1", "pr", []map[string]any{
		{"policy": "audited", "rule": "audited-rule", "result": "fail",
			"resources": []any{map[string]any{"kind": "Deployment", "namespace": "ns1", "name": "web"}}},
	}))
	modes := func() map[string]string {
		out := map[string]string{}
		for _, p := range h.ComplianceHandler().policiesFor(context.Background(), "acme") {
			out[p.Name] = p.Mode
		}
		return out
	}
	waitFor(t, 1*time.Second, func() bool { return len(modes()) == 3 })
	want := map[string]string{"enforced": "enforcing", "rule-enforced": "enforcing", "audited": "permissive"}
	for n, m := range want {
		if got := modes()[n]; got != m {
			t.Errorf("%s: want mode %s, got %s", n, m, got)
		}
	}
	publishToFactory(f, "clusterpolicy", mkClusterPolicy("audited", "Enforce", ""))
	waitFor(t, 1*time.Second, func() bool { return modes()["audited"] == "enforcing" })
}

// TestCompliance_PoliciesCarryTheModeView — route R6 adds to each row the mode
// view SetPolicyModes gives for the names it lists (CMP-072).
func TestCompliance_PoliciesCarryTheModeView(t *testing.T) {
	h, _, _, f := newComplianceTestRig(t)
	publishToFactory(f, "clusterpolicy", mkClusterPolicy("probes-present", "Audit", ""))
	waitFor(t, time.Second, func() bool { return len(h.ComplianceHandler().policiesFor(context.Background(), "acme")) == 1 })
	var asked []string
	h.SetPolicyModes(func(_ *http.Request, names []string) map[string]compliance.ModeView {
		asked = names
		return map[string]compliance.ModeView{"probes-present": {ValuesKey: "probesPresent", Regions: []compliance.ModeRegion{{Region: "c2", State: compliance.ModeRequested}}}}
	})
	r, rec := chi.NewRouter(), httptest.NewRecorder()
	r.Get("/api/v1/sovereigns/{id}/compliance/policies", h.HandleCompliancePolicies)
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/sovereigns/acme/compliance/policies", nil))
	if !strings.Contains(rec.Body.String(), `"valuesKey":"probesPresent"`) || !strings.Contains(rec.Body.String(), `"regions":[{"region":"c2","mode":null,"state":"requested"`) || len(asked) != 1 {
		t.Fatalf("R6 without the mode view of probes-present (asked %v): %s", asked, rec.Body.String())
	}
	if tg, ok := h.CompliancePosture().Target(httptest.NewRequest(http.MethodGet, "/", nil)); !ok || tg.ModesIn == nil || tg.ModesIn("acme")["probes-present"] != "audit" {
		t.Fatal("the posture target gives no engine mode by region (ModesIn)")
	}
}

// TestCompliance_SovereignTargetOfTheSnapshot — the target of the daily
// posture snapshot (CMP-131) is the cluster the empty Sovereign id resolves
// to, read through the aggregator's read model; none before it is wired.
func TestCompliance_SovereignTargetOfTheSnapshot(t *testing.T) {
	t.Setenv("SOVEREIGN_FQDN", "t99.omani.works")
	f, err := k8scache.NewFactory(k8scache.Config{Logger: quietComplianceLogger(), Registry: k8scache.NewRegistry(),
		Clusters: []k8scache.ClusterRef{{ID: "sovereign-t99", DynamicClient: dynamicfake.NewSimpleDynamicClient(runtime.NewScheme())}}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(f.Stop)
	h := NewWithPDM(quietComplianceLogger(), &fakePDM{})
	h.SetK8sCache(f, k8scache.NewSARCache(), "X-Forwarded-User")
	if _, ok := h.CompliancePosture().Sovereign(); ok {
		t.Fatal("a snapshot target before the aggregator is wired")
	}
	h.SetComplianceHandler(NewComplianceHandler(ComplianceConfig{}, quietComplianceLogger(), f))
	if tg, ok := h.CompliancePosture().Sovereign(); !ok || tg.Cluster != "sovereign-t99" || tg.Model == nil || tg.Model != h.ComplianceHandler().model {
		t.Fatalf("the snapshot target: %+v, %v; want the cluster sovereign-t99 and the aggregator's read model", tg, ok)
	}
}

// TestCompliance_PoliciesIgnoreBaselineParameter — the policies route has
// no baseline filter: `?baseline=true` lists every policy and the answer
// carries no baseline keys.
func TestCompliance_PoliciesIgnoreBaselineParameter(t *testing.T) {
	h, _, _, f := newComplianceTestRig(t)
	publishModel(f, k8scache.EventAdded, testComplianceModel(kyverno("some-custom-policy"), 1))
	publishToFactory(f, "clusterpolicy", mkClusterPolicy("disallow-privileged-containers", "Enforce", ""))
	publishToFactory(f, "clusterpolicy", mkClusterPolicy("some-custom-policy", "Audit", ""))
	publishToFactory(f, "policyreport", mkPolicyReport("ns1", "pr", []map[string]any{
		{"policy": "some-custom-policy", "rule": "r", "result": "pass",
			"resources": []any{map[string]any{"kind": "Deployment", "namespace": "ns1", "name": "web"}}},
	}))
	waitFor(t, 1*time.Second, func() bool {
		return len(h.ComplianceHandler().policiesFor(context.Background(), "acme")) == 2
	})
	r := chi.NewRouter()
	r.Get("/api/v1/sovereigns/{id}/compliance/policies", h.HandleCompliancePolicies)
	req := httptest.NewRequest(http.MethodGet, "/api/v1/sovereigns/acme/compliance/policies?baseline=true", nil)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("policies: %d %s", rec.Code, rec.Body.String())
	}
	var resp map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if _, ok := resp["baseline"]; ok {
		t.Errorf("the answer must carry no baseline key: %s", rec.Body.String())
	}
	if _, ok := resp["baselineCount"]; ok {
		t.Errorf("the answer must carry no baselineCount key: %s", rec.Body.String())
	}
	if resp["count"] != float64(2) {
		t.Errorf("count: want 2, got %v", resp["count"])
	}
}

// TestCompliance_ScorecardCarriesOnlyMeasuredData — the scorecard names
// only applications the aggregator has seen, whatever the environment of
// the process holds, and has no category block.
func TestCompliance_ScorecardCarriesOnlyMeasuredData(t *testing.T) {
	t.Setenv("CATALYST_QA_APPLICATIONS", "qa-wordpress,qa-wp")
	h, _, _, f := newComplianceTestRig(t)
	publishModel(f, k8scache.EventAdded, testComplianceModel(kyverno("probes-present"), 1))
	publishToFactory(f, "deployment", &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "apps/v1", "kind": "Deployment",
		"metadata": map[string]any{
			"namespace": "ns1", "name": "web",
			"labels": map[string]any{"catalyst.openova.io/application": "web"},
		},
	}})
	publishToFactory(f, "policyreport", mkPolicyReport("ns1", "web-pr", []map[string]any{
		{"policy": "probes-present", "rule": "probes-present", "result": "pass",
			"resources": []any{map[string]any{"kind": "Deployment", "namespace": "ns1", "name": "web"}}},
	}))
	waitFor(t, 1*time.Second, func() bool {
		for _, s := range h.ComplianceHandler().rollups("acme") {
			if s.Scope == "application" && s.ID == "web" {
				return true
			}
		}
		return false
	})
	r := chi.NewRouter()
	r.Get("/api/v1/sovereigns/{id}/compliance/scorecard", h.HandleComplianceScorecard)
	req := httptest.NewRequest(http.MethodGet, "/api/v1/sovereigns/acme/compliance/scorecard", nil)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("scorecard: %d %s", rec.Code, rec.Body.String())
	}
	var resp map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	refs, _ := json.Marshal(resp["appRefs"])
	if string(refs) != `["web"]` {
		t.Errorf("appRefs: want [\"web\"], got %s", refs)
	}
	for _, key := range []string{"categoryScores", "security", "sre", "baseline", "reliability"} {
		if _, ok := resp[key]; ok {
			t.Errorf("the scorecard must carry no %q key: %s", key, rec.Body.String())
		}
	}
	if _, ok := resp["items"]; !ok {
		t.Errorf("the scorecard must carry items: %s", rec.Body.String())
	}
}

// TestCompliance_ViolationsPolicyFilter — `?policy=<name>` keeps the
// violations of that policy, filtered on the server before the page.
func TestCompliance_ViolationsPolicyFilter(t *testing.T) {
	h, _, _, f := newComplianceTestRig(t)
	publishModel(f, k8scache.EventAdded, testComplianceModel(kyverno("a", "b", "c"), 1))
	for _, p := range []string{"a", "b", "c"} {
		publishToFactory(f, "policyreport", mkPolicyReport("ns1", "pr-"+p, []map[string]any{
			{"policy": p, "rule": p, "result": "fail",
				"resources": []any{map[string]any{"kind": "Deployment", "namespace": "ns1", "name": "web"}}},
		}))
	}
	waitFor(t, 1*time.Second, func() bool {
		return len(h.ComplianceHandler().violationsFor("acme", "", "")) == 3
	})
	r := chi.NewRouter()
	r.Get("/api/v1/sovereigns/{id}/compliance/violations", h.HandleComplianceViolations)
	req := httptest.NewRequest(http.MethodGet, "/api/v1/sovereigns/acme/compliance/violations?policy=b&limit=1", nil)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("violations: %d %s", rec.Code, rec.Body.String())
	}
	var resp struct {
		Items []Violation `json:"items"`
		Total int         `json:"total"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp.Total != 1 || len(resp.Items) != 1 || resp.Items[0].Policy != "b" {
		t.Fatalf("policy=b: want one violation of policy b, got total=%d items=%+v", resp.Total, resp.Items)
	}
}

// TestCompliance_PolicyByNameFromCache — the by-name route answers from
// the aggregator: 200 with the engine's mode for a policy the cache
// delivered, 404 for any other name. No cluster client is wired here.
func TestCompliance_PolicyByNameFromCache(t *testing.T) {
	h, _, _, f := newComplianceTestRig(t)
	publishModel(f, k8scache.EventAdded, testComplianceModel(kyverno("require-probes"), 1))
	publishToFactory(f, "clusterpolicy", mkClusterPolicy("require-probes", "Enforce", ""))
	publishToFactory(f, "policyreport", mkPolicyReport("ns1", "pr", []map[string]any{
		{"policy": "require-probes", "rule": "require-probes-rule", "result": "fail",
			"resources": []any{map[string]any{"kind": "Deployment", "namespace": "ns1", "name": "web"}}},
	}))
	// The watch applies the three events in order on one goroutine, and the
	// model alone already lists the name: wait for the report, the last event.
	waitFor(t, 1*time.Second, func() bool {
		return len(h.ComplianceHandler().violationsFor("acme", "", "require-probes")) == 1
	})
	r := chi.NewRouter()
	r.Get("/api/v1/sovereigns/{id}/compliance/policies/{name}", h.HandleCompliancePolicyByName)
	req := httptest.NewRequest(http.MethodGet, "/api/v1/sovereigns/acme/compliance/policies/require-probes", nil)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("by name: %d %s", rec.Code, rec.Body.String())
	}
	var view PolicyView
	if err := json.Unmarshal(rec.Body.Bytes(), &view); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if view.Name != "require-probes" || view.Mode != "enforcing" || view.Violations != 1 || view.Severity != "medium" ||
		len(view.Rules) != 1 || view.Rules[0] != "require-probes-rule" {
		t.Fatalf("by name: unexpected view %+v", view)
	}
	get := func(name string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/sovereigns/acme/compliance/policies/"+name, nil))
		return rec
	}
	var notFound struct {
		Error string `json:"error"`
	}
	if rec2 := get("unknown"); rec2.Code != http.StatusNotFound ||
		json.Unmarshal(rec2.Body.Bytes(), &notFound) != nil || notFound.Error != "policy not found" {
		t.Fatalf("unknown name: want 404 policy not found, got %d %s", rec2.Code, rec2.Body.String())
	}

	// A policy the engine removes leaves the route and the list.
	publishToFactory(f, "clusterpolicy", mkClusterPolicy("removed-later", "Enforce", ""))
	waitFor(t, 1*time.Second, func() bool { return get("removed-later").Code == http.StatusOK })
	f.Publish(k8scache.Event{Cluster: "acme", Kind: "clusterpolicy", Type: k8scache.EventDeleted,
		Object: mkClusterPolicy("removed-later", "Enforce", ""), At: time.Now()})
	waitFor(t, 1*time.Second, func() bool { return get("removed-later").Code == http.StatusNotFound })
	for _, p := range h.ComplianceHandler().policiesFor(context.Background(), "acme") {
		if p.Name == "removed-later" {
			t.Fatalf("a deleted policy is still listed: %+v", p)
		}
	}

	// Without the aggregator the route answers 503.
	bare := chi.NewRouter()
	bare.Get("/api/v1/sovereigns/{id}/compliance/policies/{name}", NewWithPDM(quietComplianceLogger(), &fakePDM{}).HandleCompliancePolicyByName)
	rec3 := httptest.NewRecorder()
	bare.ServeHTTP(rec3, httptest.NewRequest(http.MethodGet, "/api/v1/sovereigns/acme/compliance/policies/require-probes", nil))
	if rec3.Code != http.StatusServiceUnavailable {
		t.Fatalf("no aggregator: want 503, got %d %s", rec3.Code, rec3.Body.String())
	}
}

// TestCompliance_PolicyRoutesReadNoClusterPerRequest — the list and the
// by-name route answer from the read model and the policy objects the
// aggregator keeps: a policy object lists before the cluster has any
// report, and a check takes its weight from the model (1 for every check of
// the test model) with no read of a cluster.
func TestCompliance_PolicyRoutesReadNoClusterPerRequest(t *testing.T) {
	c := NewComplianceHandler(ComplianceConfig{}, quietComplianceLogger(), nil)
	loadTestModel(t, c, "acme", kyverno("weighted"))
	c.policyMetaByName["acme"] = map[string]policyMeta{"only-object": {mode: "enforce"}}
	h := NewWithPDM(quietComplianceLogger(), &fakePDM{})
	h.SetComplianceHandler(c)
	r := chi.NewRouter()
	r.Get("/api/v1/sovereigns/{id}/compliance/policies", h.HandleCompliancePolicies)
	r.Get("/api/v1/sovereigns/{id}/compliance/policies/{name}", h.HandleCompliancePolicyByName)
	get := func(path string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/sovereigns/acme/compliance/policies"+path, nil))
		return rec
	}
	if rec := get("/only-object"); rec.Code != http.StatusOK {
		t.Fatalf("a policy object with no report yet: want 200, got %d %s", rec.Code, rec.Body.String())
	}
	c.model.Apply(k8scache.Event{Cluster: "acme", Kind: "policyreport", Type: k8scache.EventAdded,
		Object: mkPolicyReport("ns1", "pr", []map[string]any{
			{"policy": "weighted", "rule": "r", "result": "fail",
				"resources": []any{map[string]any{"kind": "Deployment", "namespace": "ns1", "name": "web"}}},
		})})
	rec := get("/weighted")
	var view PolicyView
	if err := json.Unmarshal(rec.Body.Bytes(), &view); err != nil || rec.Code != http.StatusOK {
		t.Fatalf("by name: %d %s %v", rec.Code, rec.Body.String(), err)
	}
	if view.Weight != 1 || view.Violations != 1 || view.Source != "kyverno" {
		t.Fatalf("by name: want weight 1, 1 violation, source kyverno, got %+v", view)
	}
	if rec := get(""); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"count":2`) {
		t.Fatalf("list: want 2 rows, got %d %s", rec.Code, rec.Body.String())
	}
}

// TestCompliance_PolicyObjectsPerCluster — one process watches several
// clusters: each cluster's routes show the mode of its own engine object,
// a delete in one cluster leaves the other untouched, and a cluster with
// no object and no report lists nothing.
func TestCompliance_PolicyObjectsPerCluster(t *testing.T) {
	h, _, _, f := newComplianceTestRig(t)
	publish := func(cluster string, typ k8scache.EventType, obj *unstructured.Unstructured) {
		f.Publish(k8scache.Event{Cluster: cluster, Kind: "clusterpolicy", Type: typ, Object: obj, At: time.Now()})
	}
	modes := func(cluster string) map[string]string {
		out := map[string]string{}
		for _, p := range h.ComplianceHandler().policiesFor(context.Background(), cluster) {
			out[p.Name] = p.Mode
		}
		return out
	}
	publish("acme", k8scache.EventAdded, mkClusterPolicy("x", "Enforce", ""))
	publish("beta", k8scache.EventAdded, mkClusterPolicy("x", "Audit", ""))
	publish("beta", k8scache.EventAdded, mkClusterPolicy("beta-only", "Audit", ""))
	waitFor(t, 1*time.Second, func() bool { return len(modes("beta")) == 2 && len(modes("acme")) == 1 })
	if got := modes("acme")["x"]; got != "enforcing" {
		t.Fatalf("acme x: want enforcing (its own object), got %q", got)
	}
	if got := modes("beta")["x"]; got != "permissive" {
		t.Fatalf("beta x: want permissive (its own object), got %q", got)
	}
	if _, ok := modes("acme")["beta-only"]; ok {
		t.Fatalf("acme lists the policy of cluster beta: %v", modes("acme"))
	}
	if got := modes("unknown-id"); len(got) != 0 {
		t.Fatalf("a cluster with no object and no report: want no policy, got %v", got)
	}
	r := chi.NewRouter()
	r.Get("/api/v1/sovereigns/{id}/compliance/policies/{name}", h.HandleCompliancePolicyByName)
	get := func(cluster string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/sovereigns/"+cluster+"/compliance/policies/x", nil))
		return rec
	}
	publish("beta", k8scache.EventDeleted, mkClusterPolicy("x", "Audit", ""))
	waitFor(t, 1*time.Second, func() bool { return get("beta").Code == http.StatusNotFound })
	rec := get("acme")
	var view PolicyView
	if err := json.Unmarshal(rec.Body.Bytes(), &view); err != nil || rec.Code != http.StatusOK || view.Mode != "enforcing" {
		t.Fatalf("acme x after beta deleted it: want 200 enforcing, got %d %s", rec.Code, rec.Body.String())
	}
}

// ── Golden scorecard (CMP-032) ───────────────────────────────────────────

// goldenObj builds a fixture object; ownerKind and ownerName name its controller.
func goldenObj(apiVersion, kind, ns, name string, lbls map[string]any, ownerKind, ownerName string) *unstructured.Unstructured {
	meta := map[string]any{"namespace": ns, "name": name}
	if lbls != nil {
		meta["labels"] = lbls
	}
	if ownerKind != "" {
		meta["ownerReferences"] = []any{map[string]any{"apiVersion": "apps/v1", "kind": ownerKind, "name": ownerName, "uid": "uid-" + ownerName, "controller": true}}
	}
	return &unstructured.Unstructured{Object: map[string]any{"apiVersion": apiVersion, "kind": kind, "metadata": meta}}
}

// goldenResult is one result of a fixture report.
func goldenResult(policy, rule, result, source, kind, ns, name string) map[string]any {
	r := map[string]any{"policy": policy, "rule": rule, "result": result, "message": policy + " " + result,
		"resources": []any{map[string]any{"kind": kind, "namespace": ns, "name": name}}}
	if source != "" {
		r["source"] = source
	}
	return r
}

type goldenEvent struct {
	kind string
	obj  *unstructured.Unstructured
}

// goldenEvents: a Deployment with its ReplicaSet and Pod, a StatefulSet,
// reports on the Deployment and on its Pod (the engine reports both), a
// synthetic evaluator report, a result of another producer, and a sentinel
// published last.
func goldenEvents() []goldenEvent {
	app := func(a string) map[string]any {
		return map[string]any{"catalyst.openova.io/application": a, "catalyst.openova.io/environment": "acme-prod", "catalyst.openova.io/organization": "acme"}
	}
	pr := func(ns, name string, rs ...map[string]any) goldenEvent {
		return goldenEvent{"policyreport", mkPolicyReport(ns, name, rs)}
	}
	return []goldenEvent{
		{"deployment", goldenObj("apps/v1", "Deployment", "ns1", "web", app("web"), "", "")},
		{"replicaset", goldenObj("apps/v1", "ReplicaSet", "ns1", "web-7d9", app("web"), "Deployment", "web")},
		{"pod", goldenObj("v1", "Pod", "ns1", "web-7d9-abc", app("web"), "ReplicaSet", "web-7d9")},
		{"statefulset", goldenObj("apps/v1", "StatefulSet", "ns2", "db", app("db"), "", "")},
		pr("ns1", "web-deploy", goldenResult("require-probes", "autogen-probes", "pass", "kyverno", "Deployment", "ns1", "web"),
			goldenResult("disallow-latest-tag", "autogen-latest", "fail", "kyverno", "Deployment", "ns1", "web")),
		pr("ns1", "web-pod", goldenResult("require-probes", "probes", "pass", "kyverno", "Pod", "ns1", "web-7d9-abc"),
			goldenResult("disallow-latest-tag", "latest", "fail", "kyverno", "Pod", "ns1", "web-7d9-abc"),
			goldenResult("require-requests", "requests", "skip", "kyverno", "Pod", "ns1", "web-7d9-abc")),
		pr("ns2", "db-sts", goldenResult("require-probes", "autogen-probes", "fail", "kyverno", "StatefulSet", "ns2", "db"),
			goldenResult("pvc-expand", "expand", "pass", "kyverno", "StatefulSet", "ns2", "db")),
		{k8scache.KindComplianceEvaluator, mkSyntheticReport("flux-managed", "fail", "Deployment", "ns1", "web")},
		pr("ns1", "web-conformance", goldenResult("conformance-tls", "tls", "fail", "catalyst-conformance", "Deployment", "ns1", "web")),
		{"deployment", goldenObj("apps/v1", "Deployment", "ns9", "sentinel", nil, "", "")},
		pr("ns9", "sentinel", goldenResult("require-probes", "probes", "pass", "kyverno", "Deployment", "ns9", "sentinel")),
	}
}

// goldenScorecard feeds the fixture events through the rig and returns the
// scorecard without its time fields, as one line of JSON.
func goldenScorecard(t *testing.T, h *Handler, scores *scoreLog, f *k8scache.Factory) []byte {
	t.Helper()
	for _, e := range goldenEvents() {
		publishToFactory(f, e.kind, e.obj)
	}
	waitFor(t, 2*time.Second, func() bool { _, ok := scores.Get("resource.deployment/ns9/sentinel"); return ok })
	r := chi.NewRouter()
	r.Get("/api/v1/sovereigns/{id}/compliance/scorecard", h.HandleComplianceScorecard)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/sovereigns/acme/compliance/scorecard", nil))
	var doc map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &doc); err != nil || rec.Code != http.StatusOK {
		t.Fatalf("scorecard: %d %s %v", rec.Code, rec.Body.String(), err)
	}
	delete(doc, "generatedAt")
	for _, k := range []string{"applications", "environments", "organizations", "items"} {
		for _, s := range doc[k].([]any) {
			delete(s.(map[string]any), "updatedAt")
		}
	}
	delete(doc["sovereign"].(map[string]any), "updatedAt")
	out, err := json.Marshal(doc)
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	return append(out, '\n')
}

// TestCompliance_PodVerdictJudgedOnItsController — one judge per check: the
// engine reports a check on the Deployment and on its Pod; both count for the
// Deployment, the worst wins, the Pod is no subject of its own, and the
// resource route of the Pod shows its Deployment.
func TestCompliance_PodVerdictJudgedOnItsController(t *testing.T) {
	h, _, scores, f := newComplianceTestRig(t)
	publishModel(f, k8scache.EventAdded, testComplianceModel(kyverno("disallow-latest-tag"), 1))
	lbls := map[string]any{"catalyst.openova.io/application": "web"}
	publishToFactory(f, "deployment", goldenObj("apps/v1", "Deployment", "ns1", "web", lbls, "", ""))
	publishToFactory(f, "replicaset", goldenObj("apps/v1", "ReplicaSet", "ns1", "web-1", lbls, "Deployment", "web"))
	publishToFactory(f, "pod", goldenObj("v1", "Pod", "ns1", "web-1-a", lbls, "ReplicaSet", "web-1"))
	publishToFactory(f, "policyreport", mkPolicyReport("ns1", "deploy", []map[string]any{
		goldenResult("disallow-latest-tag", "autogen", "pass", "", "Deployment", "ns1", "web")}))
	publishToFactory(f, "policyreport", mkPolicyReport("ns1", "pod", []map[string]any{
		goldenResult("disallow-latest-tag", "latest", "fail", "", "Pod", "ns1", "web-1-a")}))
	c := h.ComplianceHandler()
	waitFor(t, 2*time.Second, func() bool { return len(c.violationsFor("acme", "", "")) == 1 })
	if v := c.violationsFor("acme", "", ""); v[0].Resource != "deployment/ns1/web" || v[0].Rule != "latest" || v[0].Application != "web" {
		t.Fatalf("the Pod verdict must count for its Deployment: %+v", v)
	}
	// The absence below says something only once the Pod's report is published:
	// its last score is the sovereign rollup, which falls from 100 to 0.
	waitFor(t, time.Second, func() bool {
		sov, _ := scores.Get("sovereign.acme")
		return strings.Contains(string(sov), `"total":0,`)
	})
	if _, ok := scores.Get("resource.pod/ns1/web-1-a"); ok {
		t.Fatalf("the Pod was published as a subject of its own: %v", scores.Keys())
	}
	if got := c.resourceComplianceFor("acme", "pod", "ns1", "web-1-a"); !got.Found || got.Violations != 1 || len(got.Findings) != 1 {
		t.Fatalf("the resource route of the Pod shows its Deployment: %+v", got)
	}
}

// TestCompliance_GoldenScorecard_CMP032 — the fixture events give the
// committed testdata/golden/cmp-032-after.json; cmp-032-before.json is the
// scorecard of the code before CMP-032. UPDATE_GOLDEN=1 writes the after file.
func TestCompliance_GoldenScorecard_CMP032(t *testing.T) {
	h, _, scores, f := newComplianceTestRig(t)
	publishModel(f, k8scache.EventAdded, testComplianceModel(goldenChecks(), 1))
	got := goldenScorecard(t, h, scores, f)
	const file = "testdata/golden/cmp-032-after.json"
	if os.Getenv("UPDATE_GOLDEN") == "1" {
		if err := os.WriteFile(file, got, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(file)
	if err != nil || string(got) != string(want) {
		t.Fatalf("scorecard differs from %s (%v):\n%s", file, err, got)
	}
	if before, err := os.ReadFile("testdata/golden/cmp-032-before.json"); err != nil || string(before) == string(want) {
		t.Fatalf("the before scorecard must exist and differ from the after one (%v)", err)
	}
}
