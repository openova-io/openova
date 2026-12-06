package controller

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"

	accessv1 "github.com/openova-io/openova/core/controllers/access/api/v1alpha1"
	"github.com/openova-io/openova/core/controllers/access/internal/broker"
	"github.com/openova-io/openova/core/controllers/access/internal/events"
	"github.com/openova-io/openova/core/controllers/access/internal/kinds"
)

// SessionFinalizer holds a session until its pod, mount class and policy are
// gone. The pod of kind pod runs in the controller's namespace, so no owner
// reference can collect it, and a collector keeps no order: the pod goes first.
const SessionFinalizer = "access.openova.io/session-cleanup"

// closeWait is how long a closing session's pod may take to end by itself
// (the agent reports closed on SIGTERM) before it is deleted at once.
const closeWait = 20 * time.Second

// SessionReconciler turns an AccessSession into one fenced pod (its policy,
// then its mount class, then its pod) and on its end removes the pod first and
// the policy last. It is the one writer of a session's status; the reports of
// the internal port reach it through Signals.
type SessionReconciler struct {
	client.Client
	Reader client.Reader
	Env    kinds.Env
	// ProxyCAFile is the public certificate of the exec proxy's own
	// authority (the key ca.crt of the Secret bp-k8s-ws-proxy mirrors into
	// the controller's namespace, mounted alone); read at each start.
	ProxyCAFile string
	Signals     *broker.Signals
	TTL         time.Duration // access.sessionObjectTTLDays
	Now         func() time.Time

	// Events takes session_closed before a session is recorded Closed (ACC-107).
	Events events.Sender
	Source string
}

// Reconcile moves a session through Pending, Starting, Active, Closing and
// Closed, or Failed when it never started.
func (r *SessionReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var s accessv1.AccessSession
	if err := r.Get(ctx, req.NamespacedName, &s); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	now, phase := r.Now(), s.Status.Phase
	ended := phase == accessv1.PhaseClosed || phase == accessv1.PhaseFailed
	if !ended && s.DeletionTimestamp.IsZero() && controllerutil.AddFinalizer(&s, SessionFinalizer) {
		if err := r.Update(ctx, &s); err != nil { // before the first object exists
			return ctrl.Result{}, err
		}
	}
	before, sig := s.DeepCopy().Status, r.Signals.Get(s.UID)
	var wait time.Duration
	var err error
	switch {
	case ended:
		wait, err = r.expire(ctx, &s, now)
	case phase == accessv1.PhaseClosing:
		wait, err = r.close(ctx, &s, now)
	case !s.DeletionTimestamp.IsZero():
		end(&s, accessv1.EndOperator, now)
	case phase == "" || phase == accessv1.PhasePending:
		err = r.start(ctx, &s, now)
	default:
		wait, err = r.watch(ctx, &s, sig, now)
	}
	if err == nil && !equality.Semantic.DeepEqual(before, s.Status) {
		err = r.Status().Update(ctx, &s) // a new phase wakes the next pass
	}
	if err != nil {
		return ctrl.Result{}, err
	}
	final := s.Status.Phase == accessv1.PhaseClosed || s.Status.Phase == accessv1.PhaseFailed
	r.Signals.Applied(s.UID, sig, final)
	if final && controllerutil.RemoveFinalizer(&s, SessionFinalizer) {
		err = r.Update(ctx, &s)
	}
	// A clock event: notAfter, the end of the close wait, the end of the
	// object's lifetime; no object announces them.
	return ctrl.Result{RequeueAfter: wait}, err
}

func end(s *accessv1.AccessSession, reason string, now time.Time) {
	at := metav1.NewTime(now)
	s.Status.Phase, s.Status.EndReason, s.Status.EndedAt = accessv1.PhaseClosing, reason, &at
}

// start checks the session against its target and grant, resolves the host
// pod, and creates the policy, the mount class and the pod, in that order.
func (r *SessionReconciler) start(ctx context.Context, s *accessv1.AccessSession, now time.Time) error {
	if !now.Before(s.Spec.NotAfter.Time) {
		end(s, accessv1.EndExpired, now)
		return nil
	}
	kind, plan, host, why, err := r.plan(ctx, s)
	if err != nil || why != "" {
		if err == nil {
			log.FromContext(ctx).Info("the session cannot start", "session", client.ObjectKeyFromObject(s), "why", why)
			end(s, accessv1.EndStartFailed, now)
		}
		return err
	}
	// The pod the session enters is chosen once and stored before any object
	// exists, so a retry builds the same objects: never a mount class for one
	// pod beside a session pod for another. A stale read of the session fails
	// this write, and nothing is created.
	if s.Status.TargetPod == nil {
		s.Status.TargetPod = &accessv1.TargetPod{Name: host.Name, Container: host.Container}
		if err := r.Status().Update(ctx, s); err != nil {
			return err
		}
	}
	pod, err := kinds.Pod(kind, plan, s, r.Env, now)
	if err != nil {
		return err
	}
	for _, o := range []client.Object{kinds.Policy(kind, plan, s, r.Env), kinds.MountClass(kind, plan, s), pod} {
		if err := r.Create(ctx, o); err != nil && !apierrors.IsAlreadyExists(err) {
			return fmt.Errorf("session %s: create %s: %w", client.ObjectKeyFromObject(s), o.GetName(), err)
		}
		// The next object is created only once this one is stored.
		if err := r.Reader.Get(ctx, client.ObjectKeyFromObject(o), o); err != nil {
			return fmt.Errorf("session %s: %s is not stored yet: %w", client.ObjectKeyFromObject(s), o.GetName(), err)
		}
	}
	s.Status.Phase, s.Status.PodRef = accessv1.PhaseStarting, &accessv1.PodRef{Namespace: pod.Namespace, Name: pod.Name}
	return nil
}

// plan builds the kind's plan for the pod the session enters; why is the
// reason, a sentence, the session may not start.
func (r *SessionReconciler) plan(ctx context.Context, s *accessv1.AccessSession) (string, kinds.Plan, kinds.HostPod, string, error) {
	var t accessv1.AccessTarget
	var g accessv1.AccessGrant
	fail := func(err error) (string, kinds.Plan, kinds.HostPod, string, error) {
		return "", kinds.Plan{}, kinds.HostPod{}, "", err
	}
	why := func(format string, a ...any) (string, kinds.Plan, kinds.HostPod, string, error) {
		return "", kinds.Plan{}, kinds.HostPod{}, fmt.Sprintf(format, a...), nil
	}
	if err := r.Reader.Get(ctx, types.NamespacedName{Namespace: s.Namespace, Name: s.Spec.TargetRef.Name}, &t); apierrors.IsNotFound(err) {
		return why("the target %s does not exist", s.Spec.TargetRef.Name)
	} else if err != nil {
		return fail(err)
	}
	switch {
	case s.Spec.GrantRef == nil && s.Spec.BreakGlass == nil:
		return why("the session names no grant")
	case s.Spec.GrantRef == nil && !t.BreakGlassAllowed():
		return why("the target allows no session without a grant")
	case s.Spec.GrantRef == nil: // break-glass: the grant's checks below hold for this stand-in
		g = accessv1.AccessGrant{Spec: accessv1.AccessGrantSpec{TargetRef: s.Spec.TargetRef, Subject: s.Spec.Subject, Account: s.Spec.Account,
			Window: accessv1.Window{NotAfter: s.Spec.NotAfter}}, Status: accessv1.AccessGrantStatus{Phase: accessv1.PhaseActive}}
	default:
		if err := r.Reader.Get(ctx, types.NamespacedName{Namespace: s.Namespace, Name: s.Spec.GrantRef.Name}, &g); apierrors.IsNotFound(err) {
			return why("the grant %s does not exist", s.Spec.GrantRef.Name)
		} else if err != nil {
			return fail(err)
		}
	}
	k, known := kinds.Get(t.Spec.Kind)
	switch {
	case !meta.IsStatusConditionTrue(t.Status.Conditions, accessv1.ConditionReady):
		return why("the target is not Ready")
	case g.Status.Phase != accessv1.PhaseActive:
		return why("the grant is %s, not Active", g.Status.Phase)
	case g.Spec.TargetRef.Name != s.Spec.TargetRef.Name || g.Spec.Subject.Email != s.Spec.Subject.Email || g.Spec.Account != s.Spec.Account:
		return why("the grant names another target, subject or account")
	case s.Spec.NotAfter.After(g.Spec.Window.NotAfter.Time):
		return why("the session outlasts the grant")
	case !known || len(k.Validate(&t)) > 0:
		return why("kind %s is unknown or its target is not valid", t.Spec.Kind)
	}
	host, err := r.hostPod(ctx, &t, s.Status.TargetPod)
	if err != nil {
		return fail(err)
	}
	if host.Name == "" {
		return why("no Ready pod matches the target")
	}
	env := r.Env
	if b, err := os.ReadFile(r.ProxyCAFile); err == nil {
		env.ProxyCA = string(b)
	}
	p, err := k.Plan(&t, s, host, env)
	if err != nil {
		return why("%v", err)
	}
	return k.Name(), p, host, "", nil
}

// hostPod is the pod the session enters with its container: the one its
// status records, while it is Ready; before one is recorded, the newest Ready
// pod the target selects, with its first container.
func (r *SessionReconciler) hostPod(ctx context.Context, t *accessv1.AccessTarget, recorded *accessv1.TargetPod) (kinds.HostPod, error) {
	ready := func(p *corev1.Pod) bool {
		for _, c := range p.Status.Conditions {
			if c.Type == corev1.PodReady && c.Status == corev1.ConditionTrue {
				return p.DeletionTimestamp == nil && len(p.Spec.Containers) > 0
			}
		}
		return false
	}
	if recorded != nil {
		var p corev1.Pod
		err := r.Reader.Get(ctx, types.NamespacedName{Namespace: t.Namespace, Name: recorded.Name}, &p)
		if err == nil && ready(&p) && slices.ContainsFunc(p.Spec.Containers, func(c corev1.Container) bool { return c.Name == recorded.Container }) {
			return kinds.HostPod{Name: recorded.Name, Container: recorded.Container}, nil
		}
		return kinds.HostPod{}, client.IgnoreNotFound(err)
	}
	var pods corev1.PodList
	if err := r.Reader.List(ctx, &pods, client.InNamespace(t.Namespace), client.MatchingLabels(t.Spec.Pod.Selector)); err != nil {
		return kinds.HostPod{}, err
	}
	var best *corev1.Pod
	for i := range pods.Items {
		if p := &pods.Items[i]; ready(p) && (best == nil || p.CreationTimestamp.After(best.CreationTimestamp.Time)) {
			best = p
		}
	}
	if best == nil {
		return kinds.HostPod{}, nil
	}
	return kinds.HostPod{Name: best.Name, Container: best.Spec.Containers[0].Name}, nil
}

// watch holds a Starting or Active session: it takes the agent's reports and
// ends the session on the first end condition.
func (r *SessionReconciler) watch(ctx context.Context, s *accessv1.AccessSession, sig broker.Signal, now time.Time) (time.Duration, error) {
	var pod corev1.Pod // read past the cache: a pod created a moment ago may not be in it yet
	err := r.Reader.Get(ctx, types.NamespacedName{Namespace: s.Status.PodRef.Namespace, Name: s.Status.PodRef.Name}, &pod)
	if client.IgnoreNotFound(err) != nil {
		return 0, err
	}
	gone := err != nil || pod.DeletionTimestamp != nil || pod.Status.Phase == corev1.PodFailed || pod.Status.Phase == corev1.PodSucceeded
	if err == nil && s.Status.PodIP == "" {
		s.Status.PodIP = pod.Status.PodIP
	}
	var g accessv1.AccessGrant
	var t accessv1.AccessTarget
	grant, target := accessv1.EndGrantDeleted, ""
	switch err := r.getGrant(ctx, s, &g); {
	case err == nil && (g.Spec.TargetRef.Name != s.Spec.TargetRef.Name || g.Spec.Subject.Email != s.Spec.Subject.Email):
		grant = accessv1.EndNotInGrant
	case err == nil && g.Status.Phase == accessv1.PhaseActive:
		grant = ""
	case err == nil && g.Status.Phase == accessv1.PhaseExpired:
		grant = accessv1.EndExpired
	case err == nil:
		grant = accessv1.EndGrantSuspended
	case !apierrors.IsNotFound(err):
		return 0, err
	}
	switch err := r.Get(ctx, types.NamespacedName{Namespace: s.Namespace, Name: s.Spec.TargetRef.Name}, &t); {
	case apierrors.IsNotFound(err):
		target = accessv1.EndTargetDeleted
	case err != nil:
		return 0, err
	case s.Spec.GrantRef == nil && !t.BreakGlassAllowed():
		target = accessv1.EndBreakGlassWithdrawn
	}
	switch {
	case sig.Closed:
		end(s, sig.Reason, now)
	case !now.Before(s.Spec.NotAfter.Time):
		end(s, accessv1.EndExpired, now)
	case grant != "":
		end(s, grant, now)
	case target != "":
		end(s, target, now)
	case gone:
		end(s, accessv1.EndPodFailed, now)
	case sig.Ready && s.Status.Phase == accessv1.PhaseStarting:
		s.Status.Phase, s.Status.CredentialID = accessv1.PhaseActive, sig.CredentialID
		if s.Status.StartedAt == nil { // once: the instant the session became Active
			at := metav1.NewTime(now)
			s.Status.StartedAt = &at
		}
		meta.SetStatusCondition(&s.Status.Conditions, metav1.Condition{Type: accessv1.ConditionIssued, Status: metav1.ConditionTrue,
			Reason: "AgentReady", Message: "the agent reported the credential " + sig.CredentialID})
	}
	if sig.Connections > s.Status.Connections { // the broker reports each tunnel it opened
		s.Status.Connections = sig.Connections
	}
	return s.Spec.NotAfter.Sub(now), nil
}

// getGrant reads the session's grant; a break-glass session's stand-in stays
// Active on the session's target and subject.
func (r *SessionReconciler) getGrant(ctx context.Context, s *accessv1.AccessSession, g *accessv1.AccessGrant) error {
	if s.Spec.GrantRef == nil {
		g.Status.Phase, g.Spec.TargetRef, g.Spec.Subject = accessv1.PhaseActive, s.Spec.TargetRef, s.Spec.Subject
		return nil
	}
	return r.Get(ctx, types.NamespacedName{Namespace: s.Namespace, Name: s.Spec.GrantRef.Name}, g)
}

// close removes the pod first; once it is gone, the mount class, then the
// policy; then the session is Closed, or Failed when it never started.
func (r *SessionReconciler) close(ctx context.Context, s *accessv1.AccessSession, now time.Time) (time.Duration, error) {
	key := types.NamespacedName{Namespace: r.Env.AccessNamespace, Name: kinds.Name(s)}
	if s.Status.PodRef != nil {
		key.Namespace = s.Status.PodRef.Namespace
	}
	var pod corev1.Pod
	if err := r.Reader.Get(ctx, key, &pod); err == nil {
		left := s.Status.EndedAt.Add(closeWait).Sub(now)
		if pod.DeletionTimestamp == nil || left <= 0 {
			opts := []client.DeleteOption{}
			if left <= 0 {
				opts = append(opts, client.GracePeriodSeconds(0))
			}
			if err := r.Delete(ctx, &pod, opts...); client.IgnoreNotFound(err) != nil {
				return 0, err
			}
		}
		return max(left, 0), nil // the pod's deletion wakes the reconciler
	} else if !apierrors.IsNotFound(err) {
		return 0, err
	}
	for _, gvk := range []string{"secrets-store.csi.x-k8s.io/v1/SecretProviderClass", "cilium.io/v2/CiliumNetworkPolicy"} {
		o := &unstructured.Unstructured{}
		o.SetAPIVersion(gvk[:strings.LastIndex(gvk, "/")])
		o.SetKind(gvk[strings.LastIndex(gvk, "/")+1:])
		o.SetNamespace(key.Namespace)
		o.SetName(key.Name)
		if err := r.Delete(ctx, o); client.IgnoreNotFound(err) != nil {
			return 0, err
		}
		// The policy is removed only once the mount class is gone.
		if err := r.Reader.Get(ctx, key, o); !apierrors.IsNotFound(err) {
			return 0, fmt.Errorf("session %s: %s %s is not gone yet (%v)", client.ObjectKeyFromObject(s), o.GetKind(), key, err)
		}
	}
	if err := r.sendClosed(ctx, s); err != nil {
		return 0, err // the session stays Closing until its closing record is acknowledged
	}
	s.Status.Phase = accessv1.PhaseClosed
	if s.Status.EndReason == accessv1.EndStartFailed {
		s.Status.Phase = accessv1.PhaseFailed
	}
	return r.TTL, nil
}

// sendClosed sends session_closed and waits for the acknowledgement. Its id
// is the session's UID and end reason, so a retry, by this leader or the next
// after a restart, sends the same id and the stream drops the copy.
func (r *SessionReconciler) sendClosed(ctx context.Context, s *accessv1.AccessSession) error {
	started := ""
	if s.Status.StartedAt != nil {
		started = events.Time(s.Status.StartedAt.Time)
	}
	ce, err := events.Envelope(events.SubjectSessionClosed, r.Source, events.SessionClosed{OpeningID: s.Annotations[broker.AnnotationOpening],
		SessionUID: string(s.UID), Namespace: s.Namespace, Session: s.Name, Subject: s.Spec.Subject.Email, StartedAt: started,
		EndedAt: events.Time(s.Status.EndedAt.Time), EndReason: s.Status.EndReason})
	if err != nil {
		return err
	}
	ce.ID = string(s.UID) + "/" + s.Status.EndReason
	sendCtx, cancel := context.WithTimeout(ctx, sendTimeout)
	defer cancel()
	if err := r.Events.SendCloudEvent(sendCtx, ce); err != nil {
		return fmt.Errorf("session %s: send session_closed: %w", client.ObjectKeyFromObject(s), err)
	}
	return nil
}

// expire deletes a Closed or Failed session once it is older than the TTL.
func (r *SessionReconciler) expire(ctx context.Context, s *accessv1.AccessSession, now time.Time) (time.Duration, error) {
	end := s.CreationTimestamp.Time
	if s.Status.EndedAt != nil {
		end = s.Status.EndedAt.Time
	}
	if left := end.Add(r.TTL).Sub(now); left > 0 {
		return left, nil
	}
	return 0, client.IgnoreNotFound(r.Delete(ctx, s))
}

// SetupWithManager watches sessions, the session pods, grants, targets and the
// reports of the internal port; no ticker.
func (r *SessionReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).Named("accesssession").
		For(&accessv1.AccessSession{}).
		Watches(&corev1.Pod{}, handler.EnqueueRequestsFromMapFunc(sessionOfPod)).
		Watches(&accessv1.AccessGrant{}, handler.EnqueueRequestsFromMapFunc(r.sessionsOf(func(s *accessv1.AccessSession) string {
			if s.Spec.GrantRef == nil {
				return ""
			}
			return s.Spec.GrantRef.Name
		}))).
		Watches(&accessv1.AccessTarget{}, handler.EnqueueRequestsFromMapFunc(r.sessionsOf(func(s *accessv1.AccessSession) string { return s.Spec.TargetRef.Name }))).
		WatchesRawSource(source.Channel(r.Signals.Wake, &handler.EnqueueRequestForObject{})).
		Complete(r)
}

// sessionOfPod maps a session pod to its session by its annotation.
func sessionOfPod(_ context.Context, o client.Object) []reconcile.Request {
	ns, name, ok := strings.Cut(o.GetAnnotations()[kinds.AnnotationSession], "/")
	if !ok || ns == "" || name == "" || o.GetLabels()[kinds.LabelSession] != "true" {
		return nil
	}
	return []reconcile.Request{{NamespacedName: types.NamespacedName{Namespace: ns, Name: name}}}
}

// sessionsOf maps an object to the sessions of its namespace that name it.
func (r *SessionReconciler) sessionsOf(by func(*accessv1.AccessSession) string) handler.MapFunc {
	return func(ctx context.Context, o client.Object) []reconcile.Request {
		var list accessv1.AccessSessionList
		if err := r.List(ctx, &list, client.InNamespace(o.GetNamespace())); err != nil {
			log.FromContext(ctx).Error(err, "list the sessions of an object", "object", client.ObjectKeyFromObject(o))
			return nil
		}
		out := []reconcile.Request{}
		for i := range list.Items {
			if by(&list.Items[i]) == o.GetName() {
				out = append(out, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(&list.Items[i])})
			}
		}
		return out
	}
}
