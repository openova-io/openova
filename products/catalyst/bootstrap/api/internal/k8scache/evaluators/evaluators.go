// Package evaluators — synthetic PolicyReport producers for compliance
// signals Kyverno cannot evaluate at admission.
//
// EPIC-1 (#1096) Slice W2 shipped five evaluators of a Pod:
//
//   - hpa     : HPA min replicas vs Deployment.replicas
//   - otel    : Pod has otel-collector sidecar OR namespace has Instrumentation CR
//   - hubble  : Cilium Hubble has observed flow to/from this Pod (deferred — no client dep)
//   - harbor  : Container image refs harbor.<sovereign>/...
//   - flux    : Resource has app.kubernetes.io/managed-by=flux OR Flux ownerRef
//
// CMP-111 adds rule B of the compliance model (backup.go): the checks
// backup-schedule-declared and backup-recent of a StatefulSet, a database
// cluster or a Deployment that mounts a claim.
//
// The engine is driven by events and deadlines only (CMP-111). It
// subscribes to the union of the kinds its evaluators declare (Kinds),
// asks each evaluator which subjects an event affects (Affected), and
// evaluates those. A row may carry NextChange, the instant its verdict
// changes with no event (a backup that becomes too old); the engine keeps
// one timer for the nearest of them and evaluates that subject again when
// it fires. There is no periodic sweep. Once, when Run starts, every
// subject already in the cache is evaluated, because the events of the
// objects the informers listed before the subscription are gone.
//
// The engine publishes a row only when it changed: it keeps the rows it
// last published of each evaluator and subject, and a row that a new
// evaluation returns equal to the kept one in every field but Time is not
// sent again. A status-only event that changes no verdict therefore sends
// nothing; a row the evaluation no longer returns is withdrawn. The fanout
// drops an event when a buffer is full and the rows reach the read model as
// events only, so a kept row counts as received only for ResendAfter and
// only until the fanout signals a drop for the consumer (Config.Dropped):
// then the subject's next evaluation sends it again.
//
//	k8scache.Factory                    evaluators.Engine
//	─────────────────                   ──────────────────
//	[informer events] ──────────────→  Subscribe(kinds = ∪ Kinds())
//	                                     │ Affected(snap, ev) → subjects
//	                                     │ Evaluate(snap, subject) → rows
//	                                     │ nearest NextChange → one timer
//	                                     │
//	                            Factory.Publish(Event{Kind:"compliance-evaluator"})
//	                                     │
//	[SSE fanout] ←───────────── re-enters the same fanout the
//	                            compliance read model consumes
//
// Evaluators are pure functions over a Snapshot read-interface of the
// in-process Indexer — they never make REST calls.
//
// Per docs/INVIOLABLE-PRINCIPLES.md #4: every threshold (lookback
// window, regex pattern, registry domain template) is a Config field
// — no hardcoded values.
package evaluators

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
)

// Result is the canonical outcome — string-typed so it round-trips
// 1:1 through the synthetic PolicyReport JSON wire format the score
// aggregator (slice S1) consumes.
type Result string

const (
	// ResultPass — workload satisfies the policy.
	ResultPass Result = "pass"
	// ResultFail — workload violates the policy.
	ResultFail Result = "fail"
	// ResultSkip — policy not applicable to this workload (e.g. HPA
	// not present, Hubble UI disabled). Slice S1's normalizer drops
	// skip rows from the denominator.
	ResultSkip Result = "skip"
	// ResultWarn — informational, does not affect the score.
	ResultWarn Result = "warn"
	// ResultError — the evaluator could not read what the verdict needs
	// (rule B: the runs of a schedule); the read model counts it as
	// not-measured, never as fail.
	ResultError Result = "error"
)

// SyntheticReport mirrors the wgpolicyk8s.io PolicyReport row schema so
// the score aggregator's join is uniform across Kyverno-emitted rows
// and evaluator-emitted ones.
//
// Wire-shape: the publisher sends it, encoded as JSON, as the object of
// an event of kind compliance-evaluator; the read model's evaluator
// adapter reads its flat fields — keep field names stable across releases.
type SyntheticReport struct {
	// Policy — short canonical policy name, matching the EPIC-1 §4.3
	// table ("hpa-effective", "otel-injected", "harbor-proxy-pull",
	// "flux-managed", "hubble-flows-seen") or a check of the model
	// ("backup-schedule-declared", "backup-recent").
	Policy string `json:"policy"`

	// Rule — for parity with Kyverno's per-rule reporting; equal to
	// Policy for the simple one-rule evaluators in this package.
	Rule string `json:"rule"`

	// Result — pass / fail / skip / warn / error.
	Result Result `json:"result"`

	// Resource — back-pointer to the offending K8s object. Populated
	// from the workload metadata (apiVersion, kind, name, namespace,
	// uid). Skip rows still set Resource so the UI drill-down shows
	// the workload that was inspected.
	Resource metav1.OwnerReference `json:"resource"`

	// Namespace — copied from the workload for the namespace-aware
	// drill-down filter.
	Namespace string `json:"namespace,omitempty"`

	// Message — human-readable explanation.
	Message string `json:"message,omitempty"`

	// Properties — arbitrary key-value details (e.g. for HPA the
	// minReplicas + currentReplicas observed values; for Harbor the
	// rejected image ref).
	Properties map[string]string `json:"properties,omitempty"`

	// Evidence — the object that proves the verdict when it is not the
	// judged object (rule B: the backup run). Nil: the judged object.
	Evidence *ObjectRef `json:"evidence,omitempty"`

	// NextChange — the instant at which the verdict changes with no
	// event (rule B: the last successful backup becomes too old). Zero:
	// only an event changes it. The engine evaluates the subject again
	// at the nearest NextChange of its rows.
	NextChange metav1.Time `json:"nextChange,omitzero"`

	// Time — server-side timestamp the row was produced. Driven by
	// the Engine's clock for deterministic test fixtures.
	Time metav1.Time `json:"time"`

	// Deleted — the judged object is gone: the publisher withdraws the
	// row (an event of type DELETED) instead of sending it. Not on the
	// wire.
	Deleted bool `json:"-"`
}

// ObjectRef names a Kubernetes object.
type ObjectRef struct {
	APIVersion string `json:"apiVersion"`
	Kind       string `json:"kind"`
	Namespace  string `json:"namespace,omitempty"`
	Name       string `json:"name"`
}

// SubjectKey names an object an evaluator judges: its kind in the
// k8scache registry ("pod", "statefulset", ...), namespace and name.
type SubjectKey struct {
	Kind, Namespace, Name string
}

// keyOf returns the SubjectKey of an object of the registry kind.
func keyOf(kind string, o *unstructured.Unstructured) SubjectKey {
	return SubjectKey{Kind: kind, Namespace: o.GetNamespace(), Name: o.GetName()}
}

// Snapshot is the read-side interface evaluators consume. Backed in
// production by k8scache.Factory.List which reads the in-process
// Indexer (no apiserver calls). Tests inject a fake.
//
// Cluster-scope: every evaluator works against ONE Sovereign at a
// time — the cluster id is passed at Engine.Run time. Snapshot.List
// returns objects from that single cluster's Indexer.
type Snapshot interface {
	// List returns every object of `kindName` currently in the cache,
	// optionally filtered by a label selector. An empty selector
	// returns all objects. Returns an error when the kind is not
	// registered.
	List(kindName string, sel labels.Selector) ([]*unstructured.Unstructured, error)
}

// Evaluator is a pure function: given a snapshot of the cluster and a
// target object, produce zero or more SyntheticReport rows; with the
// kinds whose events can change them and the subjects an event affects.
//
// Evaluators MUST NOT block on I/O — they read from `snap` (the local
// Indexer) and return.
type Evaluator interface {
	// Name returns the canonical policy name. Used for logging,
	// metrics, and the SyntheticReport.Policy field.
	Name() string

	// Kinds returns the registry kinds whose events can change a row of
	// the evaluator. The engine subscribes to their union.
	Kinds() []string

	// Affected returns the subjects whose rows the event may change: the
	// event's object itself for a subject kind, or the subjects an event
	// of another kind reaches (rule B: a schedule, the subjects it
	// covers). The engine evaluates each.
	Affected(snap Snapshot, ev Event) []SubjectKey

	// Evaluate applies the policy to the target. May return:
	//   - one row (typical)
	//   - zero rows (target not in scope — skipped silently rather
	//     than emitting a skip row; e.g. otel evaluator skips
	//     non-application workloads)
	//   - multiple rows (one per container, one per check, etc.)
	Evaluate(ctx context.Context, snap Snapshot, target *unstructured.Unstructured) []SyntheticReport
}

// PodEvaluator is an evaluator of a Pod: the five evaluators of slice W2
// implement it. OnPods makes one an Evaluator.
type PodEvaluator interface {
	Name() string
	Evaluate(ctx context.Context, snap Snapshot, target *unstructured.Unstructured) []SyntheticReport
}

// OnPods returns the Evaluator of a PodEvaluator: it subscribes to Pod
// events, and an event affects its own Pod only.
func OnPods(e PodEvaluator) Evaluator { return onPods{e} }

type onPods struct{ PodEvaluator }

func (onPods) Kinds() []string { return []string{"pod"} }

func (onPods) Affected(_ Snapshot, ev Event) []SubjectKey {
	if ev.Kind != "pod" || ev.Object == nil {
		return nil
	}
	return []SubjectKey{keyOf("pod", ev.Object)}
}

// Config — runtime knobs for the engine and individual evaluators.
// Per INVIOLABLE-PRINCIPLES #4 every threshold is a config var.
type Config struct {
	// Logger — required.
	Logger *slog.Logger

	// HPAMinReplicas — only inspected by hpa.go; the floor under
	// which the evaluator emits FAIL even when HPA is happy. Default
	// 1 (any positive replica count is acceptable).
	HPAMinReplicas int32

	// HubbleEnabled — when false the hubble evaluator emits skip
	// without trying to talk to the Hubble Observer API. Wired from
	// the bp-cilium chart's `hubble.relay.enabled` value.
	HubbleEnabled bool

	// HubbleLookbackWindow — how far back in time the hubble
	// evaluator searches for flows touching the Pod. Default 5min.
	HubbleLookbackWindow time.Duration

	// HarborDomain — the per-Sovereign Harbor host used by the harbor
	// evaluator's prefix check (e.g. `harbor.omantel.omani.works`).
	// Empty disables the harbor evaluator (skip everywhere). Per
	// `feedback_never_hardcode_urls.md` this is a runtime config —
	// the value is sourced from the Sovereign's bp-harbor chart, NOT
	// from Go.
	HarborDomain string

	// HarborAllowedPrefixes — additional registry prefixes that are
	// permitted (e.g. internal mirrors). Default empty. The harbor
	// evaluator passes if image starts with `<HarborDomain>/` OR any
	// of these prefixes.
	HarborAllowedPrefixes []string

	// FluxManagedByLabel — label key whose value `flux` indicates
	// Flux ownership. Default `app.kubernetes.io/managed-by`.
	FluxManagedByLabel string

	// FluxManagedByValue — label value indicating Flux ownership.
	// Default `flux`.
	FluxManagedByValue string

	// OTelInjectAnnotationPrefix — annotation prefix that signals
	// OTel auto-instrumentation (Pod-level). Default
	// `instrumentation.opentelemetry.io/inject-`. The evaluator
	// checks any annotation key with this prefix whose value is
	// `true`.
	OTelInjectAnnotationPrefix string

	// OTelSidecarImageMatch — substring matched against each
	// container's image to detect an OTel collector sidecar.
	// Default `opentelemetry-collector`.
	OTelSidecarImageMatch string

	// OTelInstrumentationKind — the kind name (in the k8scache
	// registry) for the namespace-scoped Instrumentation CR. When
	// the kind is not registered the evaluator falls back to
	// sidecar + annotation checks only. Default
	// `instrumentation.opentelemetry.io`.
	OTelInstrumentationKind string

	// Now — time source for SyntheticReport.Time, for the verdicts that
	// depend on time (rule B) and for the wait to the nearest
	// NextChange. Defaults to time.Now. Overridden by tests for
	// deterministic timestamps.
	Now func() time.Time

	// ResendAfter — how long the engine counts a row it published as
	// received: the fanout drops an event when a buffer is full, so a row
	// equal to one published longer ago is published again at its
	// subject's next evaluation, and the kept rows of a subject none of
	// whose rows is younger are forgotten. Default 10 minutes.
	ResendAfter time.Duration

	// Dropped — when set, how many events the fanout dropped for the
	// consumer of the rows (the compliance aggregator, Factory.Dropped).
	// When it moved, every row published before is published again at
	// its subject's next evaluation, as before the engine kept its rows.
	Dropped func() uint64
}

func (c *Config) defaults() {
	if c.HPAMinReplicas == 0 {
		c.HPAMinReplicas = 1
	}
	if c.HubbleLookbackWindow == 0 {
		c.HubbleLookbackWindow = 5 * time.Minute
	}
	if c.FluxManagedByLabel == "" {
		c.FluxManagedByLabel = "app.kubernetes.io/managed-by"
	}
	if c.FluxManagedByValue == "" {
		c.FluxManagedByValue = "flux"
	}
	if c.OTelInjectAnnotationPrefix == "" {
		c.OTelInjectAnnotationPrefix = "instrumentation.opentelemetry.io/inject-"
	}
	if c.OTelSidecarImageMatch == "" {
		c.OTelSidecarImageMatch = "opentelemetry-collector"
	}
	if c.OTelInstrumentationKind == "" {
		c.OTelInstrumentationKind = "instrumentation.opentelemetry.io"
	}
	if c.Now == nil {
		c.Now = time.Now
	}
	if c.ResendAfter <= 0 {
		c.ResendAfter = 10 * time.Minute
	}
}

// Publisher is the write-side interface — the Engine pushes synthetic
// events through this. Production wires it to k8scache.Factory.Publish;
// tests inject a recorder.
type Publisher interface {
	// Publish emits one synthetic event. The Engine wraps every
	// SyntheticReport into the wire envelope before calling. A report
	// with Deleted set withdraws the row.
	Publish(clusterID string, report SyntheticReport)
}

// EvaluateAll runs every evaluator against the target and returns the
// concatenated results. Convenience wrapper used by tests; never
// returns nil for a target — empty slice on no findings.
//
// Order is deterministic — evaluators are applied in the order
// supplied. Tests rely on this; do not parallelise here.
func EvaluateAll(ctx context.Context, snap Snapshot, target *unstructured.Unstructured, evals []Evaluator) []SyntheticReport {
	if target == nil {
		return nil
	}
	out := make([]SyntheticReport, 0, len(evals))
	for _, e := range evals {
		rows := e.Evaluate(ctx, snap, target)
		out = append(out, rows...)
	}
	return out
}

// Engine subscribes to the watcher's events of the kinds its evaluators
// declare, evaluates the subjects each event affects, and publishes the
// synthetic reports back through the SSE fanout. It evaluates a subject
// again at the nearest NextChange of its rows, with one timer.
//
// Lifecycle:
//   - NewEngine validates Config + evaluator set
//   - Run blocks until ctx is cancelled; one goroutine handles the
//     events and the timer, so the deadlines need no lock
//   - Multiple invocations are NOT supported on the same Engine; create
//     a new Engine for re-runs
type Engine struct {
	cfg        Config
	evaluators []Evaluator
	pub        Publisher

	// resolveSnapshot maps clusterID → Snapshot. The factory has one
	// Indexer per cluster; the engine looks up by id on every event and
	// deadline. clusterID "" asks for the list of known cluster ids in
	// the second return (the one pass at start reads it).
	resolveSnapshot func(clusterID string) (Snapshot, []string, error)

	// subscribe maps a kind set to a channel. Production wires to
	// Factory.Subscribe.
	subscribe func(kinds map[string]struct{}) (<-chan Event, func())

	// deadlines holds, per evaluator and subject, the nearest NextChange
	// of the rows it last produced. Only the Run goroutine touches it.
	deadlines map[deadlineKey]time.Time

	// published holds, per evaluator and subject, the rows last published,
	// in the order of the evaluation. dropped is the value of cfg.Dropped
	// last read, swept when the kept rows were last swept (reconcile). Only
	// the Run goroutine touches them.
	published map[deadlineKey]keptRows
	dropped   uint64
	swept     time.Time

	mu      sync.Mutex
	started bool
}

// keptRows are the rows last published of one evaluator and subject, and
// the value of Config.Dropped when they were: a drop signalled since makes
// them count as not received.
type keptRows struct {
	rows    []SyntheticReport
	dropped uint64
}

// deadlineKey is one evaluator (by its index) on one subject of a cluster.
type deadlineKey struct {
	cluster string
	eval    int
	subject SubjectKey
}

// Event is the engine's internal copy of k8scache.Event. Deleted is true
// for an event of type DELETED: the subject's rows are withdrawn, and an
// object of another kind still names the subjects it affects (a deleted
// schedule no longer covers them).
type Event struct {
	Cluster string
	Kind    string
	Object  *unstructured.Unstructured
	Deleted bool
}

// NewEngine wires an Engine without starting it.
func NewEngine(cfg Config, evals []Evaluator, pub Publisher,
	resolveSnapshot func(clusterID string) (Snapshot, []string, error),
	subscribe func(kinds map[string]struct{}) (<-chan Event, func()),
) (*Engine, error) {
	if cfg.Logger == nil {
		return nil, errors.New("evaluators: Config.Logger is required")
	}
	if pub == nil {
		return nil, errors.New("evaluators: Publisher is required")
	}
	if resolveSnapshot == nil {
		return nil, errors.New("evaluators: resolveSnapshot is required")
	}
	if subscribe == nil {
		return nil, errors.New("evaluators: subscribe is required")
	}
	if len(evals) == 0 {
		return nil, errors.New("evaluators: at least one Evaluator must be registered")
	}
	cfg.defaults()
	return &Engine{
		cfg:             cfg,
		evaluators:      evals,
		pub:             pub,
		resolveSnapshot: resolveSnapshot,
		subscribe:       subscribe,
		deadlines:       map[deadlineKey]time.Time{},
		published:       map[deadlineKey]keptRows{},
	}, nil
}

// Run starts the engine and blocks until ctx is cancelled. On exit it
// closes the watcher subscription cleanly.
func (e *Engine) Run(ctx context.Context) error {
	e.mu.Lock()
	if e.started {
		e.mu.Unlock()
		return errors.New("evaluators: Engine already started")
	}
	e.started = true
	e.mu.Unlock()

	kinds := map[string]struct{}{}
	for _, x := range e.evaluators {
		for _, k := range x.Kinds() {
			kinds[k] = struct{}{}
		}
	}
	ch, unsub := e.subscribe(kinds)
	defer unsub()

	// The subscription is open, so an object that changes from now on
	// arrives as an event; those listed before it are evaluated once.
	e.evaluateCached(ctx)

	timer := time.NewTimer(time.Hour)
	timer.Stop()
	defer timer.Stop()
	for {
		e.arm(timer)
		select {
		case <-ctx.Done():
			return nil
		case ev, ok := <-ch:
			if !ok {
				// Subscription closed by the factory (Stop). Exit
				// cleanly.
				return nil
			}
			e.handle(ctx, ev)
		case <-timer.C:
			e.evaluateDue(ctx)
		}
	}
}

// arm sets the timer to the nearest deadline, or stops it when there is none.
func (e *Engine) arm(timer *time.Timer) {
	var next time.Time
	for _, at := range e.deadlines {
		if next.IsZero() || at.Before(next) {
			next = at
		}
	}
	if next.IsZero() {
		timer.Stop()
		return
	}
	timer.Reset(max(next.Sub(e.cfg.Now()), 0))
}

// handle evaluates the subjects an event affects, for every evaluator
// that declares the event's kind.
func (e *Engine) handle(ctx context.Context, ev Event) {
	if ev.Object == nil {
		return
	}
	e.reconcile()
	snap, _, err := e.resolveSnapshot(ev.Cluster)
	if err != nil {
		e.cfg.Logger.Warn("evaluators: snapshot unavailable for event",
			"cluster", ev.Cluster, "err", err)
		return
	}
	for i, x := range e.evaluators {
		if !declares(x, ev.Kind) {
			continue
		}
		for _, k := range x.Affected(snap, ev) {
			if k == keyOf(ev.Kind, ev.Object) {
				if ev.Deleted {
					e.withdraw(ctx, ev.Cluster, i, k, snap, ev.Object)
				} else {
					e.evaluate(ctx, ev.Cluster, i, k, snap, ev.Object)
				}
				continue
			}
			e.evaluateKey(ctx, ev.Cluster, i, k, snap)
		}
	}
}

// evaluateCached evaluates once every subject of every evaluator that the
// cache of each known cluster holds: the objects of each declared kind,
// and the subjects they affect, each subject once.
func (e *Engine) evaluateCached(ctx context.Context) {
	e.reconcile()
	_, clusters, err := e.resolveSnapshot("")
	if err != nil {
		e.cfg.Logger.Warn("evaluators: cluster list unavailable", "err", err)
		return
	}
	for _, c := range clusters {
		snap, _, err := e.resolveSnapshot(c)
		if err != nil {
			e.cfg.Logger.Warn("evaluators: snapshot unavailable", "cluster", c, "err", err)
			continue
		}
		for i, x := range e.evaluators {
			seen := map[SubjectKey]bool{}
			for _, kind := range x.Kinds() {
				objs, err := snap.List(kind, labels.Everything())
				if err != nil {
					continue // an optional kind whose definition has not arrived: its events start with its informer
				}
				for _, o := range objs {
					for _, k := range x.Affected(snap, Event{Cluster: c, Kind: kind, Object: o}) {
						if seen[k] {
							continue
						}
						seen[k] = true
						if k == keyOf(kind, o) {
							e.evaluate(ctx, c, i, k, snap, o)
						} else {
							e.evaluateKey(ctx, c, i, k, snap)
						}
					}
				}
			}
		}
	}
}

// evaluateDue evaluates again every subject whose deadline has come.
func (e *Engine) evaluateDue(ctx context.Context) {
	e.reconcile()
	now := e.cfg.Now()
	var due []deadlineKey
	for k, at := range e.deadlines {
		if !at.After(now) {
			due = append(due, k)
		}
	}
	for _, k := range due {
		delete(e.deadlines, k)
		snap, _, err := e.resolveSnapshot(k.cluster)
		if err != nil {
			e.cfg.Logger.Warn("evaluators: snapshot unavailable at a deadline", "cluster", k.cluster, "err", err)
			continue
		}
		e.evaluateKey(ctx, k.cluster, k.eval, k.subject, snap)
	}
}

// evaluateKey reads the subject from the snapshot and evaluates it; a
// subject the cache no longer holds has no deadline and no kept rows.
func (e *Engine) evaluateKey(ctx context.Context, cluster string, i int, k SubjectKey, snap Snapshot) {
	target := find(snap, k)
	if target == nil {
		delete(e.deadlines, deadlineKey{cluster, i, k})
		delete(e.published, deadlineKey{cluster, i, k})
		return
	}
	e.evaluate(ctx, cluster, i, k, snap, target)
}

// evaluate runs one evaluator on the subject, publishes each row that is
// new, differs from the one last published or does not count as received
// (received), withdraws each row last published that the evaluation no
// longer returns, and keeps the nearest NextChange that is still to come as
// its deadline.
func (e *Engine) evaluate(ctx context.Context, cluster string, i int, k SubjectKey, snap Snapshot, target *unstructured.Unstructured) {
	now := e.cfg.Now()
	key := deadlineKey{cluster, i, k}
	last := e.published[key]
	var next time.Time
	var kept []SyntheticReport
	for _, row := range e.evaluators[i].Evaluate(ctx, snap, target) {
		if row.Time.IsZero() {
			row.Time = metav1.NewTime(now)
		}
		if at := row.NextChange.Time; at.After(now) && (next.IsZero() || at.Before(next)) {
			next = at
		}
		if prev, ok := rowOf(last.rows, row); ok && e.received(last, prev, now) && sameRow(prev, row) {
			kept = append(kept, prev)
			continue
		}
		kept = append(kept, row)
		e.pub.Publish(cluster, row)
	}
	for _, prev := range last.rows {
		if _, ok := rowOf(kept, prev); !ok {
			prev.Deleted = true
			prev.Time = metav1.NewTime(now)
			e.pub.Publish(cluster, prev)
		}
	}
	if len(kept) == 0 {
		delete(e.published, key)
	} else {
		e.published[key] = keptRows{kept, e.dropped}
	}
	if next.IsZero() {
		delete(e.deadlines, key)
		return
	}
	e.deadlines[key] = next
}

// received reports whether a kept row counts as received by the consumer:
// no drop was signalled since it was kept, and it was published less than
// ResendAfter ago. The fanout drops an event when a buffer is full, and the
// rows reach the read model as events only, so a row that does not count as
// received is published again even when equal.
func (e *Engine) received(kept keptRows, row SyntheticReport, now time.Time) bool {
	return kept.dropped == e.dropped && now.Sub(row.Time.Time) < e.cfg.ResendAfter
}

// reconcile reads cfg.Dropped: when the fanout dropped events for the
// consumer since the last read, no row kept so far counts as received. At
// most once per ResendAfter it forgets the kept rows of each subject none of
// whose rows was published within ResendAfter: those are published again at
// their next evaluation anyway, and a subject of a removed cluster
// (Factory.RemoveCluster sends no event), or one whose deletion the
// subscription dropped, leaves nothing behind.
func (e *Engine) reconcile() {
	if e.cfg.Dropped != nil {
		e.dropped = e.cfg.Dropped()
	}
	now := e.cfg.Now()
	if now.Sub(e.swept) < e.cfg.ResendAfter {
		return
	}
	e.swept = now
	for key, kept := range e.published {
		if !slices.ContainsFunc(kept.rows, func(r SyntheticReport) bool { return now.Sub(r.Time.Time) < e.cfg.ResendAfter }) {
			delete(e.published, key)
		}
	}
}

// withdraw publishes the rows of a deleted subject as deleted, so its
// findings leave the read model: the rows the gone object evaluates to and
// any other row last published of it, each once. It drops its deadline and
// its kept rows.
func (e *Engine) withdraw(ctx context.Context, cluster string, i int, k SubjectKey, snap Snapshot, gone *unstructured.Unstructured) {
	key := deadlineKey{cluster, i, k}
	rows := e.evaluators[i].Evaluate(ctx, snap, gone)
	for _, prev := range e.published[key].rows {
		if _, ok := rowOf(rows, prev); !ok {
			rows = append(rows, prev)
		}
	}
	delete(e.deadlines, key)
	delete(e.published, key)
	for _, row := range rows {
		row.Deleted = true
		row.Time = metav1.NewTime(e.cfg.Now())
		e.pub.Publish(cluster, row)
	}
}

// rowOf returns the row of rows that names the same finding as row: the
// same check of the same object, the key under which the read model keeps
// it (adapters.Evaluator.SourceKey).
func rowOf(rows []SyntheticReport, row SyntheticReport) (SyntheticReport, bool) {
	for _, r := range rows {
		if r.Policy == row.Policy && r.Resource.Kind == row.Resource.Kind && r.Namespace == row.Namespace && r.Resource.Name == row.Resource.Name {
			return r, true
		}
	}
	return SyntheticReport{}, false
}

// sameRow reports whether two rows of one finding are equal in every field
// a reader sees: all but Time, the instant each was produced.
func sameRow(a, b SyntheticReport) bool {
	if !a.NextChange.Equal(&b.NextChange) {
		return false
	}
	a.Time, b.Time = metav1.Time{}, metav1.Time{}
	a.NextChange, b.NextChange = metav1.Time{}, metav1.Time{}
	return reflect.DeepEqual(a, b)
}

// declares reports whether the evaluator declares the kind.
func declares(x Evaluator, kind string) bool {
	for _, k := range x.Kinds() {
		if k == kind {
			return true
		}
	}
	return false
}

// find returns the object of the snapshot that k names, nil when none.
func find(snap Snapshot, k SubjectKey) *unstructured.Unstructured {
	objs, err := snap.List(k.Kind, labels.Everything())
	if err != nil {
		return nil
	}
	for _, o := range objs {
		if o.GetNamespace() == k.Namespace && o.GetName() == k.Name {
			return o
		}
	}
	return nil
}

// helpers --------------------------------------------------------

// resourceFor builds an OwnerReference from the target's metadata.
// All five evaluators populate SyntheticReport.Resource via this so
// the wire shape is uniform.
func resourceFor(target *unstructured.Unstructured) metav1.OwnerReference {
	if target == nil {
		return metav1.OwnerReference{}
	}
	gv := target.GetAPIVersion()
	return metav1.OwnerReference{
		APIVersion: gv,
		Kind:       target.GetKind(),
		Name:       target.GetName(),
		UID:        target.GetUID(),
	}
}

// containerImages returns every container image string in the Pod
// (initContainers + containers + ephemeralContainers). Empty slice
// when the target is not a Pod or has no containers. Used by harbor
// + otel evaluators.
func containerImages(target *unstructured.Unstructured) []string {
	if target == nil {
		return nil
	}
	out := []string{}
	for _, group := range []string{"containers", "initContainers", "ephemeralContainers"} {
		raw, found, _ := unstructured.NestedSlice(target.Object, "spec", group)
		if !found {
			continue
		}
		for _, item := range raw {
			c, ok := item.(map[string]any)
			if !ok {
				continue
			}
			if img, ok := c["image"].(string); ok && img != "" {
				out = append(out, img)
			}
		}
	}
	return out
}

// containerNames returns container names alongside images — needed by
// the otel evaluator's "is there a sidecar named otel-*" branch.
func containerNames(target *unstructured.Unstructured) []string {
	if target == nil {
		return nil
	}
	out := []string{}
	for _, group := range []string{"containers", "initContainers"} {
		raw, found, _ := unstructured.NestedSlice(target.Object, "spec", group)
		if !found {
			continue
		}
		for _, item := range raw {
			c, ok := item.(map[string]any)
			if !ok {
				continue
			}
			if n, ok := c["name"].(string); ok && n != "" {
				out = append(out, n)
			}
		}
	}
	return out
}

// hasOwnerOfKind returns true when the target has at least one
// ownerReference whose APIVersion and Kind match. Empty apiVersion
// matches any group (used by the flux evaluator's HelmRelease /
// Kustomization detection).
func hasOwnerOfKind(target *unstructured.Unstructured, apiGroupSuffix, kind string) bool {
	if target == nil {
		return false
	}
	for _, ref := range target.GetOwnerReferences() {
		if !strings.EqualFold(ref.Kind, kind) {
			continue
		}
		if apiGroupSuffix == "" || strings.Contains(ref.APIVersion, apiGroupSuffix) {
			return true
		}
	}
	return false
}

// isPod returns true when the target is a v1 Pod.
func isPod(target *unstructured.Unstructured) bool {
	if target == nil {
		return false
	}
	return target.GetKind() == "Pod"
}

// reportTime — produce a metav1.Time from the engine's clock; used by
// evaluators that may emit before the engine fills it in.
func reportTime(now func() time.Time) metav1.Time {
	if now == nil {
		now = time.Now
	}
	return metav1.NewTime(now())
}

// formatLabelMap stringifies a label set for human-readable
// SyntheticReport.Properties values.
func formatLabelMap(m map[string]string) string {
	if len(m) == 0 {
		return ""
	}
	parts := make([]string, 0, len(m))
	for k, v := range m {
		parts = append(parts, fmt.Sprintf("%s=%s", k, v))
	}
	return strings.Join(parts, ",")
}

// SubscribeAdapter wraps a k8scache.Factory.Subscribe call into the
// engine's Event channel. Production code in the catalyst-api
// `cmd/api/main.go` wires this. Exposed here so tests can construct
// an Engine without depending on the full Factory.
type SubscribeAdapter func(kinds map[string]struct{}) (<-chan Event, func())

// EventFromUnstructured is a test convenience to build Event
// values without exposing the unexported field. Used by the table
// tests in evaluators_test.go.
func EventFromUnstructured(cluster, kind string, obj *unstructured.Unstructured) Event {
	return Event{Cluster: cluster, Kind: kind, Object: obj}
}
