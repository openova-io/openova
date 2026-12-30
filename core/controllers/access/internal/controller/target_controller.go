// Package controller holds the reconcilers of the access kinds (ADR-0033).
package controller

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/yaml"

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

// LibraryFinalizer holds a target of kind rdp until its OpenBao LDAP library
// set is removed; it is put on after the set's first successful write.
const LibraryFinalizer = "access.openova.io/ldap-library"

// Reasons of the target conditions.
const (
	reasonNamespaceNotAllowed = "NamespaceNotAllowed"
	reasonWriteFailed         = "ServiceAccountWriteFailed"
	reasonPresent             = "Present"
	reasonInvalid             = "Invalid"
	reasonRoleWriteFailed     = "RoleWriteFailed"
	reasonWritten             = "Written"
	reasonAccountNotAllowed   = "AccountNotAllowed"
	reasonAccountInUse        = "AccountInUse"
	reasonReadFailed          = "ReadFailed"
	reasonMachineNotFound     = "MachineNotFound"
	reasonMachineNotReady     = "MachineNotReady"
	reasonResolved            = "Resolved"
)

// machineGVK is the kind an SSH target names in ssh.machineRef; its definition
// is platform/machine-operations/chart/crds/machines.yaml, which a Sovereign
// may not have installed. The controller reads it with get alone.
var machineGVK = schema.GroupVersionKind{Group: "machines.openova.io", Version: "v1alpha1", Kind: "Machine"}

// machinePoll is how often a target that names a Machine is read again, so a
// changed address reaches status.machine; nothing watches Machines.
const machinePoll = time.Minute

// conditionListRead is on a target only while its passes cannot read the list.
const conditionListRead = "AccountListRead"

// AccountsConfigMap, in the controller's own namespace, holds at AccountsKey
// the list (access.rdp.accounts); the target reconciler watches it by name.
const AccountsConfigMap, AccountsKey = "access-rdp-accounts", "accounts.yaml"

// Accounts is the list (access.rdp.accounts, names in lower case) of the
// accounts each namespace may lend to its targets of kind rdp; writing a set
// checks its accounts in, so a namespace the list does not name lends none.
type Accounts struct {
	byNS map[string]map[string]bool
}

// ParseAccounts reads the list (YAML, namespace to account names) and refuses
// an account listed for two namespaces, in any case.
func ParseAccounts(raw []byte) (*Accounts, error) {
	var in map[string][]string
	if err := yaml.UnmarshalStrict(raw, &in); err != nil {
		return nil, err
	}
	a, owner := &Accounts{byNS: map[string]map[string]bool{}}, map[string]string{}
	for _, ns := range slices.Sorted(maps.Keys(in)) {
		a.byNS[ns] = map[string]bool{}
		for _, name := range in[ns] {
			n := strings.ToLower(name)
			if o, ok := owner[n]; ok && o != ns {
				return nil, fmt.Errorf("the account %s is listed for namespace %s and namespace %s; an account may be lent by one namespace only", name, o, ns)
			}
			owner[n], a.byNS[ns][n] = ns, true
		}
	}
	return a, nil
}

// Allowed says whether namespace ns may lend the account name.
func (a *Accounts) Allowed(ns, name string) bool {
	return a != nil && a.byNS[ns][strings.ToLower(name)]
}

var errUnread = errors.New("the list of accounts (ConfigMap " + AccountsConfigMap + ") could not be read, so the target keeps its library set and its status until a pass reads it")

// accounts reads the list. A missing one, or one that does not parse, is nil
// (lends none); any other error of the read is errUnread, so that a hiccup of
// the API server does not delete the sets of the running sessions.
func (r *TargetReconciler) accounts(ctx context.Context) (*Accounts, error) {
	var cm corev1.ConfigMap
	err := r.Get(ctx, types.NamespacedName{Namespace: r.SessionNamespace, Name: AccountsConfigMap}, &cm)
	var a *Accounts
	if err == nil {
		a, err = ParseAccounts([]byte(cm.Data[AccountsKey]))
	} else if !apierrors.IsNotFound(err) {
		return nil, fmt.Errorf("%w: %w", errUnread, err)
	}
	if err != nil {
		log.FromContext(ctx).Info("no namespace lends an account: its list is missing or does not parse", "error", err.Error())
	}
	return a, nil
}

// Roles writes and removes the OpenBao SSH role of a target of kind ssh and
// the LDAP library set of a target of kind rdp; *openbao.Client is one,
// logged in as the controller.
type Roles interface {
	Write(ctx context.Context, path string, in any) error
	Delete(ctx context.Context, path string) error
}

// TargetReconciler checks an AccessTarget and makes sure that the service
// account of its session pods exists. The session pods of kind pod run in
// SessionNamespace (decision A10), those of the other kinds in the target's
// own namespace. For a target of kind ssh it writes the OpenBao SSH role its
// sessions are issued certificates by, for one of kind rdp the LDAP library
// set its sessions check an account out of, and removes it when the target is
// deleted. It writes only the status and the finalizer of a target.
type TargetReconciler struct {
	client.Client
	// Reader reads the service account past the cache, so the controller
	// needs get on service accounts and neither list nor watch.
	Reader           client.Reader
	SessionNamespace string
	// DeniedNamespaces are the namespaces a target of any kind may not be in
	// (chart value access.session.deniedTargetNamespaces). A target of a
	// cluster node (kind ssh, ssh.node) is the one exception: it lives in
	// SessionNamespace alone, deny-listed or not, and in no other namespace.
	DeniedNamespaces []string
	// Roles writes the SSH roles of the targets of kind ssh and the library
	// sets of those of kind rdp.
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

// Reconcile sets the conditions ServiceAccountReady, CredentialRoleReady (kinds
// ssh and rdp), MachineResolved (kind ssh with ssh.machineRef, read again each
// machinePoll after a pass without error, in an allowed namespace) and Ready of one target; Ready is True when each other one is,
// and the kind's Validate passes (kind web, see checked), and otherwise carries
// the reason and message of the first that is not. The
// service account access-session is the session namespace's for kind pod and
// the target's own namespace's for kinds ssh, database, rdp and web, whose
// session pods run beside the target.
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
	if slices.Contains([]string{accessv1.KindSSH, accessv1.KindDatabase, accessv1.KindRDP, accessv1.KindWeb}, t.Spec.Kind) {
		ns = t.Namespace
	}
	var failed []error
	sa := holds(accessv1.ConditionServiceAccountReady, reasonPresent, fmt.Sprintf("service account %s/%s exists", ns, SessionServiceAccount))
	refused := ""
	node := t.Spec.Kind == accessv1.KindSSH && t.Spec.SSH != nil && t.Spec.SSH.Node
	switch {
	case node && t.Namespace != r.SessionNamespace:
		refused = fmt.Sprintf("a target of a cluster node (ssh.node) may be in namespace %s alone, not %s", r.SessionNamespace, t.Namespace)
	case !node && slices.Contains(r.DeniedNamespaces, t.Namespace):
		refused = fmt.Sprintf("a target of kind %s may not be in namespace %s (access.session.deniedTargetNamespaces)", t.Spec.Kind, t.Namespace)
	}
	if refused != "" {
		sa = fails(sa.typ, reasonNamespaceNotAllowed, refused)
	} else if err := r.ensureServiceAccount(ctx, ns); err != nil {
		failed = append(failed, err)
		sa = fails(sa.typ, reasonWriteFailed, err.Error())
	}
	conds := []state{sa}
	if h, ok := homeOf(&t); ok {
		role, err := r.role(ctx, &t, h, refused)
		if errors.Is(err, errUnread) {
			return ctrl.Result{}, r.keep(ctx, &t, before, append(failed, err))
		}
		conds, failed = append(conds, role), append(failed, err)
	}
	named := machineRef(&t)
	if named != "" {
		m, err := r.machine(ctx, &t, named, refused)
		conds, failed = append(conds, m), append(failed, err)
	} else {
		meta.RemoveStatusCondition(&t.Status.Conditions, accessv1.ConditionMachineResolved)
		t.Status.Machine = nil
	}
	meta.RemoveStatusCondition(&t.Status.Conditions, conditionListRead)
	ready := holds(accessv1.ConditionReady, reasonPresent, "")
	for _, c := range slices.Concat(conds, checked(&t)) {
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
	// A pass that failed returns its error alone: controller-runtime backs it
	// off and drops a result returned beside an error. A target refused its
	// namespace polls no Machine: nothing it reads can make it Ready.
	err := errors.Join(failed...)
	res := ctrl.Result{}
	switch {
	case err != nil:
	case ready.reason == reasonAccountInUse:
		res.RequeueAfter = time.Minute
	case named != "" && refused == "":
		res.RequeueAfter = machinePoll
	}
	return res, err
}

// checked holds, for a target of kind web whose kind's Validate refuses it,
// the state that makes Ready False with reason Invalid; it is no condition of
// its own. The definition cannot see the target's namespace, so a host that
// names a Service of another namespace passes it and is refused here, and no
// session starts on a target that is not Ready.
func checked(t *accessv1.AccessTarget) []state {
	if t.Spec.Kind != accessv1.KindWeb {
		return nil
	}
	k, _ := kinds.Get(t.Spec.Kind)
	if errs := k.Validate(t); len(errs) > 0 {
		return []state{fails(accessv1.ConditionReady, reasonInvalid, "the target is not valid: "+errs.ToAggregate().Error())}
	}
	return nil
}

// machineRef is the name of the Machine a target of kind ssh names in
// ssh.machineRef, or "" when it names its machine by host.
func machineRef(t *accessv1.AccessTarget) string {
	if t.Spec.Kind != accessv1.KindSSH || t.Spec.SSH == nil || t.Spec.SSH.MachineRef == nil {
		return ""
	}
	return t.Spec.SSH.MachineRef.Name
}

// machine reads the Machine name of the target's own namespace past the cache
// (get alone; no watch, since its definition may be absent) and records its
// name and status.primaryAddress in status.machine, which a session connects
// to. Nothing is written to the Machine. A Machine that is absent, retired, or
// without an address that is IPv4 or a DNS name leaves status.machine empty
// and the target not Ready, and so does a failed read, whose error is returned.
func (r *TargetReconciler) machine(ctx context.Context, t *accessv1.AccessTarget, name, refused string) (state, error) {
	const typ = accessv1.ConditionMachineResolved
	t.Status.Machine = nil
	if refused != "" {
		return fails(typ, reasonNamespaceNotAllowed, refused), nil
	}
	key := types.NamespacedName{Namespace: t.Namespace, Name: name}
	m := &unstructured.Unstructured{}
	m.SetGroupVersionKind(machineGVK)
	switch err := r.Reader.Get(ctx, key, m); {
	case apierrors.IsNotFound(err), meta.IsNoMatchError(err):
		return fails(typ, reasonMachineNotFound, fmt.Sprintf("Machine %s does not exist", key)), nil
	case err != nil:
		err = fmt.Errorf("read Machine %s: %w", key, err)
		return fails(typ, reasonReadFailed, err.Error()), err
	}
	phase, _, _ := unstructured.NestedString(m.Object, "status", "phase")
	addr, _, _ := unstructured.NestedString(m.Object, "status", "primaryAddress")
	switch {
	case phase == "Retired":
		return fails(typ, reasonMachineNotReady, fmt.Sprintf("Machine %s is retired", key)), nil
	case addr == "":
		return fails(typ, reasonMachineNotReady, fmt.Sprintf("Machine %s has no address yet", key)), nil
	case !kinds.ValidHost(addr):
		return fails(typ, reasonMachineNotReady, fmt.Sprintf("Machine %s has the address %q, which is not an IPv4 address or a DNS name", key, addr)), nil
	}
	t.Status.Machine = &accessv1.ResolvedMachine{Name: name, Address: addr}
	return holds(typ, reasonResolved, fmt.Sprintf("Machine %s is reached at %s", key, addr)), nil
}

// keep ends a pass that could not read the list: the status stays as it was but
// AccountListRead names the error; the error is returned (back-off).
func (r *TargetReconciler) keep(ctx context.Context, t *accessv1.AccessTarget, before accessv1.AccessTargetStatus, failed []error) error {
	meta.SetStatusCondition(&t.Status.Conditions, metav1.Condition{
		Type: conditionListRead, Status: metav1.ConditionFalse, Reason: reasonReadFailed, Message: failed[len(failed)-1].Error(), ObservedGeneration: t.Generation,
	})
	if !equality.Semantic.DeepEqual(before, t.Status) {
		if err := r.Status().Update(ctx, t); err != nil {
			failed = append(failed, err)
		}
	}
	return errors.Join(failed...)
}

// home is what OpenBao keeps for a target's sessions (SSH role, LDAP library
// set): what names it in messages, name in the status, path in OpenBao.
type home struct {
	kind, what, name, path, finalizer string
}

// homeOf is the home of a target, and false for a kind that has none (pod and
// database). The kind of a target never changes (its definition says so), so
// a deleted target's home is the one its passes wrote.
func homeOf(t *accessv1.AccessTarget) (home, bool) {
	switch t.Spec.Kind {
	case accessv1.KindSSH:
		return home{t.Spec.Kind, "role", kinds.SSHRole(t), "ssh/roles/" + kinds.SSHRole(t), SSHRoleFinalizer}, true
	case accessv1.KindRDP:
		return home{t.Spec.Kind, "library set", kinds.RDPLibrary(t), "ldap/library/" + kinds.RDPLibrary(t), LibraryFinalizer}, true
	}
	return home{}, false
}

// body is what is written to the home of a valid target, and the message of
// its condition once it is.
func (h home) body(t *accessv1.AccessTarget) (any, string) {
	if h.kind == accessv1.KindRDP {
		return kinds.RDPLibraryPayload(t), fmt.Sprintf("OpenBao library set %s lends each session one free account of %s, checked out for 55 minutes at most",
			h.path, strings.Join(t.Spec.RDP.Library, ", "))
	}
	return kinds.SSHRolePayload(t), fmt.Sprintf("OpenBao role %s signs user certificates of 5 minutes for %s",
		h.path, strings.Join(kinds.SSHPrincipals(t), ", "))
}

// role writes the home of a target of kind ssh or rdp, then puts its
// finalizer on the target, and records the home's name in the status. A
// target refused its namespace, not valid, or not lendable holds no home: one
// written before is removed (OpenBao checks a removed set's accounts in).
func (r *TargetReconciler) role(ctx context.Context, t *accessv1.AccessTarget, h home, refused string) (state, error) {
	c := fails(accessv1.ConditionRoleReady, reasonNamespaceNotAllowed, refused)
	var err error
	if k, _ := kinds.Get(h.kind); refused == "" {
		if errs := k.Validate(t); len(errs) > 0 {
			c = fails(c.typ, reasonInvalid, "the target is not valid, so it holds no OpenBao "+h.what+": "+errs.ToAggregate().Error())
		} else if c, err = r.lendable(ctx, t); err != nil {
			return c, err
		} else if c.reason == "" {
			return r.writeRole(ctx, t, h)
		}
	}
	if controllerutil.ContainsFinalizer(t, h.finalizer) {
		if err := r.Roles.Delete(ctx, h.path); err != nil {
			return fails(c.typ, reasonRoleWriteFailed, err.Error()), err
		}
	}
	t.Status.OpenbaoRole = ""
	return c, nil
}

// lendable refuses a target of kind rdp an account its namespace's list does
// not name (AccountNotAllowed) or another target's set holds (AccountInUse; of
// two holders the older keeps it); the empty state means it may hold its set.
func (r *TargetReconciler) lendable(ctx context.Context, t *accessv1.AccessTarget) (state, error) {
	const typ = accessv1.ConditionRoleReady
	if t.Spec.Kind != accessv1.KindRDP {
		return state{}, nil
	}
	list, err := r.accounts(ctx)
	if err != nil {
		return state{}, err
	}
	for _, a := range t.Spec.RDP.Library {
		if !list.Allowed(t.Namespace, a) {
			return fails(typ, reasonAccountNotAllowed, fmt.Sprintf("namespace %s may not lend the account %s: it is not on the namespace's list (access.rdp.accounts), so the target holds no OpenBao library set", t.Namespace, a)), nil
		}
	}
	var l accessv1.AccessTargetList
	if err := r.List(ctx, &l, client.InNamespace(t.Namespace)); err != nil {
		return fails(typ, reasonRoleWriteFailed, err.Error()), err
	}
	for i := range l.Items {
		o := &l.Items[i]
		if o.Name == t.Name || o.Spec.Kind != accessv1.KindRDP || o.Spec.RDP == nil || o.Status.OpenbaoRole == "" || t.Status.OpenbaoRole != "" && older(t, o) {
			continue
		}
		for _, a := range t.Spec.RDP.Library {
			if slices.ContainsFunc(o.Spec.RDP.Library, func(b string) bool { return strings.EqualFold(a, b) }) {
				return fails(typ, reasonAccountInUse, fmt.Sprintf("the account %s is held by the library set of target %s of this namespace, so this target holds none", a, o.Name)), nil
			}
		}
	}
	return state{}, nil
}

// older says whether target a was created before b (by name at the same time).
func older(a, b *accessv1.AccessTarget) bool {
	if !a.CreationTimestamp.Equal(&b.CreationTimestamp) {
		return a.CreationTimestamp.Before(&b.CreationTimestamp)
	}
	return a.Name < b.Name
}

// writeRole writes the home of a valid target on every pass (so one changed by
// hand is put back), then puts the finalizer on if it is not there: a failed
// write leaves no finalizer. A target deleted between a first write and its
// finalizer leaves that home in OpenBao (the window of a refused patch).
func (r *TargetReconciler) writeRole(ctx context.Context, t *accessv1.AccessTarget, h home) (state, error) {
	const typ = accessv1.ConditionRoleReady
	payload, message := h.body(t)
	if err := r.Roles.Write(ctx, h.path, payload); err != nil {
		return fails(typ, reasonRoleWriteFailed, err.Error()), err
	}
	if !controllerutil.ContainsFinalizer(t, h.finalizer) {
		if err := r.storeFinalizer(ctx, t, h.finalizer, controllerutil.AddFinalizer); err != nil {
			err = fmt.Errorf("add the finalizer %s after the OpenBao %s %s was written: %w", h.finalizer, h.what, h.path, err)
			return fails(typ, reasonRoleWriteFailed, err.Error()), err
		}
	}
	t.Status.OpenbaoRole = h.name
	return holds(typ, reasonWritten, message), nil
}

// release removes the home of a deleted target, then its finalizer; a removal
// that fails keeps the finalizer and is retried.
func (r *TargetReconciler) release(ctx context.Context, t *accessv1.AccessTarget) error {
	h, ok := homeOf(t)
	if !ok || !controllerutil.ContainsFinalizer(t, h.finalizer) {
		return nil
	}
	if err := r.Roles.Delete(ctx, h.path); err != nil {
		return fmt.Errorf("remove the OpenBao %s %s of the deleted target %s/%s: %w", h.what, h.path, t.Namespace, t.Name, err)
	}
	return r.storeFinalizer(ctx, t, h.finalizer, controllerutil.RemoveFinalizer)
}

// storeFinalizer adds or removes (change) a finalizer of the target and
// stores that change alone, by a merge patch of metadata.finalizers that
// carries the resource version of t: the API server applies it to the target
// it holds, so no spec is sent (a whole typed object would send a spec
// without the values its omitempty fields drop, an explicit empty
// spec.ssh.hostKey or reviewerGroups, which the writer lock
// access-kinds-writers refuses as a change of the spec). A target changed
// since t was read is a conflict, and the pass is retried.
func (r *TargetReconciler) storeFinalizer(ctx context.Context, t *accessv1.AccessTarget, finalizer string, change func(client.Object, string) bool) error {
	before := t.DeepCopy()
	change(t, finalizer)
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

// isAccounts says whether o is the ConfigMap of the list.
func (r *TargetReconciler) isAccounts(o client.Object) bool {
	return o.GetNamespace() == r.SessionNamespace && o.GetName() == AccountsConfigMap
}

// rdpTargets maps a change of the list to a pass of each target of kind rdp.
func (r *TargetReconciler) rdpTargets(ctx context.Context, _ client.Object) []reconcile.Request {
	var l accessv1.AccessTargetList
	if err := r.List(ctx, &l); err != nil {
		log.FromContext(ctx).Error(err, "list the targets of kind rdp after the list of accounts changed")
		return nil
	}
	var reqs []reconcile.Request
	for i := range l.Items {
		if l.Items[i].Spec.Kind == accessv1.KindRDP {
			reqs = append(reqs, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&l.Items[i])})
		}
	}
	return reqs
}

// SetupWithManager registers the reconciler and the watch of the list's
// ConfigMap, which runs a pass of each target of kind rdp on a change.
func (r *TargetReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).Named("accesstarget").For(&accessv1.AccessTarget{}).
		Watches(&corev1.ConfigMap{}, handler.EnqueueRequestsFromMapFunc(r.rdpTargets), builder.WithPredicates(predicate.NewPredicateFuncs(r.isAccounts))).
		Complete(r)
}
