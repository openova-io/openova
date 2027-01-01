package controller

// The watch of the websites' databases (SVC-672). On a Sovereign of more than
// one region plan-storage holds the disks of the copies the platform adds
// (platform_standbys.go), and it can hold them only once the database exists:
// a website is ordered, its database is made, and its copies need the larger
// quota a moment later. A Ready Organization is not read again for an hour, so
// the change of those copies itself enqueues the Organization.
//
// The kind belongs to the database operator. The source is a plain one, not a
// syncing one: the controller's start does not wait for it, and it looks for
// the kind until the API server serves it. Its first list enqueues the
// Organization of every such database.

import (
	"context"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/util/workqueue"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"
)

// databasesSource is the controller's watch of the databases.
func (r *Reconciler) databasesSource(c cache.Cache) source.Source {
	databases := source.Kind[client.Object](c, watchObject(cnpgClusterGVK),
		handler.EnqueueRequestsFromMapFunc(r.organizationsForDatabase), addedCopiesChanged())
	return source.Func(func(ctx context.Context, q workqueue.TypedRateLimitingInterface[reconcile.Request]) error {
		return databases.Start(ctx, q)
	})
}

// organizationsForDatabase maps a database to the Organization whose slug is
// its namespace. A database of the platform itself maps to nothing.
func (r *Reconciler) organizationsForDatabase(ctx context.Context, obj client.Object) []reconcile.Request {
	return r.organizationsWithSlug(ctx, obj.GetNamespace())
}

// addedCopiesChanged passes the create and the delete of a database with added
// copies, and an update that changes what they need.
func addedCopiesChanged() predicate.Funcs {
	return predicate.Funcs{
		CreateFunc: func(e event.CreateEvent) bool { return copiesOf(e.Object) != copiesOf(nil) },
		DeleteFunc: func(e event.DeleteEvent) bool { return copiesOf(e.Object) != copiesOf(nil) },
		UpdateFunc: func(e event.UpdateEvent) bool { return copiesOf(e.ObjectOld) != copiesOf(e.ObjectNew) },
		GenericFunc: func(event.GenericEvent) bool {
			return false
		},
	}
}

// copiesOf is what the pass counts for one database, as text to compare. A
// size that cannot be read differs from every size: the pass reports it.
func copiesOf(obj client.Object) string {
	u, ok := obj.(*unstructured.Unstructured)
	if !ok || u == nil {
		return "0"
	}
	sum, err := addedCopiesStorage(u)
	if err != nil {
		return err.Error()
	}
	return sum.String()
}
