// evaluators_test.go — unit tests for the 5 evaluators + the engine.
//
// EPIC-1 (#1096) Slice W2.
//
// Coverage matrix per evaluator:
//
//	hpa     : pass (HPA satisfies floor) + fail (currentReplicas < min)
//	          + skip (no HPA) + skip (Job-owned Pod)
//	otel    : pass (sidecar) + pass (auto-inject + Instrumentation CR)
//	          + fail (no sidecar, no annotation) + fail (annotation but no CR)
//	hubble  : skip (Hubble disabled) + pass (FlowsSeen=true)
//	          + fail (FlowsSeen=false) + warn (Probe error)
//	harbor  : pass (Harbor-prefixed) + pass (allowed-prefix)
//	          + fail (docker.io) + skip (HarborDomain empty)
//	          + skip (no containers)
//	flux    : pass (managed-by label) + pass (HelmRelease ownerRef)
//	          + pass (controller is Flux-owned) + fail (neither)
//
// Engine (CMP-111: events and deadlines, no ticker):
//   - an event emits the evaluator's rows to the Publisher
//   - the subscription is the union of the evaluators' kinds
//   - the cached subjects are evaluated once at start, never swept again
//   - a row's NextChange brings its subject back once, with no event;
//     one in the past sets no deadline
//   - an event of another kind evaluates the subjects it affects
//   - a deleted subject's rows are withdrawn
//
// Plus the EvaluateAll concatenation tests. Rule B: backup_test.go.
package evaluators

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"sync"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
)

// quietLogger discards log output.
func quietLogger() *slog.Logger {
	return slog.New(slog.NewJSONHandler(io.Discard, &slog.HandlerOptions{Level: slog.LevelError}))
}

// fakeSnapshot is an in-memory Snapshot keyed by canonical kind name.
type fakeSnapshot struct {
	by map[string][]*unstructured.Unstructured
}

func (f *fakeSnapshot) List(kind string, _ labels.Selector) ([]*unstructured.Unstructured, error) {
	if f.by == nil {
		return nil, nil
	}
	v, ok := f.by[kind]
	if !ok {
		// Mirror the production Factory.List behaviour — unknown
		// kind returns an error (the evaluator must skip rather
		// than crash).
		return nil, errKindNotRegistered
	}
	return v, nil
}

var errKindNotRegistered = errors.New("kind not registered")

// recorder is a Publisher that captures every emitted (cluster, report) pair.
type recorder struct {
	mu      sync.Mutex
	entries []recordedEntry
}

type recordedEntry struct {
	cluster string
	report  SyntheticReport
}

func (r *recorder) Publish(cluster string, report SyntheticReport) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.entries = append(r.entries, recordedEntry{cluster: cluster, report: report})
}

func (r *recorder) Snapshot() []recordedEntry {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]recordedEntry, len(r.entries))
	copy(out, r.entries)
	return out
}

// ── builders ─────────────────────────────────────────────────────

func uPod(ns, name string, opts ...podOpt) *unstructured.Unstructured {
	p := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       "Pod",
		"metadata": map[string]any{
			"namespace": ns,
			"name":      name,
			"uid":       "uid-" + ns + "-" + name,
		},
		"spec": map[string]any{
			"containers": []any{},
		},
	}}
	for _, o := range opts {
		o(p)
	}
	return p
}

type podOpt func(*unstructured.Unstructured)

func withOwner(kind, name string) podOpt {
	return func(p *unstructured.Unstructured) {
		owners := p.GetOwnerReferences()
		owners = append(owners, metav1.OwnerReference{Kind: kind, Name: name, APIVersion: "apps/v1"})
		p.SetOwnerReferences(owners)
	}
}

func withFluxOwner() podOpt {
	return func(p *unstructured.Unstructured) {
		owners := p.GetOwnerReferences()
		owners = append(owners, metav1.OwnerReference{Kind: "HelmRelease", Name: "x", APIVersion: "helm.toolkit.fluxcd.io/v2"})
		p.SetOwnerReferences(owners)
	}
}

func withLabels(m map[string]string) podOpt {
	return func(p *unstructured.Unstructured) { p.SetLabels(m) }
}

func withAnnotations(m map[string]string) podOpt {
	return func(p *unstructured.Unstructured) { p.SetAnnotations(m) }
}

func withContainerImages(images ...string) podOpt {
	return func(p *unstructured.Unstructured) {
		raw := []any{}
		for i, img := range images {
			raw = append(raw, map[string]any{
				"name":  imageContainerName(i),
				"image": img,
			})
		}
		_ = unstructured.SetNestedSlice(p.Object, raw, "spec", "containers")
	}
}

func imageContainerName(i int) string {
	if i == 0 {
		return "main"
	}
	return "side"
}

func uHPA(ns, name, targetKind, targetName string, minReplicas, currentReplicas int64) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "autoscaling/v2",
		"kind":       "HorizontalPodAutoscaler",
		"metadata": map[string]any{
			"namespace": ns,
			"name":      name,
		},
		"spec": map[string]any{
			"minReplicas": minReplicas,
			"scaleTargetRef": map[string]any{
				"kind": targetKind,
				"name": targetName,
			},
		},
		"status": map[string]any{
			"currentReplicas": currentReplicas,
		},
	}}
}

func uReplicaSet(ns, name, deploymentName string) *unstructured.Unstructured {
	rs := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "apps/v1",
		"kind":       "ReplicaSet",
		"metadata": map[string]any{
			"namespace": ns,
			"name":      name,
		},
	}}
	if deploymentName != "" {
		rs.SetOwnerReferences([]metav1.OwnerReference{{
			Kind:       "Deployment",
			Name:       deploymentName,
			APIVersion: "apps/v1",
		}})
	}
	return rs
}

func uDeployment(ns, name string, fluxLabel bool) *unstructured.Unstructured {
	d := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "apps/v1",
		"kind":       "Deployment",
		"metadata": map[string]any{
			"namespace": ns,
			"name":      name,
		},
	}}
	if fluxLabel {
		d.SetLabels(map[string]string{"app.kubernetes.io/managed-by": "flux"})
	}
	return d
}

func uInstrumentation(ns, name string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "opentelemetry.io/v1alpha1",
		"kind":       "Instrumentation",
		"metadata": map[string]any{
			"namespace": ns,
			"name":      name,
		},
	}}
}

// ── HPA evaluator ────────────────────────────────────────────────

func TestHPA_Pass_HPASatisfiesFloor(t *testing.T) {
	hpa := uHPA("acme", "frontend-hpa", "Deployment", "frontend", 3, 5)
	rs := uReplicaSet("acme", "frontend-7c5f", "frontend")
	pod := uPod("acme", "frontend-7c5f-abc", withOwner("ReplicaSet", "frontend-7c5f"))
	snap := &fakeSnapshot{by: map[string][]*unstructured.Unstructured{
		"horizontalpodautoscaler": {hpa},
		"replicaset":              {rs},
	}}
	rep := newHPAEvaluator().Evaluate(context.Background(), snap, pod)
	if len(rep) != 1 {
		t.Fatalf("want 1 row got %d", len(rep))
	}
	if rep[0].Result != ResultPass {
		t.Fatalf("want pass got %s (%s)", rep[0].Result, rep[0].Message)
	}
}

func TestHPA_Fail_CurrentBelowMin(t *testing.T) {
	hpa := uHPA("acme", "frontend-hpa", "Deployment", "frontend", 3, 1)
	rs := uReplicaSet("acme", "frontend-7c5f", "frontend")
	pod := uPod("acme", "frontend-7c5f-abc", withOwner("ReplicaSet", "frontend-7c5f"))
	snap := &fakeSnapshot{by: map[string][]*unstructured.Unstructured{
		"horizontalpodautoscaler": {hpa},
		"replicaset":              {rs},
	}}
	rep := newHPAEvaluator().Evaluate(context.Background(), snap, pod)
	if rep[0].Result != ResultFail {
		t.Fatalf("want fail got %s (%s)", rep[0].Result, rep[0].Message)
	}
	if rep[0].Properties["minReplicas"] != "3" || rep[0].Properties["currentReplicas"] != "1" {
		t.Fatalf("properties not populated: %+v", rep[0].Properties)
	}
}

func TestHPA_Skip_NoHPA(t *testing.T) {
	rs := uReplicaSet("acme", "control-plane-rs", "control-plane")
	pod := uPod("acme", "control-plane-pod", withOwner("ReplicaSet", "control-plane-rs"))
	snap := &fakeSnapshot{by: map[string][]*unstructured.Unstructured{
		"horizontalpodautoscaler": {},
		"replicaset":              {rs},
	}}
	rep := newHPAEvaluator().Evaluate(context.Background(), snap, pod)
	if rep[0].Result != ResultSkip {
		t.Fatalf("want skip got %s", rep[0].Result)
	}
}

func TestHPA_Skip_JobOwnedPod(t *testing.T) {
	pod := uPod("acme", "batch-pod", withOwner("Job", "nightly-cron"))
	snap := &fakeSnapshot{by: map[string][]*unstructured.Unstructured{}}
	rep := newHPAEvaluator().Evaluate(context.Background(), snap, pod)
	if rep[0].Result != ResultSkip {
		t.Fatalf("want skip for Job-owned Pod got %s", rep[0].Result)
	}
}

func newHPAEvaluator() *HPAEvaluator {
	cfg := Config{Logger: quietLogger()}
	cfg.defaults()
	return NewHPAEvaluator(cfg)
}

// ── OTel evaluator ───────────────────────────────────────────────

func TestOTel_Pass_Sidecar(t *testing.T) {
	pod := uPod("acme", "app", withContainerImages(
		"docker.io/library/nginx:1.25",
		"otel/opentelemetry-collector-contrib:0.95",
	))
	snap := &fakeSnapshot{}
	rep := newOTelEvaluator().Evaluate(context.Background(), snap, pod)
	if rep[0].Result != ResultPass {
		t.Fatalf("want pass got %s", rep[0].Result)
	}
	if rep[0].Properties["detection"] != "sidecar" {
		t.Fatalf("want sidecar detection got %v", rep[0].Properties)
	}
}

func TestOTel_Pass_AutoInjectAnnotation(t *testing.T) {
	pod := uPod("acme", "app",
		withContainerImages("docker.io/library/nginx:1.25"),
		withAnnotations(map[string]string{
			"instrumentation.opentelemetry.io/inject-go": "true",
		}),
	)
	snap := &fakeSnapshot{by: map[string][]*unstructured.Unstructured{
		"instrumentation.opentelemetry.io": {uInstrumentation("acme", "default")},
	}}
	rep := newOTelEvaluator().Evaluate(context.Background(), snap, pod)
	if rep[0].Result != ResultPass {
		t.Fatalf("want pass got %s (%s)", rep[0].Result, rep[0].Message)
	}
	if rep[0].Properties["detection"] != "auto-inject" {
		t.Fatalf("want auto-inject got %v", rep[0].Properties)
	}
}

func TestOTel_Fail_NoSidecarNoAnnotation(t *testing.T) {
	pod := uPod("acme", "app", withContainerImages("docker.io/library/nginx:1.25"))
	snap := &fakeSnapshot{}
	rep := newOTelEvaluator().Evaluate(context.Background(), snap, pod)
	if rep[0].Result != ResultFail {
		t.Fatalf("want fail got %s", rep[0].Result)
	}
}

func TestOTel_Fail_AnnotationButNoInstrumentationCR(t *testing.T) {
	pod := uPod("acme", "app",
		withContainerImages("docker.io/library/nginx:1.25"),
		withAnnotations(map[string]string{
			"instrumentation.opentelemetry.io/inject-go": "true",
		}),
	)
	snap := &fakeSnapshot{by: map[string][]*unstructured.Unstructured{
		"instrumentation.opentelemetry.io": {}, // operator installed, no CR in this ns
	}}
	rep := newOTelEvaluator().Evaluate(context.Background(), snap, pod)
	if rep[0].Result != ResultFail {
		t.Fatalf("want fail (orphan annotation) got %s", rep[0].Result)
	}
	if rep[0].Properties["detection"] != "auto-inject-orphan" {
		t.Fatalf("want auto-inject-orphan got %v", rep[0].Properties)
	}
}

func newOTelEvaluator() *OTelEvaluator {
	cfg := Config{Logger: quietLogger()}
	cfg.defaults()
	return NewOTelEvaluator(cfg)
}

// ── Hubble evaluator ─────────────────────────────────────────────

func TestHubble_Skip_Disabled(t *testing.T) {
	pod := uPod("acme", "app")
	rep := newHubbleEvaluator(false, nil).Evaluate(context.Background(), nil, pod)
	if rep[0].Result != ResultSkip {
		t.Fatalf("want skip when disabled got %s", rep[0].Result)
	}
}

func TestHubble_Pass_FlowsSeen(t *testing.T) {
	pod := uPod("acme", "app")
	probe := &fakeHubbleProbe{seen: true}
	rep := newHubbleEvaluator(true, probe).Evaluate(context.Background(), nil, pod)
	if rep[0].Result != ResultPass {
		t.Fatalf("want pass got %s", rep[0].Result)
	}
}

func TestHubble_Fail_NoFlows(t *testing.T) {
	pod := uPod("acme", "app")
	probe := &fakeHubbleProbe{seen: false}
	rep := newHubbleEvaluator(true, probe).Evaluate(context.Background(), nil, pod)
	if rep[0].Result != ResultFail {
		t.Fatalf("want fail got %s", rep[0].Result)
	}
}

func TestHubble_Warn_ProbeError(t *testing.T) {
	pod := uPod("acme", "app")
	probe := &fakeHubbleProbe{err: errors.New("connection refused")}
	rep := newHubbleEvaluator(true, probe).Evaluate(context.Background(), nil, pod)
	if rep[0].Result != ResultWarn {
		t.Fatalf("want warn got %s", rep[0].Result)
	}
}

type fakeHubbleProbe struct {
	seen bool
	err  error
}

func (f *fakeHubbleProbe) FlowsSeen(_ context.Context, _ *unstructured.Unstructured, _ int64) (bool, error) {
	if f.err != nil {
		return false, f.err
	}
	return f.seen, nil
}

func newHubbleEvaluator(enabled bool, probe HubbleProbe) *HubbleEvaluator {
	cfg := Config{Logger: quietLogger(), HubbleEnabled: enabled}
	cfg.defaults()
	e := NewHubbleEvaluator(cfg)
	e.Probe = probe
	return e
}

// ── Harbor evaluator ─────────────────────────────────────────────

func TestHarbor_Pass_HarborPrefixed(t *testing.T) {
	pod := uPod("acme", "app", withContainerImages(
		"harbor.omantel.omani.works/proxy-ghcr/openova-io/openova/website:abc123",
	))
	rep := newHarborEvaluator("harbor.omantel.omani.works", nil).Evaluate(context.Background(), nil, pod)
	if rep[0].Result != ResultPass {
		t.Fatalf("want pass got %s (%s)", rep[0].Result, rep[0].Message)
	}
}

func TestHarbor_Pass_AllowedPrefix(t *testing.T) {
	pod := uPod("acme", "app", withContainerImages(
		"mirror.openova.io/internal/sidecar:1.0",
	))
	rep := newHarborEvaluator("harbor.omantel.omani.works",
		[]string{"mirror.openova.io/"}).Evaluate(context.Background(), nil, pod)
	if rep[0].Result != ResultPass {
		t.Fatalf("want pass got %s", rep[0].Result)
	}
}

func TestHarbor_Fail_DockerHub(t *testing.T) {
	pod := uPod("acme", "app", withContainerImages(
		"harbor.omantel.omani.works/proxy-ghcr/openova-io/openova/api:abc",
		"docker.io/library/redis:7.0",
	))
	rep := newHarborEvaluator("harbor.omantel.omani.works", nil).Evaluate(context.Background(), nil, pod)
	if rep[0].Result != ResultFail {
		t.Fatalf("want fail got %s", rep[0].Result)
	}
	if rep[0].Properties["rejectedImages"] != "docker.io/library/redis:7.0" {
		t.Fatalf("rejectedImages wrong: %v", rep[0].Properties)
	}
}

func TestHarbor_Skip_DomainEmpty(t *testing.T) {
	pod := uPod("acme", "app", withContainerImages("docker.io/library/nginx:1.25"))
	rep := newHarborEvaluator("", nil).Evaluate(context.Background(), nil, pod)
	if rep[0].Result != ResultSkip {
		t.Fatalf("want skip got %s", rep[0].Result)
	}
}

func TestHarbor_Skip_NoContainers(t *testing.T) {
	pod := uPod("acme", "app") // empty containers slice
	rep := newHarborEvaluator("harbor.openova.io", nil).Evaluate(context.Background(), nil, pod)
	if rep[0].Result != ResultSkip {
		t.Fatalf("want skip got %s", rep[0].Result)
	}
}

func newHarborEvaluator(domain string, allowed []string) *HarborEvaluator {
	cfg := Config{
		Logger:                quietLogger(),
		HarborDomain:          domain,
		HarborAllowedPrefixes: allowed,
	}
	cfg.defaults()
	return NewHarborEvaluator(cfg)
}

// ── Flux evaluator ───────────────────────────────────────────────

func TestFlux_Pass_LabelOnPod(t *testing.T) {
	pod := uPod("acme", "app", withLabels(map[string]string{
		"app.kubernetes.io/managed-by": "flux",
	}))
	snap := &fakeSnapshot{}
	rep := newFluxEvaluator().Evaluate(context.Background(), snap, pod)
	if rep[0].Result != ResultPass {
		t.Fatalf("want pass got %s", rep[0].Result)
	}
}

func TestFlux_Pass_HelmReleaseOwnerRef(t *testing.T) {
	pod := uPod("acme", "app", withFluxOwner())
	snap := &fakeSnapshot{}
	rep := newFluxEvaluator().Evaluate(context.Background(), snap, pod)
	if rep[0].Result != ResultPass {
		t.Fatalf("want pass got %s", rep[0].Result)
	}
}

func TestFlux_Pass_ControllerIsFluxOwned(t *testing.T) {
	dep := uDeployment("acme", "frontend", true)
	rs := uReplicaSet("acme", "frontend-7c5f", "frontend")
	pod := uPod("acme", "frontend-pod", withOwner("ReplicaSet", "frontend-7c5f"))
	snap := &fakeSnapshot{by: map[string][]*unstructured.Unstructured{
		"deployment": {dep},
		"replicaset": {rs},
	}}
	rep := newFluxEvaluator().Evaluate(context.Background(), snap, pod)
	if rep[0].Result != ResultPass {
		t.Fatalf("want pass got %s (%s)", rep[0].Result, rep[0].Message)
	}
	if rep[0].Properties["detection"] != "controller-flux-owned" {
		t.Fatalf("want controller-flux-owned detection got %v", rep[0].Properties)
	}
}

func TestFlux_Fail_NoLabelNoOwnerRef(t *testing.T) {
	dep := uDeployment("acme", "frontend", false)
	rs := uReplicaSet("acme", "frontend-7c5f", "frontend")
	pod := uPod("acme", "frontend-pod", withOwner("ReplicaSet", "frontend-7c5f"))
	snap := &fakeSnapshot{by: map[string][]*unstructured.Unstructured{
		"deployment": {dep},
		"replicaset": {rs},
	}}
	rep := newFluxEvaluator().Evaluate(context.Background(), snap, pod)
	if rep[0].Result != ResultFail {
		t.Fatalf("want fail got %s", rep[0].Result)
	}
}

func newFluxEvaluator() *FluxEvaluator {
	cfg := Config{Logger: quietLogger()}
	cfg.defaults()
	return NewFluxEvaluator(cfg)
}

// ── EvaluateAll concatenation ────────────────────────────────────

func TestEvaluateAll_ConcatenatesAndPreservesOrder(t *testing.T) {
	pod := uPod("acme", "app", withContainerImages("harbor.openova.io/proxy/x:1"))
	snap := &fakeSnapshot{}

	cfg := Config{Logger: quietLogger(), HarborDomain: "harbor.openova.io"}
	cfg.defaults()
	evals := []Evaluator{
		OnPods(NewHarborEvaluator(cfg)),
		OnPods(NewFluxEvaluator(cfg)),
	}
	rows := EvaluateAll(context.Background(), snap, pod, evals)
	if len(rows) != 2 {
		t.Fatalf("want 2 rows got %d", len(rows))
	}
	if rows[0].Policy != "harbor-proxy-pull" || rows[1].Policy != "flux-managed" {
		t.Fatalf("order not preserved: %v %v", rows[0].Policy, rows[1].Policy)
	}
}

func TestEvaluateAll_SkipsNonPodTargets(t *testing.T) {
	dep := uDeployment("acme", "x", false)
	cfg := Config{Logger: quietLogger(), HarborDomain: "harbor.openova.io"}
	cfg.defaults()
	rows := EvaluateAll(context.Background(), &fakeSnapshot{}, dep, []Evaluator{
		OnPods(NewHarborEvaluator(cfg)),
		OnPods(NewFluxEvaluator(cfg)),
	})
	if len(rows) != 0 {
		t.Fatalf("Pod-only evaluators should ignore Deployments — got %d rows", len(rows))
	}
}

func TestOnPods_KindsAndAffected(t *testing.T) {
	cfg := Config{Logger: quietLogger()}
	e := OnPods(NewFluxEvaluator(cfg))
	if got := e.Kinds(); len(got) != 1 || got[0] != "pod" {
		t.Fatalf("Kinds() = %v, want [pod]", got)
	}
	pod := uPod("acme", "app")
	if got := e.Affected(&fakeSnapshot{}, Event{Kind: "pod", Object: pod}); len(got) != 1 || got[0] != (SubjectKey{Kind: "pod", Namespace: "acme", Name: "app"}) {
		t.Fatalf("Affected(pod event) = %v, want the Pod itself", got)
	}
	if got := e.Affected(&fakeSnapshot{}, Event{Kind: "deployment", Object: uDeployment("acme", "x", false)}); len(got) != 0 {
		t.Fatalf("Affected(deployment event) = %v, want none", got)
	}
}

// ── Engine ───────────────────────────────────────────────────────

// fakeEvaluator records each evaluation and returns rows from rows(n),
// n counting its calls from 1. It declares the kinds and returns the
// subjects of affected.
type fakeEvaluator struct {
	kinds    []string
	affected func(Event) []SubjectKey
	rows     func(n int, target *unstructured.Unstructured) []SyntheticReport
	mu       sync.Mutex
	calls    int
}

func (f *fakeEvaluator) Name() string    { return "fake" }
func (f *fakeEvaluator) Kinds() []string { return f.kinds }
func (f *fakeEvaluator) Affected(_ Snapshot, ev Event) []SubjectKey {
	if f.affected != nil {
		return f.affected(ev)
	}
	return []SubjectKey{keyOf(ev.Kind, ev.Object)}
}
func (f *fakeEvaluator) Evaluate(_ context.Context, _ Snapshot, target *unstructured.Unstructured) []SyntheticReport {
	f.mu.Lock()
	f.calls++
	n := f.calls
	f.mu.Unlock()
	return f.rows(n, target)
}
func (f *fakeEvaluator) Calls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

// runEngine starts an engine over the evaluators, a snapshot per cluster
// and an event channel; it returns the kinds the engine subscribed to
// and a stop function that waits for Run to return.
func runEngine(t *testing.T, cfg Config, evals []Evaluator, rec *recorder, snaps map[string]*fakeSnapshot, events chan Event) (map[string]struct{}, func()) {
	t.Helper()
	subscribed := make(chan map[string]struct{}, 1)
	eng, err := NewEngine(cfg, evals, rec,
		func(id string) (Snapshot, []string, error) {
			if id == "" {
				var ids []string
				for k := range snaps {
					ids = append(ids, k)
				}
				return nil, ids, nil
			}
			s, ok := snaps[id]
			if !ok {
				return nil, nil, errors.New("no snap")
			}
			return s, nil, nil
		},
		func(kinds map[string]struct{}) (<-chan Event, func()) {
			subscribed <- kinds
			return events, func() {}
		},
	)
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { _ = eng.Run(ctx); close(done) }()
	kinds := <-subscribed
	return kinds, func() { cancel(); <-done }
}

// waitFor polls cond every 10ms for at most d.
func waitFor(d time.Duration, cond func() bool) bool {
	for end := time.Now().Add(d); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
		if cond() {
			return true
		}
	}
	return cond()
}

func TestEngine_PublishesOnSubscribedEvent(t *testing.T) {
	rec := &recorder{}
	pod := uPod("acme", "app", withContainerImages("harbor.openova.io/proxy/x:1"))
	events := make(chan Event, 4)
	cfg := Config{
		Logger:       quietLogger(),
		HarborDomain: "harbor.openova.io",
		Now:          func() time.Time { return time.Unix(1700000000, 0) },
	}
	_, stop := runEngine(t, cfg, []Evaluator{OnPods(NewHarborEvaluator(cfg))}, rec, map[string]*fakeSnapshot{"alpha": {}}, events)
	events <- Event{Cluster: "alpha", Kind: "pod", Object: pod}
	if !waitFor(2*time.Second, func() bool { return len(rec.Snapshot()) >= 1 }) {
		t.Fatalf("recorder never saw the event-driven publish")
	}
	stop()
	got := rec.Snapshot()[0]
	if got.cluster != "alpha" || got.report.Policy != "harbor-proxy-pull" || got.report.Time.IsZero() || got.report.Deleted {
		t.Fatalf("published %+v: want cluster alpha, policy harbor-proxy-pull, a timestamp, not deleted", got)
	}
}

func TestEngine_SubscribesToTheUnionOfKinds(t *testing.T) {
	cfg := Config{Logger: quietLogger()}
	kinds, stop := runEngine(t, cfg, []Evaluator{OnPods(NewFluxEvaluator(cfg)), NewBackupEvaluator(cfg)}, &recorder{}, nil, make(chan Event))
	stop()
	want := []string{"pod", "statefulset", "deployment", "cnpgcluster", "veleroschedule", "velerobackup", "cnpgscheduledbackup", "cnpgbackup"}
	if len(kinds) != len(want) {
		t.Fatalf("subscribed to %v, want exactly %v", kinds, want)
	}
	for _, k := range want {
		if _, ok := kinds[k]; !ok {
			t.Fatalf("subscribed to %v, want %q among them", kinds, k)
		}
	}
}

// The cached subjects are evaluated once when Run starts and never again
// without an event or a deadline: there is no periodic sweep.
func TestEngine_EvaluatesCachedSubjectsOnceAndNeverSweeps(t *testing.T) {
	rec := &recorder{}
	pod1 := uPod("acme", "p1", withContainerImages("harbor.openova.io/proxy/x:1"))
	pod2 := uPod("widgets", "p2", withContainerImages("docker.io/library/nginx:1"))
	snaps := map[string]*fakeSnapshot{
		"alpha": {by: map[string][]*unstructured.Unstructured{"pod": {pod1}}},
		"beta":  {by: map[string][]*unstructured.Unstructured{"pod": {pod2}}},
	}
	cfg := Config{Logger: quietLogger(), HarborDomain: "harbor.openova.io"}
	_, stop := runEngine(t, cfg, []Evaluator{OnPods(NewHarborEvaluator(cfg))}, rec, snaps, make(chan Event))
	if !waitFor(time.Second, func() bool { return len(rec.Snapshot()) >= 2 }) {
		t.Fatalf("the cached Pods were not evaluated at start: %v", rec.Snapshot())
	}
	time.Sleep(300 * time.Millisecond)
	stop()
	got := rec.Snapshot()
	if len(got) != 2 {
		t.Fatalf("%d rows published; want exactly the 2 of the start, no sweep after it: %v", len(got), got)
	}
	results := map[string]Result{}
	for _, e := range got {
		results[e.cluster] = e.report.Result
	}
	if results["alpha"] != ResultPass || results["beta"] != ResultFail {
		t.Fatalf("results by cluster %v, want alpha pass and beta fail", results)
	}
}

// A row's NextChange brings the subject back with no event, once.
func TestEngine_EvaluatesAgainAtNextChange(t *testing.T) {
	rec := &recorder{}
	sts := &unstructured.Unstructured{Object: map[string]any{"apiVersion": "apps/v1", "kind": "StatefulSet",
		"metadata": map[string]any{"namespace": "acme", "name": "db"}}}
	snaps := map[string]*fakeSnapshot{"alpha": {by: map[string][]*unstructured.Unstructured{"statefulset": {sts}}}}
	f := &fakeEvaluator{kinds: []string{"statefulset"}, rows: func(n int, target *unstructured.Unstructured) []SyntheticReport {
		r := SyntheticReport{Policy: "p", Result: ResultPass, Resource: resourceFor(target)}
		if n == 1 {
			r.NextChange = metav1.NewTime(time.Now().Add(150 * time.Millisecond))
		} else {
			r.Result = ResultFail
		}
		return []SyntheticReport{r}
	}}
	_, stop := runEngine(t, Config{Logger: quietLogger()}, []Evaluator{f}, rec, snaps, make(chan Event))
	if !waitFor(2*time.Second, func() bool { return f.Calls() >= 2 }) {
		t.Fatalf("the subject was not evaluated again at its NextChange: %d calls", f.Calls())
	}
	time.Sleep(300 * time.Millisecond)
	stop()
	got := rec.Snapshot()
	if f.Calls() != 2 || len(got) != 2 || got[0].report.Result != ResultPass || got[1].report.Result != ResultFail {
		t.Fatalf("%d calls, rows %v; want 2 calls: pass at start, fail at the deadline, nothing after", f.Calls(), got)
	}
}

// A NextChange that has passed sets no deadline: the engine does not spin.
func TestEngine_PastNextChangeSetsNoDeadline(t *testing.T) {
	sts := &unstructured.Unstructured{Object: map[string]any{"apiVersion": "apps/v1", "kind": "StatefulSet",
		"metadata": map[string]any{"namespace": "acme", "name": "db"}}}
	snaps := map[string]*fakeSnapshot{"alpha": {by: map[string][]*unstructured.Unstructured{"statefulset": {sts}}}}
	f := &fakeEvaluator{kinds: []string{"statefulset"}, rows: func(int, *unstructured.Unstructured) []SyntheticReport {
		return []SyntheticReport{{Policy: "p", Result: ResultPass, NextChange: metav1.NewTime(time.Now().Add(-time.Minute))}}
	}}
	_, stop := runEngine(t, Config{Logger: quietLogger()}, []Evaluator{f}, &recorder{}, snaps, make(chan Event))
	time.Sleep(200 * time.Millisecond)
	stop()
	if f.Calls() != 1 {
		t.Fatalf("%d calls, want 1: a NextChange in the past must not bring the subject back", f.Calls())
	}
}

// An event of another kind evaluates the subjects it affects, read from
// the snapshot; one the snapshot does not hold is left out.
func TestEngine_EventOfAnotherKindEvaluatesItsSubjects(t *testing.T) {
	rec := &recorder{}
	sts := &unstructured.Unstructured{Object: map[string]any{"apiVersion": "apps/v1", "kind": "StatefulSet",
		"metadata": map[string]any{"namespace": "acme", "name": "db"}}}
	snaps := map[string]*fakeSnapshot{"alpha": {by: map[string][]*unstructured.Unstructured{"statefulset": {sts}, "veleroschedule": {}}}}
	f := &fakeEvaluator{kinds: []string{"veleroschedule"},
		affected: func(Event) []SubjectKey {
			return []SubjectKey{{Kind: "statefulset", Namespace: "acme", Name: "db"}, {Kind: "statefulset", Namespace: "acme", Name: "gone"}}
		},
		rows: func(_ int, target *unstructured.Unstructured) []SyntheticReport {
			return []SyntheticReport{{Policy: "p", Result: ResultPass, Resource: resourceFor(target)}}
		}}
	events := make(chan Event, 1)
	_, stop := runEngine(t, Config{Logger: quietLogger()}, []Evaluator{f}, rec, snaps, events)
	events <- Event{Cluster: "alpha", Kind: "veleroschedule", Object: &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "velero.io/v1", "kind": "Schedule", "metadata": map[string]any{"namespace": "velero", "name": "daily"}}}}
	if !waitFor(time.Second, func() bool { return len(rec.Snapshot()) >= 1 }) {
		t.Fatalf("the schedule event evaluated no subject")
	}
	time.Sleep(100 * time.Millisecond)
	stop()
	got := rec.Snapshot()
	if len(got) != 1 || got[0].report.Resource.Name != "db" || got[0].report.Resource.Kind != "StatefulSet" {
		t.Fatalf("rows %v, want one row of StatefulSet db (gone is not in the cache)", got)
	}
}

// A deleted subject's rows are published as deleted.
func TestEngine_DeletedSubjectIsWithdrawn(t *testing.T) {
	rec := &recorder{}
	cfg := Config{Logger: quietLogger(), HarborDomain: "harbor.openova.io"}
	events := make(chan Event, 1)
	_, stop := runEngine(t, cfg, []Evaluator{OnPods(NewHarborEvaluator(cfg))}, rec, map[string]*fakeSnapshot{"alpha": {}}, events)
	events <- Event{Cluster: "alpha", Kind: "pod", Object: uPod("acme", "app", withContainerImages("docker.io/x:1")), Deleted: true}
	if !waitFor(time.Second, func() bool { return len(rec.Snapshot()) >= 1 }) {
		t.Fatalf("the deletion published nothing")
	}
	stop()
	got := rec.Snapshot()
	if len(got) != 1 || !got[0].report.Deleted || got[0].report.Policy != "harbor-proxy-pull" || got[0].report.Resource.Name != "app" {
		t.Fatalf("rows %v, want the one harbor-proxy-pull row of Pod app, deleted", got)
	}
}

func TestEngine_RejectsInvalidConfig(t *testing.T) {
	cases := map[string]Config{
		"missing-logger": {},
	}
	for name, cfg := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := NewEngine(cfg, []Evaluator{}, &recorder{}, nil, nil)
			if err == nil {
				t.Fatalf("want error for %q, got nil", name)
			}
		})
	}
	// Logger-OK but missing other deps → still error.
	cfgOK := Config{Logger: quietLogger()}
	if _, err := NewEngine(cfgOK, []Evaluator{}, nil, nil, nil); err == nil {
		t.Fatalf("missing publisher should error")
	}
	if _, err := NewEngine(cfgOK, []Evaluator{}, &recorder{}, nil, nil); err == nil {
		t.Fatalf("missing resolveSnapshot should error")
	}
	if _, err := NewEngine(cfgOK, []Evaluator{}, &recorder{},
		func(string) (Snapshot, []string, error) { return nil, nil, nil },
		nil); err == nil {
		t.Fatalf("missing subscribe should error")
	}
	if _, err := NewEngine(cfgOK, nil, &recorder{},
		func(string) (Snapshot, []string, error) { return nil, nil, nil },
		func(map[string]struct{}) (<-chan Event, func()) { return nil, nil }); err == nil {
		t.Fatalf("empty evaluator slice should error")
	}
}

func TestEngine_DoubleRunRefused(t *testing.T) {
	cfg := Config{Logger: quietLogger()}
	cfg.defaults()
	rec := &recorder{}
	eventCh := make(chan Event)
	eng, err := NewEngine(cfg, []Evaluator{OnPods(NewFluxEvaluator(cfg))}, rec,
		func(string) (Snapshot, []string, error) { return &fakeSnapshot{}, nil, nil },
		func(map[string]struct{}) (<-chan Event, func()) {
			return eventCh, func() {}
		},
	)
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	go func() { _ = eng.Run(ctx) }()
	time.Sleep(20 * time.Millisecond)
	if err := eng.Run(context.Background()); err == nil {
		t.Fatalf("second Run should error")
	}
	cancel()
}

// Sanity that the package's helper conversions don't drop fields.
func TestEventFromUnstructured(t *testing.T) {
	pod := uPod("ns", "n")
	ev := EventFromUnstructured("alpha", "pod", pod)
	if ev.Cluster != "alpha" || ev.Kind != "pod" || ev.Object != pod {
		t.Fatalf("EventFromUnstructured dropped a field: %+v", ev)
	}
}
