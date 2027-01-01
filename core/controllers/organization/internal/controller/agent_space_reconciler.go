package controller

import (
	"context"
	"fmt"
	"time"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/workqueue"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrlcontroller "sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	orgapi "github.com/openova-io/openova/core/controllers/organization/internal/orgapi"
)

// AgentSpaceRetry is the longest pause of the controller's back-off before a
// space that could not be written, or removed, is tried again. The back-off
// starts at one second.
const AgentSpaceRetry = 30 * time.Second

// AgentSpaceReconciler writes each Organization's space on the agent platform
// of kit slot 86 and the grants of that space (agent_space.go, AIP-204). It
// runs in a Pod of its own (`organization-controller --agent-space`), never
// in the Organization reconciler's: the writer authenticates with a Pod
// certificate whose signer is the agent platform's own controller, and the
// kubelet does not start a Pod until that certificate is issued. Inside the
// Organization reconciler's Pod an agent platform that is absent, not Ready or
// switched off kept that Pod from starting, so no Organization was created at
// all. Here it only delays the space.
//
// It writes no status: the Organization reconciler owns the whole status and
// replaces it on every write (patchStatus), so a condition written here would
// be removed there and the two would wake each other. A space that cannot be
// written is an error of the reconcile, which the controller logs and tries
// again; a space whose namespace is not there yet waits for the watch on
// namespaces. The Organization's Ready waits for neither. Its only write to the Organization is its finalizer, by a patch of
// metadata.finalizers with the resourceVersion of the read (patchFinalizers),
// so it never loses the other reconciler's finalizers.
type AgentSpaceReconciler struct {
	client.Client
	Spaces *AgentSpaceWriter
	Log    logr.Logger
}

// SetupWithManager registers the reconciler; the writer comes from
// CATALYST_AGENT_SPACE_API_URL when Spaces is nil, and the setup fails without
// one, since this reconciler has nothing else to do.
func (r *AgentSpaceReconciler) SetupWithManager(mgr ctrl.Manager) error {
	if r.Spaces == nil {
		r.Spaces = NewAgentSpaceWriterFromEnv(mgr.GetAPIReader(), mgr.GetClient())
	}
	if r.Spaces == nil {
		return fmt.Errorf("%s is empty: the agent-space reconciler has no agent platform to write to", AgentSpaceAPIURLEnv)
	}
	return ctrl.NewControllerManagedBy(mgr).
		Named("organization-agent-space").
		For(&orgapi.Organization{}).
		Watches(&corev1.Namespace{}, handler.EnqueueRequestsFromMapFunc(r.organizationsOfNamespace)).
		WithOptions(ctrlcontroller.Options{RateLimiter: workqueue.NewTypedItemExponentialFailureRateLimiter[reconcile.Request](time.Second, AgentSpaceRetry)}).
		Complete(r)
}

// organizationsOfNamespace names the Organization whose slug is the
// namespace's name: its space's grants wait for that namespace.
func (r *AgentSpaceReconciler) organizationsOfNamespace(ctx context.Context, ns client.Object) []reconcile.Request {
	var orgs orgapi.OrganizationList
	if err := r.List(ctx, &orgs); err != nil {
		r.Log.Error(err, "list the Organizations of a namespace", "namespace", ns.GetName())
		return nil
	}
	var out []reconcile.Request
	for i := range orgs.Items {
		if orgs.Items[i].Spec.Slug == ns.GetName() {
			out = append(out, reconcile.Request{NamespacedName: types.NamespacedName{Name: orgs.Items[i].Name}})
		}
	}
	return out
}

// Reconcile adds the finalizer before the space is written, writes the space
// and its grants, and on delete removes them before it drops the finalizer.
func (r *AgentSpaceReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var org orgapi.Organization
	if err := r.Get(ctx, req.NamespacedName, &org); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if !org.DeletionTimestamp.IsZero() {
		if !containsFinalizer(org.Finalizers, AgentSpaceFinalizer) {
			return ctrl.Result{}, nil
		}
		// A teardown that failed, or that waits for the snapshot store, is not
		// done: it is an error, retried by the controller's back-off, and the
		// finalizer holds the Organization until it is done.
		wait, err := r.Spaces.Teardown(ctx, &org)
		if err != nil {
			return ctrl.Result{}, fmt.Errorf("agent-space teardown: %w", err)
		}
		if wait > 0 {
			return ctrl.Result{}, fmt.Errorf("agent-space teardown: the snapshots are removed and are read again in %s, before the Organization goes", wait.Round(time.Second))
		}
		if _, err := patchFinalizers(ctx, r.Client, &org, removeAgentSpaceFinalizer); err != nil {
			return ctrl.Result{}, fmt.Errorf("remove agent-space finalizer: %w", err)
		}
		return ctrl.Result{}, nil
	}
	changed, err := patchFinalizers(ctx, r.Client, &org, ensureAgentSpaceFinalizer)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("add agent-space finalizer: %w", err)
	}
	if changed {
		return ctrl.Result{Requeue: true}, nil
	}
	// Pending means the Organization's namespace is not there yet: its
	// creation wakes this reconciler (organizationsOfNamespace).
	pending, err := r.Spaces.Ensure(ctx, &org)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("agent space of slug %s not written: %w", org.Spec.Slug, err)
	}
	if pending {
		r.Log.Info("agent space written, its grants wait for the namespace", "organization", org.Name, "namespace", org.Spec.Slug)
	}
	return ctrl.Result{}, nil
}
