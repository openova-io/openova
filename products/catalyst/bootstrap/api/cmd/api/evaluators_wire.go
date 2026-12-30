// evaluators_wire.go — Wave 5.65b (#2337 / #1096): wires the custom-
// evaluator Engine to the running k8scache.Factory.
//
// Per the design in `internal/k8scache/evaluators/evaluators.go`
// (CMP-111: events and deadlines, no ticker):
//
//   - Engine subscribes to Factory SSE for the union of the kinds its
//     evaluators declare, and evaluates the subjects each event affects.
//   - Engine keeps one timer for the nearest NextChange of its rows
//     (rule B: a backup that becomes too old) and evaluates that subject
//     again when it fires. When it starts it evaluates once what the
//     cache of every cluster already holds.
//   - Each evaluator emits zero or more SyntheticReport rows; the engine
//     publishes a row only when it is new or changed, and the
//     Publisher sends each on the fanout as an event of kind
//     compliance-evaluator whose object is the report's JSON, the shape
//     the compliance read model's evaluator adapter reads. A row of a
//     deleted subject is sent as a DELETED event, which withdraws it.
//
// Adapter layout:
//
//   - resolveSnapshot — per-clusterID closure over Factory.List; for "" the ids of Factory.Clusters
//   - subscribe       — converts each k8scache.Event of Factory.SubscribeLatest into an evaluators.Event
//   - publisher       — bridges evaluators.SyntheticReport → Factory.Publish
//
// Failure modes: any wire-up error is non-fatal — the caller logs +
// continues with custom evaluators disabled, but Kyverno-emitted
// PolicyReports still flow through the existing aggregator.
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/k8scache"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/k8scache/evaluators"
)

// wireEvaluatorEngine builds + starts the evaluators.Engine over the
// running k8scache.Factory. Returns nil on success. On error, caller
// logs and continues without custom evaluators. aggregatorReady returns
// once the compliance aggregator has subscribed to the fanout
// (ComplianceHandler.WaitReady); the engine runs after it, however
// long it takes: a row sent earlier would reach nobody.
func wireEvaluatorEngine(ctx context.Context, log *slog.Logger, factory *k8scache.Factory, aggregatorReady func(context.Context) error) error {
	if factory == nil {
		return fmt.Errorf("nil factory")
	}

	cfg := evaluators.Config{Logger: log}
	evals := evaluatorSet(cfg)

	// resolveSnapshot: Engine asks for cluster X's Snapshot; adapter
	// wraps Factory.List with a fixed clusterID. For "" it returns the
	// ids of the clusters the factory watches: the engine evaluates
	// their cached subjects once when it starts.
	resolveSnapshot := func(clusterID string) (evaluators.Snapshot, []string, error) {
		if clusterID == "" {
			return nil, factory.Clusters(), nil
		}
		return &factorySnapshot{factory: factory, clusterID: clusterID}, nil, nil
	}

	// subscribe: Engine asks for an event channel; adapter wires
	// Factory.SubscribeLatest + converts each k8scache.Event to
	// evaluators.Event. A dropped event would leave its subject unjudged
	// until its next event.
	subscribe := func(kinds map[string]struct{}) (<-chan evaluators.Event, func()) {
		// SubscribeLatest takes a `user` for SAR-based RBAC filtering;
		// the evaluator engine runs server-side so we use a sentinel
		// internal user that bypasses tenant filtering.
		src, cancel := factory.SubscribeLatest("system:catalyst-evaluator", kinds)
		out := make(chan evaluators.Event)
		go func() {
			defer close(out)
			for ev := range src {
				if ev.Object == nil {
					continue
				}
				select {
				case out <- evaluators.Event{
					Cluster: ev.Cluster,
					Kind:    ev.Kind,
					Object:  ev.Object,
					Deleted: ev.Type == k8scache.EventDeleted,
				}:
				case <-ctx.Done():
					return
				}
			}
		}()
		return out, cancel
	}

	pub := factoryPublisher{factory: factory, log: log}

	engine, err := evaluators.NewEngine(cfg, evals, pub, resolveSnapshot, subscribe)
	if err != nil {
		return fmt.Errorf("NewEngine: %w", err)
	}

	go func() {
		// The engine's first judgement goes out once the aggregator listens:
		// a row sent before its subscription reaches nobody.
		if err := aggregatorReady(ctx); err != nil {
			log.Warn("compliance: the evaluator engine does not start, the aggregator never subscribed", "err", err)
			return
		}
		if err := engine.Run(ctx); err != nil && ctx.Err() == nil {
			log.Warn("evaluators: engine.Run returned error", "err", err)
		}
	}()

	return nil
}

// evaluatorSet is the evaluators the engine runs.
func evaluatorSet(cfg evaluators.Config) []evaluators.Evaluator {
	return []evaluators.Evaluator{
		evaluators.OnPods(evaluators.NewHPAEvaluator(cfg)),
		evaluators.OnPods(evaluators.NewOTelEvaluator(cfg)),
		evaluators.OnPods(evaluators.NewHubbleEvaluator(cfg)),
		evaluators.OnPods(evaluators.NewHarborEvaluator(cfg)),
		evaluators.OnPods(evaluators.NewFluxEvaluator(cfg)),
		evaluators.NewBackupEvaluator(cfg),                       // rule B, CMP-111
		evaluators.OnPods(evaluators.NewStabilityEvaluator(cfg)), // stable-7d, CMP-114
		evaluators.NewCertificateEvaluator(cfg),                  // certificate-valid, CMP-114
		evaluators.NewGitOpsEvaluator(cfg),                       // gitops-in-sync, CMP-114
		evaluators.NewContinuityEvaluator(cfg),                   // continuity-healthy, CMP-113
	}
}

// factorySnapshot adapts k8scache.Factory.List to the evaluators.Snapshot
// read interface for a single clusterID.
type factorySnapshot struct {
	factory   *k8scache.Factory
	clusterID string
}

func (s *factorySnapshot) List(kindName string, sel labels.Selector) ([]*unstructured.Unstructured, error) {
	objs, _, err := s.factory.List(s.clusterID, kindName, sel)
	return objs, err
}

// factoryPublisher bridges evaluators.SyntheticReport to the Factory's
// SSE fanout (Factory.Publish takes a k8scache.Event).
type factoryPublisher struct {
	factory *k8scache.Factory
	log     *slog.Logger
}

func (p factoryPublisher) Publish(clusterID string, report evaluators.SyntheticReport) {
	ev, err := syntheticEvent(clusterID, report)
	if err != nil {
		p.log.Warn("evaluators: a report does not encode", "policy", report.Policy, "err", err)
		return
	}
	p.factory.Publish(ev)
}

// syntheticEvent is the event of one report: kind compliance-evaluator,
// the report's JSON as the object (policy, rule, result, resource,
// namespace, message, properties, evidence, nextChange, time), type
// DELETED for a withdrawn row and MODIFIED otherwise, at the report's time.
func syntheticEvent(clusterID string, report evaluators.SyntheticReport) (k8scache.Event, error) {
	raw, err := json.Marshal(report)
	if err != nil {
		return k8scache.Event{}, err
	}
	obj := &unstructured.Unstructured{}
	if err := json.Unmarshal(raw, &obj.Object); err != nil {
		return k8scache.Event{}, err
	}
	typ := k8scache.EventModified
	if report.Deleted {
		typ = k8scache.EventDeleted
	}
	return k8scache.Event{Cluster: clusterID, Kind: k8scache.KindComplianceEvaluator, Type: typ, Object: obj, At: report.Time.Time}, nil
}
