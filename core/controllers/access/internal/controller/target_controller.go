// Package controller holds the reconcilers of the access kinds (ADR-0033).
package controller

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	accessv1 "github.com/openova-io/openova/core/controllers/access/api/v1alpha1"
	"github.com/openova-io/openova/core/controllers/access/internal/kinds"
)

// SessionServiceAccount is the service account of every session pod
// (ADR-0033 decision A8; it carries no token).
const SessionServiceAccount = "access-session"

// SSHRoleFinalizer holds a target of kind ssh until its OpenBao SSH role is
// removed; it is put on the target after the role's first successful write,
// never before.
const SSHRoleFinalizer = "access.openova.io/ssh-role"

// Reasons of the target conditions.
const (
	reasonNamespaceNotAllowed = "NamespaceNotAllowed"
	reasonWriteFailed         = "ServiceAccountWriteFailed"
	reasonPresent             = "Present"
	reasonInvalid             = "Invalid"
	reasonRoleWriteFailed     = "RoleWriteFailed"
	reasonWritten             = "Written"
)

// Roles writes and removes the OpenBao SSH role of a target of kind ssh;
// *openbao.Client is one, logged in as the controller.
type Roles interface {
	Write(ctx context.Context, path string, in any) error
	Delete(ctx context.Context, path string) error
}

// TargetReconciler checks an AccessTarget and makes sure that the service
// account of its session pods exists. The session pods of kind pod run in
// SessionNamespace (decision A10), those of kind ssh in the target's own
// namespace. For a target of kind ssh it writes the OpenBao SSH role its
// sessions are issued certificates by, and removes it when the target is
// deleted. It writes only the status and the finalizer of a target.
type TargetReconciler struct {
	client.Client
	// Reader reads the service account past the cache, so the controller
	// needs get on service accounts and neither list nor watch.
	Reader           client.Reader
	SessionNamespace string
	// DeniedNamespaces are the namespaces a target of any kind may not be in
	// (chart value access.session.deniedTargetNamespaces).
	DeniedNamespaces []string
	// Roles writes the SSH roles of the targets of kind ssh.
	Roles Roles
}

// state is the state of one condition.
type state struct {
	typ     string
	status  metav1.ConditionStatus
	reason  string
	message string
}

func holds(typ, reason, message string) state {
	return state{typ, metav1.ConditionTrue, reason, message}
}
func fails(typ, reason, message string) state {
	return state{typ, metav1.ConditionFalse, reason, message}
}

// Reconcile sets the conditions ServiceAccountReady, CredentialRoleReady (kind
// ssh) and Ready of one target; Ready is True when each other one is, and
// otherwise carries the reason and message of the first that is not. The
// service account access-session is the session namespace's for kind pod and
// the target's own namespace's for kinds ssh and database, whose session pods
// run beside the target.
func (r *TargetReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var t accessv1.AccessTarget
	if err := r.Get(ctx, req.NamespacedName, &t); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if !t.DeletionTimestamp.IsZero() {
		return ctrl.Result{}, r.release(ctx, &t)
	}
	before := t.DeepCopy().Status
	ns := r.SessionNamespace
	if t.Spec.Kind == accessv1.KindSSH || t.Spec.Kind == accessv1.KindDatabase {
		ns = t.Namespace
	}
	var failed []error
	sa := holds(accessv1.ConditionServiceAccountReady, reasonPresent, fmt.Sprintf("service account %s/%s exists", ns, SessionServiceAccount))
	refused := ""
	if slices.Contains(r.DeniedNamespaces, t.Namespace) {
		refused = fmt.Sprintf("a target of kind %s may not be in namespace %s (access.session.deniedTargetNamespaces)", t.Spec.Kind, t.Namespace)
		sa = fails(sa.typ, reasonNamespaceNotAllowed, refused)
	} else if err := r.ensureServiceAccount(ctx, ns); err != nil {
		failed = append(failed, err)
		sa = fails(sa.typ, reasonWriteFailed, err.Error())
	}
	conds := []state{sa}
	if t.Spec.Kind == accessv1.KindSSH {
		role, err := r.role(ctx, &t, refused)
		conds, failed = append(conds, role), append(failed, err)
	}
	ready := holds(accessv1.ConditionReady, reasonPresent, "")
	for _, c := range conds {
		ready.message = strings.TrimPrefix(ready.message+"; "+c.message, "; ")
		if c.status != metav1.ConditionTrue {
			ready = fails(ready.typ, c.reason, c.message)
			break
		}
	}
	for _, c := range append(conds, ready) {
		meta.SetStatusCondition(&t.Status.Conditions, metav1.Condition{
			Type: c.typ, Status: c.status, Reason: c.reason, Message: c.message, ObservedGeneration: t.Generation,
		})
	}
	t.Status.ObservedGeneration = t.Generation
	if !equality.Semantic.DeepEqual(before, t.Status) {
		if err := r.Status().Update(ctx, &t); err != nil {
			failed = append(failed, err)
		}
	}
	return ctrl.Result{}, errors.Join(failed...)
}

// rolePath is the OpenBao path of the SSH role of a target.
func rolePath(t *accessv1.AccessTarget) string { return "ssh/roles/" + kinds.SSHRole(t) }

// role writes the SSH role of a target of kind ssh, then puts its finalizer on
// the target, and records the role's name in the status. A target that is
// refused its namespace, or is not valid, holds no role: one written before
// is removed and the status names none.
func (r *TargetReconciler) role(ctx context.Context, t *accessv1.AccessTarget, refused string) (state, error) {
	c := fails(accessv1.ConditionRoleReady, reasonNamespaceNotAllowed, refused)
	if k, _ := kinds.Get(accessv1.KindSSH); refused == "" {
		errs := k.Validate(t)
		if len(errs) == 0 {
			return r.writeRole(ctx, t)
		}
		c = fails(c.typ, reasonInvalid, "the target is not valid, so it holds no OpenBao role: "+errs.ToAggregate().Error())
	}
	if controllerutil.ContainsFinalizer(t, SSHRoleFinalizer) {
		if err := r.Roles.Delete(ctx, rolePath(t)); err != nil {
			return fails(c.typ, reasonRoleWriteFailed, err.Error()), err
		}
	}
	t.Status.OpenbaoRole = ""
	return c, nil
}

// writeRole writes the role of a valid target of kind ssh, then puts the
// finalizer on the target if it is not there: a write that fails leaves no
// finalizer, so a target whose role was never written is deleted at once. A
// target deleted between a first write and its finalizer leaves that role in
// OpenBao; the pass that failed to put the finalizer on is retried, so that
// window is the one of a conflict or a refused patch.
//
// The role is written on every pass of the target, and a pass is run by an
// event of the target (or a retry after a failed pass) alone, with no timer:
// a role changed or removed in OpenBao by hand is put back at the target's
// next event, not before.
func (r *TargetReconciler) writeRole(ctx context.Context, t *accessv1.AccessTarget) (state, error) {
	const typ = accessv1.ConditionRoleReady
	if err := r.Roles.Write(ctx, rolePath(t), kinds.SSHRolePayload(t)); err != nil {
		return fails(typ, reasonRoleWriteFailed, err.Error()), err
	}
	if !controllerutil.ContainsFinalizer(t, SSHRoleFinalizer) {
		if err := r.storeFinalizer(ctx, t, controllerutil.AddFinalizer); err != nil {
			err = fmt.Errorf("add the finalizer %s after the OpenBao role %s was written: %w", SSHRoleFinalizer, rolePath(t), err)
			return fails(typ, reasonRoleWriteFailed, err.Error()), err
		}
	}
	t.Status.OpenbaoRole = kinds.SSHRole(t)
	return holds(typ, reasonWritten, fmt.Sprintf("OpenBao role %s signs user certificates of 5 minutes for %s",
		rolePath(t), strings.Join(t.Spec.SSH.Principals, ", "))), nil
}

// release removes the SSH role of a deleted target, then its finalizer; a
// removal that fails keeps the finalizer and is retried.
func (r *TargetReconciler) release(ctx context.Context, t *accessv1.AccessTarget) error {
	if !controllerutil.ContainsFinalizer(t, SSHRoleFinalizer) {
		return nil
	}
	if err := r.Roles.Delete(ctx, rolePath(t)); err != nil {
		return fmt.Errorf("remove the OpenBao role %s of the deleted target %s/%s: %w", rolePath(t), t.Namespace, t.Name, err)
	}
	return r.storeFinalizer(ctx, t, controllerutil.RemoveFinalizer)
}

// storeFinalizer adds or removes (change) the finalizer SSHRoleFinalizer and
// stores that change alone, by a merge patch of metadata.finalizers that
// carries the resource version of t: the API server applies it to the target
// it holds, so no spec is sent (a whole typed object would send a spec
// without the values its omitempty fields drop, an explicit empty
// spec.ssh.hostKey or reviewerGroups, which the writer lock
// access-kinds-writers refuses as a change of the spec). A target changed
// since t was read is a conflict, and the pass is retried.
func (r *TargetReconciler) storeFinalizer(ctx context.Context, t *accessv1.AccessTarget, change func(client.Object, string) bool) error {
	before := t.DeepCopy()
	change(t, SSHRoleFinalizer)
	if err := r.Patch(ctx, t, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{})); err != nil {
		t.Finalizers = before.Finalizers
		return err
	}
	return nil
}

// ensureServiceAccount creates the session service account in namespace when
// it is absent.
func (r *TargetReconciler) ensureServiceAccount(ctx context.Context, namespace string) error {
	key := types.NamespacedName{Namespace: namespace, Name: SessionServiceAccount}
	var sa corev1.ServiceAccount
	err := r.Reader.Get(ctx, key, &sa)
	if err == nil || !apierrors.IsNotFound(err) {
		return err
	}
	no := false
	sa = corev1.ServiceAccount{
		ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace, Labels: map[string]string{
			"app.kubernetes.io/managed-by": "access-controller",
		}},
		AutomountServiceAccountToken: &no,
	}
	if err := r.Create(ctx, &sa); err != nil && !apierrors.IsAlreadyExists(err) {
		return fmt.Errorf("create service account %s: %w", key, err)
	}
	return nil
}

// SetupWithManager registers the reconciler.
func (r *TargetReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).Named("accesstarget").For(&accessv1.AccessTarget{}).Complete(r)
}
