package controller

// The watch of the Organizations' WorkerPools. A change of the workers an
// Organization asks for or has ready enqueues that Organization, so
// AgentRuntimeReady follows its workers, those lost later too, and no timer
// asks for them.
//
// The kind belongs to the agent platform. An installation without that platform
// does not serve it, and a controller that waits at its start for the informer
// of a kind nobody serves does not start. So this watch begins only when a
// reconcile has read the platform's release, and nothing waits for it.

import (
	"context"
	"sync"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/util/workqueue"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"

	"github.com/openova-io/openova/core/controllers/organization/internal/gitops"
)

// platformSeen tells the watch, once, that this installation has the agent
// platform.
type platformSeen struct {
	once sync.Once
	ch   chan struct{}
}

func newPlatformSeen() *platformSeen { return &platformSeen{ch: make(chan struct{})} }

// mark is called by every reconcile that has read the platform's release. A
// Reconciler that SetupWithManager did not wire has no watch to tell.
func (p *platformSeen) mark() {
	if p != nil {
		p.once.Do(func() { close(p.ch) })
	}
}

// agentWorkersSource is the controller's watch of the WorkerPools. It is a plain
// source, not a syncing one, so the controller's start does not wait for it. The
// source it starts looks for the kind until the API server serves it, and its
// first list enqueues the Organization of every pool that exists.
func (r *Reconciler) agentWorkersSource(c cache.Cache) source.Source {
	pools := source.Kind[client.Object](c, watchObject(workerPoolGVK),
		handler.EnqueueRequestsFromMapFunc(r.organizationsForWorkerPool), agentWorkersChanged())
	seen := r.agentPlatform
	return source.Func(func(ctx context.Context, q workqueue.TypedRateLimitingInterface[reconcile.Request]) error {
		go func() {
			select {
			case <-ctx.Done():
			case <-seen.ch:
				if err := pools.Start(ctx, q); err != nil {
					r.Log.Error(err, "watch the WorkerPools of the Organizations")
				}
			}
		}()
		return nil
	})
}

// organizationsForWorkerPool maps the WorkerPool that runs an Organization's
// agents to that Organization. Any other pool maps to nothing.
func (r *Reconciler) organizationsForWorkerPool(ctx context.Context, obj client.Object) []reconcile.Request {
	slug, ok := gitops.AgentWorkerPoolSlug(obj.GetNamespace(), obj.GetName())
	if !ok {
		return nil
	}
	return r.organizationsWithSlug(ctx, slug)
}

// agentWorkersChanged passes a create, a delete, and an update that changes the
// numbers agentWorkers reads or what holds the pool in its deletion.
func agentWorkersChanged() predicate.Funcs {
	return predicate.Funcs{
		UpdateFunc: func(e event.UpdateEvent) bool {
			oldWant, oldHave := workersOf(e.ObjectOld)
			newWant, newHave := workersOf(e.ObjectNew)
			return oldWant != newWant || oldHave != newHave || heldBy(e.ObjectOld) != heldBy(e.ObjectNew)
		},
		GenericFunc: func(event.GenericEvent) bool { return false },
	}
}

// workersOf is the number of workers a WorkerPool asks for and has ready.
func workersOf(obj client.Object) (want, have int64) {
	u, ok := obj.(*unstructured.Unstructured)
	if !ok || u == nil {
		return 0, 0
	}
	want, _, _ = unstructured.NestedInt64(u.Object, "spec", "replicas")
	have, _, _ = unstructured.NestedInt64(u.Object, "status", "readyReplicas")
	return want, have
}
