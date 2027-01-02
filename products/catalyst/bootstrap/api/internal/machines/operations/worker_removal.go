package operations

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/machines/apis/v1alpha1"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/machines/runner"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/machines/runresult"
)

// remove takes the machine out of the cluster: its workloads first, then the
// agent, the Node and the join secret, last the login of the platform. The
// MachineWorker goes when a run on the machine said that both are off it.
func (p *workerPass) remove(ctx context.Context) (ctrl.Result, error) {
	s := &p.w.Status
	if s.Job != nil {
		task := s.Job.Task
		doc, done, err := p.ended(ctx)
		if err != nil {
			return ctrl.Result{}, err
		}
		if !done {
			return p.say(ctx, v1alpha1.WorkerRemoving, WorkerReasonRunning, "the task "+task+" runs on the machine", workerLook)
		}
		well := succeeded(doc.Outcome)
		switch task {
		case runner.TaskWorkerCheck, runner.TaskWorkerJoin:
			well = true // what the removal does next is right after any end of it
		case runner.TaskWorkerLeave:
			s.Left = well
		case runner.TaskWorkerForget:
			// A broken run may have taken the login off before it ended: the
			// machine then refuses the next login, and that is the proof.
			if well || (s.ForgetBroken && doc.Outcome == runresult.AuthFailed && strings.HasPrefix(doc.Message, runner.MessageLoginRefused)) {
				return p.finish(ctx)
			}
			if doc.Outcome != runresult.AuthFailed && doc.Outcome != runresult.Unreachable {
				s.ForgetBroken = true
			}
		}
		if !well {
			if err := p.save(ctx); err != nil {
				return ctrl.Result{}, err
			}
			if task == runner.TaskWorkerLeave && doc.Outcome == runresult.Unreachable {
				// The cluster forgets a machine that does not answer; the machine
				// is still asked to leave when it answers again.
				if err := p.deleteNode(ctx); err != nil {
					return ctrl.Result{}, err
				}
			}
			return p.stopped(ctx, v1alpha1.WorkerRemoving, doc)
		}
		s.RetryAt = nil
		if err := p.save(ctx); err != nil {
			return ctrl.Result{}, err
		}
	}
	if ended, err := p.takeBack(ctx); err != nil {
		return ctrl.Result{}, err
	} else if !ended {
		// A machine that leaves could join again with it.
		return p.say(ctx, v1alpha1.WorkerRemoving, WorkerReasonNoGrant, "the controller join-tokens takes the join secret of the machine back; it ends by itself at "+
			s.Grant.ExpiresAt.UTC().Format(time.RFC3339), workerLook)
	}
	if !s.JoinStarted {
		// Nothing was changed on the machine: it stays enrolled as it was.
		return p.release(ctx)
	}
	if !s.Left {
		waits, err := p.moveAway(ctx)
		if err != nil {
			return ctrl.Result{}, err
		}
		if waits != "" && p.m == nil {
			// Nobody can ask a machine without a Machine to leave: when its Node is
			// silent too, nothing that runs there is known, and the Node goes. One
			// reading of a Node that is not ready is not that: its network may be
			// cut for a moment while a disruption budget holds a Pod there.
			n, mine, err := p.node(ctx)
			if err != nil {
				return ctrl.Result{}, err
			}
			if !mine || p.silent(n) {
				waits = ""
			}
		}
		if waits != "" {
			return p.say(ctx, v1alpha1.WorkerRemoving, WorkerReasonMoving, waits, workerLook)
		}
	}
	if s.Left || p.m == nil {
		if err := p.deleteNode(ctx); err != nil {
			return ctrl.Result{}, err
		}
		// Without a Machine nothing says how the machine is reached; a Machine
		// without a login was asked already. Only this object is left.
		if p.m == nil || !Enrolled(p.m) {
			return p.release(ctx)
		}
	}
	if s.RetryAt != nil && p.now().Before(s.RetryAt.Time) {
		return ctrl.Result{RequeueAfter: s.RetryAt.Sub(p.now())}, nil
	}
	s.RetryAt = nil
	if s.Left {
		return p.start(ctx, v1alpha1.WorkerRemoving, runner.TaskWorkerForget, 0)
	}
	return p.start(ctx, v1alpha1.WorkerRemoving, runner.TaskWorkerLeave, 0)
}

// moveAway closes the Node to new Pods and evicts the Pods that are there, the
// ones of DaemonSets and of the node itself excepted. It says what it waits for;
// "" means the machine can leave. An eviction respects a PodDisruptionBudget.
func (p *workerPass) moveAway(ctx context.Context) (string, error) {
	n, mine, err := p.node(ctx)
	if err != nil || !mine {
		return "", err
	}
	if err := p.keepApart(ctx, n, true); err != nil {
		return "", err
	}
	pods, err := p.podsOn(ctx, n.Name)
	if err != nil {
		return "", err
	}
	var held, going []string
	for i := range pods {
		pod := &pods[i]
		if !movable(pod) {
			continue
		}
		name := pod.Namespace + "/" + pod.Name
		if pod.DeletionTimestamp == nil {
			err := p.Client.SubResource("eviction").Create(ctx, pod, &policyv1.Eviction{
				ObjectMeta:    metav1.ObjectMeta{Namespace: pod.Namespace, Name: pod.Name},
				DeleteOptions: &metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &pod.UID}}})
			switch {
			case apierrors.IsTooManyRequests(err):
				held = append(held, name)
				continue
			case apierrors.IsNotFound(err), apierrors.IsConflict(err): // gone, or another Pod of that name
				continue
			case err != nil:
				return "", fmt.Errorf("evict the Pod %s: %w", name, err)
			}
		}
		going = append(going, name)
	}
	switch {
	case len(held) > 0:
		return "a disruption budget holds " + strconv.Itoa(len(held)) + " Pods on the machine: " + firstOf(held), nil
	case len(going) > 0 && !p.silent(n):
		return strconv.Itoa(len(going)) + " Pods are leaving the machine: " + firstOf(going), nil
	}
	// The kubelet of a silent machine ends no Pod: the cluster ends them with the Node.
	return "", nil
}

func movable(pod *corev1.Pod) bool {
	owner := metav1.GetControllerOf(pod)
	_, mirror := pod.Annotations[corev1.MirrorPodAnnotationKey]
	return !mirror && (owner == nil || owner.Kind != "DaemonSet") &&
		pod.Status.Phase != corev1.PodSucceeded && pod.Status.Phase != corev1.PodFailed
}

func firstOf(names []string) string {
	slices.Sort(names)
	if len(names) > 5 {
		return strings.Join(names[:5], ", ") + ", ..."
	}
	return strings.Join(names, ", ")
}

// deleteNode removes the Node of the machine, and only its own.
func (p *workerPass) deleteNode(ctx context.Context) error {
	n, mine, err := p.node(ctx)
	if err != nil || !mine {
		return err
	}
	if err := p.WorkerReconciler.remove(ctx, n, client.Preconditions{UID: &n.UID}); err != nil {
		return fmt.Errorf("delete the Node %s: %w", n.Name, err)
	}
	return nil
}

// finish records that the platform has no login on the machine any more, and
// lets the MachineWorker go.
func (p *workerPass) finish(ctx context.Context) (ctrl.Result, error) {
	if p.m != nil {
		patch, err := json.Marshal(map[string]any{
			"metadata": map[string]any{"resourceVersion": p.m.ResourceVersion},
			"status":   map[string]any{"hostKeys": nil, "pinnedFingerprint": nil},
		})
		if err != nil {
			return ctrl.Result{}, err
		}
		if err := p.Client.Status().Patch(ctx, p.mu.DeepCopy(), client.RawPatch(types.MergePatchType, patch)); client.IgnoreNotFound(err) != nil {
			return ctrl.Result{}, fmt.Errorf("record that the machine %s/%s has no login: %w", p.m.Namespace, p.m.Name, err)
		}
	}
	return p.release(ctx)
}

func (p *workerPass) release(ctx context.Context) (ctrl.Result, error) {
	controllerutil.RemoveFinalizer(p.u, v1alpha1.WorkerFinalizer)
	return ctrl.Result{}, client.IgnoreNotFound(p.Client.Update(ctx, p.u))
}
