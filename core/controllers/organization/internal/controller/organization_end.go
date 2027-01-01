package controller

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	toolscache "k8s.io/client-go/tools/cache"
	"k8s.io/client-go/util/workqueue"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrlcontroller "sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"

	"github.com/openova-io/openova/core/controllers/organization/internal/gitops"
	orgapi "github.com/openova-io/openova/core/controllers/organization/internal/orgapi"
	"github.com/openova-io/openova/core/controllers/pkg/orgend"
	"github.com/openova-io/openova/core/controllers/pkg/orgsignin"
)

// endRetry is the longest pause of the back-off before an end the bus did not
// take is sent again; the first pause is one second.
const endRetry = time.Minute

// NewEndOutbox is the outbox in the controller's own namespace.
func NewEndOutbox(mgr ctrl.Manager, namespace string) *orgend.Outbox {
	if namespace = strings.TrimSpace(namespace); namespace == "" {
		namespace = gitops.DefaultControllerNamespace
	}
	return &orgend.Outbox{Writer: mgr.GetClient(), Reader: mgr.GetAPIReader(), Namespace: namespace}
}

// recordEnd writes the end of an Organization into the outbox.
func (r *Reconciler) recordEnd(ctx context.Context, org *orgapi.Organization) error {
	if r.Ends == nil {
		return nil
	}
	slug := org.Spec.Slug
	if slug == "" {
		slug = org.Name
	}
	if err := r.Ends.Record(ctx, slug, strings.TrimSpace(org.Labels[orgsignin.TenantIDLabel]), org.UID); err != nil {
		return fmt.Errorf("record the end of Organization %s: %w", org.Name, err)
	}
	return nil
}

// OrganizationEndReconciler sends the recorded ends of Organizations
// (package orgend). A request is the key of one entry. Three things wake it: a
// change of the outbox, which is also every start of the controller, and the
// end of a namespace or an Organization an entry waits for. An entry the bus
// did not take comes again by the back-off of the queue.
type OrganizationEndReconciler struct {
	Relay *orgend.Relay
	Log   logr.Logger

	// entries lists the keys of the outbox the informer holds.
	entries func() []string
}

// SetupWithManager registers the reconciler and the informer of the outbox.
func (r *OrganizationEndReconciler) SetupWithManager(mgr ctrl.Manager) error {
	inf, err := newConfigMapInformer(mgr.GetConfig(), r.Relay.Namespace, orgend.ConfigMapName)
	if err != nil {
		return err
	}
	if err := mgr.Add(manager.RunnableFunc(func(ctx context.Context) error {
		inf.Run(ctx.Done())
		return nil
	})); err != nil {
		return fmt.Errorf("run the informer of the ended Organizations: %w", err)
	}
	r.entries = func() []string { return entriesOf(inf.GetStore()) }
	ofName := handler.EnqueueRequestsFromMapFunc(r.ofName)
	return ctrl.NewControllerManagedBy(mgr).
		Named("organization-end").
		WatchesRawSource(&source.Informer{Informer: inf, Handler: handler.EnqueueRequestsFromMapFunc(r.ofOutbox)}).
		Watches(&corev1.Namespace{}, ofName).
		Watches(&orgapi.Organization{}, ofName).
		WithOptions(ctrlcontroller.Options{RateLimiter: workqueue.NewTypedItemExponentialFailureRateLimiter[reconcile.Request](time.Second, endRetry)}).
		Complete(r)
}

func entriesOf(store toolscache.Store) []string {
	var keys []string
	for _, o := range store.List() {
		if cm, ok := o.(*corev1.ConfigMap); ok {
			for key := range cm.Data {
				keys = append(keys, key)
			}
		}
	}
	return keys
}

func (r *OrganizationEndReconciler) ofOutbox(_ context.Context, o client.Object) []reconcile.Request {
	cm, ok := o.(*corev1.ConfigMap)
	if !ok {
		return nil
	}
	var out []reconcile.Request
	for key := range cm.Data {
		out = append(out, endRequest(key))
	}
	return out
}

// ofName names the entries that wait for a namespace or an Organization; both
// carry the slug as their name.
func (r *OrganizationEndReconciler) ofName(_ context.Context, o client.Object) []reconcile.Request {
	var out []reconcile.Request
	for _, key := range r.entries() {
		if orgend.SlugOf(key) == o.GetName() {
			out = append(out, endRequest(key))
		}
	}
	return out
}

func endRequest(key string) reconcile.Request {
	return reconcile.Request{NamespacedName: types.NamespacedName{Name: key}}
}

// Reconcile sends one entry as far as it can go now.
func (r *OrganizationEndReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	if err := r.Relay.Send(ctx, req.Name); err != nil {
		return ctrl.Result{}, fmt.Errorf("the end of an Organization is not sent yet: %w", err)
	}
	r.Log.V(1).Info("the end of an Organization is sent, or waits for its namespace", "entry", req.Name)
	return ctrl.Result{}, nil
}
