package controller

// The removal of an Organization waits for its agent workers (CTL-830). They run
// in the agent platform's namespace, not in the Organization's, so the prune of
// the Organization's namespace does not take them: Flux uninstalls the
// Organization's agent runtime, and that removes them. Either can stay in its
// deletion, so the teardown reads both back, names in the Organization's status
// what is still there and what holds it, and ends only when both are gone.

import (
	"context"
	"fmt"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/openova-io/openova/core/controllers/organization/internal/gitops"
	orgapi "github.com/openova-io/openova/core/controllers/organization/internal/orgapi"
)

// AgentWorkersWaitReason is the reason of condition TeardownConditionType while
// the Organization's agent workers, or the release that removes them, are there.
const AgentWorkersWaitReason = "WaitingForAgentWorkers"

// agentWorkersWaitSafety is when a waiting deletion looks again although no
// event of the workers or their release arrived. The watches wake it before that.
const agentWorkersWaitSafety = 10 * time.Minute

// awaitAgentWorkersGone returns nil only when the API server answers that the
// HelmRelease of the Organization's agent runtime and the WorkerPool of its
// agents do not exist, or that it does not serve their kinds. While one is there
// the answer is a *fluxPruneWait that names it and what holds it; a read that
// failed is an error. Unlike the wait for the Keycloak release this one has no
// end: workers that stay are never reported as removed.
func (r *Reconciler) awaitAgentWorkersGone(ctx context.Context, org *orgapi.Organization) error {
	if r.Client == nil {
		return nil
	}
	slug := org.Spec.Slug
	release := client.ObjectKey{Namespace: slug, Name: gitops.AgentRuntimeChart}
	var workers client.ObjectKey
	workers.Namespace, workers.Name = gitops.AgentWorkerPool(slug)

	var there []string
	for _, o := range []struct {
		gvk schema.GroupVersionKind
		key client.ObjectKey
	}{{helmReleaseGVK, release}, {workerPoolGVK, workers}} {
		obj := watchObject(o.gvk)
		err := r.runtimeReader().Get(ctx, o.key, obj)
		if apierrors.IsNotFound(err) || meta.IsNoMatchError(err) || isNoKindMatch(err) {
			continue
		}
		if err != nil {
			return fmt.Errorf("read the %s %s of the Organization's agent workers: %w", o.gvk.Kind, o.key, err)
		}
		if o.gvk == workerPoolGVK {
			// A controller that restarted during the deletion may have
			// reconciled nothing else that begins the watch of the pools.
			r.agentPlatform.mark()
		}
		there = append(there, fmt.Sprintf("%s %s in namespace %s (%s)", o.gvk.Kind, o.key.Name, o.key.Namespace, heldBy(obj)))
	}
	if len(there) == 0 {
		return nil
	}
	return &fluxPruneWait{
		reason:   AgentWorkersWaitReason,
		deadline: time.Now().Add(agentWorkersWaitSafety),
		msg:      "waiting for the Organization's agent workers to go; still there: " + strings.Join(there, "; "),
	}
}

// heldBy says why an object that is to go is still there: its deletion has not
// begun, or the finalizers that hold it and, when its Ready condition is False,
// that condition's words, which for a HelmRelease are those of a failed
// uninstall. It holds no time of its own, so it changes only when the object does.
func heldBy(obj client.Object) string {
	if obj == nil || obj.GetDeletionTimestamp().IsZero() {
		return "its deletion has not begun"
	}
	held := "it is being deleted"
	if f := obj.GetFinalizers(); len(f) > 0 {
		held += " and is held by the finalizers " + strings.Join(f, ", ")
	}
	if u, ok := obj.(*unstructured.Unstructured); ok {
		if c := helmReleaseReadyCondition(u); c != nil && c.status == "False" {
			held += fmt.Sprintf("; it reports %s: %s", c.reason, strings.TrimSpace(c.message))
		}
	}
	return held
}
