package controller

import (
	"context"
	"fmt"
	"time"

	"github.com/go-logr/logr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	orgapi "github.com/openova-io/openova/core/controllers/organization/internal/orgapi"
)

// AgentSpaceRetry is how soon a space that could not be written, or whose
// namespace is not there yet, is tried again.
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
// written is logged and tried again; the Organization's Ready does not wait
// for it. Its only write to the Organization is its finalizer, by a patch of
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
		Complete(r)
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
		// A failed teardown is retried by the manager's back-off; the
		// finalizer holds the Organization until it is done.
		if err := r.Spaces.Teardown(ctx, &org); err != nil {
			return ctrl.Result{}, fmt.Errorf("agent-space teardown: %w", err)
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
	// Pending means the Organization's namespace is not there yet.
	pending, err := r.Spaces.Ensure(ctx, &org)
	if err != nil {
		r.Log.Error(err, "agent space not written", "organization", org.Name, "slug", org.Spec.Slug)
		return ctrl.Result{RequeueAfter: AgentSpaceRetry}, nil
	}
	if pending {
		return ctrl.Result{RequeueAfter: AgentSpaceRetry}, nil
	}
	return ctrl.Result{}, nil
}
