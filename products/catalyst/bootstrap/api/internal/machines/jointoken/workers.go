package jointoken

import (
	"context"
	"errors"
	"fmt"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/machines/apis/v1alpha1"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/machines/runner"
)

// WorkerLife is how long the token of one enrolled machine is good: the time
// its join may take, with what a Job waits for before it starts. It is taken
// back as soon as the machine's Node is there.
const WorkerLife = 2 * time.Hour

// Vault is the store the runner reads a machine's token from: every write lands
// as a version of its own, and a version is destroyed for good.
type Vault interface {
	Current(ctx context.Context, path string) (version int64, living bool, err error)
	Write(ctx context.Context, path string, cas int64, data map[string]string) error
	Destroy(ctx context.Context, path string, version int64) error
}

// Workers makes the join token of one machine when its MachineWorker asks for
// one, and takes it back when it asks no more. The operations controller alone
// writes status.joinRequestedAt, this one alone status.grant; both write the
// status whole with the version they read, so neither undoes the other.
//
// The grant is written before the token is made, and completed with the version
// of the entry after: a grant without a version is a token that may or may not
// be there, and it is taken back before another is made.
type Workers struct {
	Cluster
	Vault  Vault // nil on an installation without OpenBao: no token is made
	Events record.EventRecorder
}

// SetupWithManager registers the controller.
func (r *Workers) SetupWithManager(mgr ctrl.Manager) error {
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(v1alpha1.MachineWorkerKind)
	return ctrl.NewControllerManagedBy(mgr).Named("machine-worker-join-token").For(u).Complete(r)
}

// Reconcile makes one step.
func (r *Workers) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(v1alpha1.MachineWorkerKind)
	if err := r.Client.Get(ctx, req.NamespacedName, u); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	w, err := v1alpha1.MachineWorkerFromUnstructured(u)
	if err != nil {
		return ctrl.Result{}, err
	}
	g := w.Status.Grant
	asked := w.Status.JoinRequestedAt != nil && w.DeletionTimestamp == nil
	switch {
	case g == nil && asked:
		err = r.make(ctx, u, w)
	case g != nil && (!asked || g.Version == 0):
		err = r.takeBack(ctx, u, w)
	}
	if err != nil && r.Events != nil {
		r.Events.Event(u, corev1.EventTypeWarning, "JoinTokenFailed", err.Error())
	}
	return ctrl.Result{}, err
}

func (r *Workers) make(ctx context.Context, u *unstructured.Unstructured, w *v1alpha1.MachineWorker) error {
	if r.Vault == nil {
		return errors.New("no address of OpenBao is configured, where a machine gets its join secret from")
	}
	t, err := newToken(r.now().Add(WorkerLife))
	if err != nil {
		return err
	}
	full, err := r.full(t)
	if err != nil {
		return err
	}
	w.Status.Grant = &v1alpha1.WorkerGrant{TokenID: t.id, ExpiresAt: metav1.NewTime(t.end)}
	if err := r.save(ctx, u, w); err != nil {
		return err
	}
	if err := r.store(ctx, t, "joins the machine of MachineWorker "+w.Name); err != nil {
		return err
	}
	path := runner.WorkerSecret(runner.Ref(w.Spec.MachineRef))
	version, _, err := r.Vault.Current(ctx, path)
	if err != nil {
		return fmt.Errorf("read the versions of the join secret of MachineWorker %s: %w", w.Name, err)
	}
	if err := r.Vault.Write(ctx, path, version, map[string]string{TokenKey: full}); err != nil {
		return fmt.Errorf("store the join secret of MachineWorker %s: %w", w.Name, err)
	}
	w.Status.Grant.Version = version + 1
	return r.save(ctx, u, w)
}

// takeBack ends the token first, so that nothing opens any more, and then
// destroys the entry it was read from.
func (r *Workers) takeBack(ctx context.Context, u *unstructured.Unstructured, w *v1alpha1.MachineWorker) error {
	g := w.Status.Grant
	if g.TokenID != "" {
		if err := r.remove(ctx, g.TokenID); err != nil {
			return err
		}
	}
	path, version := runner.WorkerSecret(runner.Ref(w.Spec.MachineRef)), g.Version
	if version == 0 && r.Vault != nil {
		current, living, err := r.Vault.Current(ctx, path)
		if err != nil {
			return fmt.Errorf("read the versions of the join secret of MachineWorker %s: %w", w.Name, err)
		}
		if living {
			version = current
		}
	}
	if version > 0 {
		if r.Vault == nil {
			return errors.New("no address of OpenBao is configured, where the join secret is destroyed")
		}
		if err := r.Vault.Destroy(ctx, path, version); err != nil {
			return fmt.Errorf("destroy the join secret of MachineWorker %s: %w", w.Name, err)
		}
	}
	w.Status.Grant = nil
	return r.save(ctx, u, w)
}

// save writes the status with the version that was read.
func (r *Workers) save(ctx context.Context, u *unstructured.Unstructured, w *v1alpha1.MachineWorker) error {
	next, err := v1alpha1.MachineWorkerToUnstructured(w)
	if err != nil {
		return err
	}
	status, _, err := unstructured.NestedMap(next.Object, "status")
	if err != nil {
		return err
	}
	u.Object["status"] = status
	if err := r.Client.Status().Update(ctx, u); err != nil {
		return fmt.Errorf("write the status of MachineWorker %s: %w", w.Name, err)
	}
	return nil
}
