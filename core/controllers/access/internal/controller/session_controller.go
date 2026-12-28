package controller

import (
	"context"
	"errors"
	"fmt"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync"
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
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"

	accessv1 "github.com/openova-io/openova/core/controllers/access/api/v1alpha1"
	"github.com/openova-io/openova/core/controllers/access/internal/broker"
	"github.com/openova-io/openova/core/controllers/access/internal/events"
	"github.com/openova-io/openova/core/controllers/access/internal/kinds"
	"github.com/openova-io/openova/core/controllers/access/internal/recording"
	"github.com/openova-io/openova/core/controllers/access/internal/review"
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
	Internal    *broker.Internal // the internal port's handler, whose dispositions the broker serves (ACC-204)
	TTL         time.Duration    // access.sessionObjectTTLDays
	Now         func() time.Time

	// Events takes session_closed before a session is recorded Closed (ACC-107).
	Events events.Sender
	Source string

	// Ingest takes the chunks of the recordings on the internal port, Store
	// keeps them, and Signer signs the manifest that seals a recording with
	// version KeyVersion of the transit key and checks a signature found in the
	// store (ACC-111). Sovereign and Region name where it was made, in the
	// manifest.
	Ingest            *broker.Ingest
	Store             recording.Store
	Remover           *Remover // told of each recording that begins (ACC-643)
	Signer            recording.SignVerifier
	KeyVersion        int
	Sovereign, Region string

	// Tokens looks up the OpenBao token whose accessor a database session's
	// pod reports, and revokes it at the session's close, and with it the
	// lease of the session's database user (ACC-132).
	Tokens interface {
		LookupAccessor(ctx context.Context, accessor string) (meta map[string]string, created time.Time, known bool, err error)
		RevokeAccessor(ctx context.Context, accessor string) error
	}

	// Frames is the frame renderer, asked to index a recording with a screen
	// stream once it is sealed, so that the frame tool of the review agents
	// finds it indexed (ACC-205); nil asks nothing. The ask never holds or
	// fails the seal: a recording it missed is indexed at its first frame.
	Frames broker.FrameIndexer
	// indexing, when set, holds the asks in flight; the tests wait on it.
	indexing *sync.WaitGroup
	// sealing holds a *sealTries per session whose seal is refused.
	sealing sync.Map
	// accessors holds, by token accessor, the UID of the session that takes it
	// or took it, until that session is final: two passes side by side, or one
	// on a cache that lags, never take one accessor for two sessions.
	accessors sync.Map
}

// sessionWorkers is how many sessions are reconciled side by side. A session
// whose store, OpenBao or event stream does not answer holds its worker until
// the call ends, and the other workers go on; when more sessions than workers
// wait, the rest queue behind them. The queue never gives one session to two
// workers.
const sessionWorkers = 4

// sealTries is what the passes of one seal remember of each other. It is lost
// at a restart, and only makes the next leader wait once more.
type sealTries struct {
	lacking time.Time // the first list of this run of lists that lacked something
	said    time.Time // the last write of the refusal
	built   time.Time // when the manifest of the recorded digest was built, or this leader found that digest
}

// indexWait bounds one ask of the renderer to index a sealed recording; the
// renderer answers at once and indexes in its own time.
const indexWait = 30 * time.Second

// recordingGrace is how long the store may refuse a session's chunks before
// the session ends recording-failed; the agent gives up after the same time.
// It is also how long, from the session's creation, the store may refuse the
// reminder without which the session does not start.
// sealRetry is the first wait before a seal the store refused is tried again,
// sealRetryMax the longest one (sealWait). A manifest is also built twice,
// sealRetry apart, before it is written.
const (
	recordingGrace = 30 * time.Second
	sealRetry      = 30 * time.Second
	sealRetryMax   = 10 * time.Minute
)

// S3 takes any lock that ends in the future. A seal whose keeping time has
// ended, or ends within lockMargin (a lock must still lie ahead when the store
// reads it, by the store's own clock), is locked for lateLock from the pass on.
// One day is a choice, not a limit of the store: the manifest and its signature
// cannot be replaced while the late seal is new and someone may look into it,
// and they do not outlive by more than a day a keeping time that has ended.
const (
	lockMargin = time.Hour
	lateLock   = 24 * time.Hour
)

// shortFinal is how long after the instant of the seal a list of the store
// that lacks an acknowledged chunk is still asked again. Only after it is the
// recording recorded failed, IntegrityFailed.
const shortFinal = 24 * time.Hour

// localPort is the caller's port in the text of a refused connection. It is
// another one at each try, so it does not make another cause.
var localPort = regexp.MustCompile(`:[0-9]+->`)

// sealWait is the wait before the next try of a seal that has been refused for
// the time given: sealRetry, doubled each time that time has doubled, and
// sealRetryMax at most. It comes from the recorded instant of the seal, so a
// restarted controller goes on where the one before it stood. It is a step, not
// the time itself, as it stands in the condition: the write of a changed
// condition wakes a pass at once, and that pass must find nothing to change.
func sealWait(refused time.Duration) time.Duration {
	wait := sealRetry
	for wait < sealRetryMax && 2*wait <= refused {
		wait *= 2
	}
	return min(wait, sealRetryMax)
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
	if rec := s.Status.Recording; !ended && rec != nil && rec.State == accessv1.RecordingStreaming && sig.Recorded != nil {
		// What the recorder says it wrote is all of it, also from a pod that is
		// told to stop: it replaces what the ingest reported so far.
		rec.Streams, rec.End = nil, accessv1.RecordingEndStated
		acknowledged(rec, *sig.Recorded)
	}
	// The end of a session waits for nothing but the cluster: an accessor
	// OpenBao cannot look up now keeps its error, the state switch runs, and
	// the error is returned after it, so the work queue tries again and the
	// agent, unanswered, posts its report again (ACC-132). A Closing session
	// takes the accessor in close, before the revoke.
	var taken error
	if !ended && phase != accessv1.PhaseClosing { // with ready, or with closed if the pod never got ready
		taken = r.take(ctx, &s, sig.TokenAccessor, now)
	}
	var wait time.Duration
	var err, reviewed error
	switch {
	case ended:
		wait, err = r.expire(ctx, &s, now)
	case phase == accessv1.PhaseClosing:
		wait, err = r.close(ctx, &s, sig.TokenAccessor, now)
	case !s.DeletionTimestamp.IsZero():
		end(&s, accessv1.EndOperator, now)
	case phase == "" || phase == accessv1.PhasePending:
		err = r.start(ctx, &s, now)
	default:
		wait, err = r.watch(ctx, &s, sig, now)
		// A finding not acknowledged leaves the end the watch found, and the
		// findings recorded before it, to be written; it is sent again on the
		// next pass. A finding that acts ends the session (ACC-204).
		reviewed = r.review(ctx, &s, now)
	}
	if err == nil && !equality.Semantic.DeepEqual(before, s.Status) {
		err = r.Status().Update(ctx, &s) // a new phase wakes the next pass
	}
	if err = errors.Join(err, taken); err != nil {
		return ctrl.Result{}, err // the reports stay unanswered: the agent sends them again
	}
	final := s.Status.Phase == accessv1.PhaseClosed || s.Status.Phase == accessv1.PhaseFailed
	r.Signals.Applied(s.UID, sig, final)
	if final {
		r.Ingest.Forget(s.UID)
		r.forgetDecisions(string(s.UID))
		r.accessors.Range(func(accessor, _ any) bool {
			r.accessors.CompareAndDelete(accessor, s.UID)
			return true
		})
	}
	if final && controllerutil.RemoveFinalizer(&s, SessionFinalizer) {
		err = r.Update(ctx, &s)
	}
	// A clock event: notAfter, the end of the close wait, the end of the
	// object's lifetime; no object announces them.
	return ctrl.Result{RequeueAfter: wait}, errors.Join(err, reviewed)
}

// review records in the session's status each finding the review of its
// commands made that the status does not hold yet (ACC-202), once its
// session_finding is acknowledged: a finding not acknowledged is not recorded,
// and the next pass sends it again under the same id. A rule's finding counts
// on the session clock (accessv1.ClockSession). At the cap a rule's finding
// takes the place of the oldest finding a model added; with no model finding
// held it is not recorded. The first finding opens the review pending; the
// verdict is the highest severity found.
//
// Each new finding's action is review.Decide's (ACC-204): end-session or hold
// only on a target in enforce mode, for a rule's finding on typed keys, while
// the session is Active and not break-glass, within review.LiveWindow of the
// match. Either ends the session with the reason review; a hold also asks
// catalyst-api, through the finding's event, to suspend the subject's grants.
// The decision is kept in memory until the status records the finding, so a
// pass that runs again after a failed update sends and records the same
// action the first sent, whatever the time is then.
func (r *SessionReconciler) review(ctx context.Context, s *accessv1.AccessSession, now time.Time) error {
	if r.Ingest == nil || r.Ingest.Review == nil {
		return nil
	}
	var mode *string // the target's review mode, read once, at the first new finding
	for _, f := range r.Ingest.Review.Findings(s.UID) {
		key := string(s.UID) + "/" + f.ID
		rv := s.Status.Review
		drop := -1
		if rv != nil {
			if slices.ContainsFunc(rv.Findings, func(o accessv1.ReviewFinding) bool { return o.ID == f.ID }) {
				r.Signals.Forget(key)
				continue
			}
			if len(rv.Findings) >= accessv1.MaxFindings {
				if drop = slices.IndexFunc(rv.Findings, func(o accessv1.ReviewFinding) bool { return o.RuleID == broker.ModelRuleID }); drop < 0 {
					continue
				}
			}
		}
		if d, ok := r.Signals.Decided(key); ok {
			f.Action = d
		} else {
			if mode == nil {
				m, err := r.reviewMode(ctx, s)
				if err != nil {
					return err
				}
				mode = &m
			}
			var started time.Time
			if s.Status.StartedAt != nil {
				started = s.Status.StartedAt.Time
			}
			f.Action = review.Decide(review.Bar{Mode: *mode, Source: f.Source, Evidence: f.Evidence, RuleID: f.RuleID,
				Phase: s.Status.Phase, BreakGlass: s.Spec.BreakGlass != nil || s.Spec.GrantRef == nil,
				StartedAt: started, OffsetSeconds: f.OffsetSeconds, Now: now})
			r.Signals.Decide(key, f.Action)
		}
		f.Clock = accessv1.ClockSession
		if err := r.send(ctx, s, events.SubjectSessionFinding, "finding/"+f.ID, events.SessionFinding{SessionUID: string(s.UID), Namespace: s.Namespace, Session: s.Name,
			Subject: s.Spec.Subject.Email,
			Finding: events.Finding{ID: f.ID, RuleID: f.RuleID, Severity: f.Severity, OffsetSeconds: f.OffsetSeconds, Clock: f.Clock, Evidence: f.Evidence,
				Source: f.Source, Action: f.Action, Excerpt: f.Excerpt}}); err != nil {
			return err
		}
		if rv == nil {
			rv = &accessv1.ReviewStatus{State: accessv1.ReviewStatePending}
			s.Status.Review = rv
		}
		if drop >= 0 {
			rv.Findings = slices.Delete(rv.Findings, drop, drop+1)
		}
		rv.Findings = append(rv.Findings, f)
		rv.Verdict = accessv1.Verdict(rv.Findings)
		if f.Action != review.ActionNone && s.Status.Phase == accessv1.PhaseActive {
			end(s, review.EndReason, now)
		}
	}
	return nil
}

// reviewMode is the review mode of the session's target; a target gone has
// none, so no finding acts.
func (r *SessionReconciler) reviewMode(ctx context.Context, s *accessv1.AccessSession) (string, error) {
	var t accessv1.AccessTarget
	switch err := r.Get(ctx, types.NamespacedName{Namespace: s.Namespace, Name: s.Spec.TargetRef.Name}, &t); {
	case apierrors.IsNotFound(err):
		return "", nil
	case err != nil:
		return "", err
	}
	return t.Spec.Policy.Review.Mode, nil
}

// forgetDecisions drops the decisions kept for a session that ended.
func (r *SessionReconciler) forgetDecisions(uid string) {
	r.Signals.ForgetSession(uid)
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
	// this write, and nothing is created. The place of the recording is stored
	// with it, so the ingest knows it before the agent sends its first chunk.
	// Only a session of kind pod enters a pod; the others record none.
	needPod := kind == accessv1.KindPod
	if (needPod && s.Status.TargetPod == nil) || s.Status.Recording == nil {
		if s.Status.Recording == nil {
			prefix, why, err := r.prefix(ctx, s)
			if err != nil || why != "" {
				if err == nil {
					log.FromContext(ctx).Info("the session cannot start", "session", client.ObjectKeyFromObject(s), "why", why)
					end(s, accessv1.EndStartFailed, now)
				}
				return err
			}
			// Its removal is stored before the recording can begin: whatever
			// becomes of the session, the recording ends (ACC-643).
			days, groups := s.Retention()
			due := recording.ChunkLock(s.CreationTimestamp.Time, days)
			if err := recording.Remind(ctx, r.Store, due, recording.Reminder{Prefix: prefix, SessionUID: string(s.UID), Namespace: s.Namespace, Session: s.Name,
				Organization: recording.Organization(prefix), Target: s.Spec.TargetRef.Name, ReviewerGroups: groups, KeepDays: days}); err != nil {
				// The call itself may have waited long: the clock is read again.
				if failed := r.Now(); failed.Sub(s.CreationTimestamp.Time) >= recordingGrace {
					meta.SetStatusCondition(&s.Status.Conditions, metav1.Condition{Type: accessv1.ConditionRecordingHealthy, Status: metav1.ConditionFalse, Reason: "StoreFailing",
						Message: "the session did not start, as the store does not take its recording: " + err.Error(), LastTransitionTime: metav1.NewTime(failed)})
					end(s, accessv1.EndRecordingFailed, failed)
					return nil
				}
				return fmt.Errorf("session %s: the removal of its recording is not stored: %w", client.ObjectKeyFromObject(s), err)
			}
			r.Remover.Expect(due)
			s.Status.Recording = &accessv1.RecordingStatus{State: accessv1.RecordingStreaming, Prefix: prefix}
		}
		if needPod && s.Status.TargetPod == nil {
			s.Status.TargetPod = &accessv1.TargetPod{Name: host.Name, Container: host.Container}
		}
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

// organizationLabel is the label the organization controller puts on each
// namespace of an Organization, its value the Organization's slug.
const organizationLabel = "openova.io/organization"

// prefix is the place of the session's recording: under the Organization its
// namespace is labelled with, else under platform; why is the reason, a
// sentence, it has none.
func (r *SessionReconciler) prefix(ctx context.Context, s *accessv1.AccessSession) (string, string, error) {
	var ns corev1.Namespace
	if err := r.Reader.Get(ctx, types.NamespacedName{Name: s.Namespace}, &ns); client.IgnoreNotFound(err) != nil {
		return "", "", err
	}
	p, err := recording.Prefix(ns.Labels[organizationLabel], s.CreationTimestamp.Time, string(s.UID))
	if err != nil {
		return "", "the recording has no place: " + err.Error(), nil
	}
	return p, "", nil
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
	case !kinds.Owns(&t, r.Region): // ACC-250: never a session here for what another region's cluster runs
		return why("the target is in the region %s, not in this one", t.Spec.Region)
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
	var host kinds.HostPod
	if t.Spec.Kind == accessv1.KindPod { // the other kinds enter no pod of the target
		var err error
		if host, err = r.hostPod(ctx, &t, s.Status.TargetPod); err != nil {
			return fail(err)
		}
		if host.Name == "" {
			return why("no Ready pod matches the target")
		}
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
	if target == "" && !t.Reviewed() { // ACC-202: a target switched to review mode off reviews its open sessions no more
		r.Ingest.EndReview(s.UID)
	}
	p, wait := r.progress(s, now), s.Spec.NotAfter.Sub(now)
	failing := s.Status.Recording != nil && !p.FailingSince.IsZero()
	if failing {
		wait = min(wait, p.FailingSince.Add(recordingGrace).Sub(now))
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
	case failing && wait <= 0:
		end(s, accessv1.EndRecordingFailed, now)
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
	return max(wait, 0), nil
}

// progress writes what the ingest stored of the session's recording into its
// status, and whether the store takes its chunks. Before the first chunk, and
// after a restart until the next one, the status keeps what it says; after a
// restart the ingest knows only the streams it stored since (acknowledged).
func (r *SessionReconciler) progress(s *accessv1.AccessSession, now time.Time) broker.Progress {
	p, rec := r.Ingest.Get(s.UID), s.Status.Recording
	if rec == nil {
		return p
	}
	if rec.End != accessv1.RecordingEndStated {
		acknowledged(rec, p.Streams)
	}
	c := metav1.Condition{Type: accessv1.ConditionRecordingHealthy, Status: metav1.ConditionTrue, Reason: "ChunksStored",
		Message: "the store took every chunk sent so far", LastTransitionTime: metav1.NewTime(now)}
	switch {
	case !p.FailingSince.IsZero():
		c.Status, c.Reason, c.Message = metav1.ConditionFalse, "StoreFailing", "the store has refused the recording's chunks since "+events.Time(p.FailingSince)
	case len(p.Streams) == 0:
		return p
	}
	meta.SetStatusCondition(&s.Status.Conditions, c)
	return p
}

// acknowledged takes streams the store is known to hold into the recording's:
// each replaces the one of its name, unless it has fewer chunks, as a stored
// chunk does not go away, and the others stay.
func acknowledged(rec *accessv1.RecordingStatus, streams []accessv1.RecordingStream) {
	for _, st := range streams {
		i := slices.IndexFunc(rec.Streams, func(o accessv1.RecordingStream) bool { return o.Name == st.Name })
		switch {
		case i < 0:
			rec.Streams = append(rec.Streams, st)
		case st.Chunks >= rec.Streams[i].Chunks:
			rec.Streams[i] = st
		}
	}
	slices.SortFunc(rec.Streams, func(a, b accessv1.RecordingStream) int { return strings.Compare(a.Name, b.Name) })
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
// policy; then it revokes the OpenBao token of a database session's pod;
// then it seals the recording; then it records the findings of the session's
// review; then the session is Closed, or Failed when it never started. Every
// close kind ends here. The objects are in the pod's namespace; a session
// that ended before its pod was stored may have left some in the controller's
// namespace (kind pod) or in its own (the kinds whose pod runs beside the
// target), so both are cleared. An accessor the pod reported and the session
// has not taken yet is taken first; OpenBao failing to look it up stops
// nothing but the revoke: the pod still goes, and the session stays Closing,
// its end reason set, until the accessor is taken and revoked (ACC-132).
func (r *SessionReconciler) close(ctx context.Context, s *accessv1.AccessSession, reported string, now time.Time) (time.Duration, error) {
	taken := r.take(ctx, s, reported, now)
	namespaces := []string{r.Env.AccessNamespace, s.Namespace}
	if s.Status.PodRef != nil {
		namespaces = []string{s.Status.PodRef.Namespace}
	}
	for _, ns := range slices.Compact(namespaces) {
		if wait, gone, err := r.clear(ctx, s, types.NamespacedName{Namespace: ns, Name: kinds.Name(s)}, now); !gone || err != nil {
			return wait, errors.Join(err, taken)
		}
	}
	if taken != nil {
		return 0, taken // the session stays Closing until its accessor is looked up
	}
	if err := r.revoke(ctx, s, now); err != nil {
		return 0, err // the session stays Closing until its database user is revoked
	}
	if done, retry, err := r.seal(ctx, s, now); !done || err != nil {
		return retry, err // the session stays Closing until its recording is sealed
	}
	if err := r.review(ctx, s, now); err != nil { // a Closing session: no finding acts
		return 0, err // the session stays Closing until each of its findings is recorded; the seal took the last chunk
	}
	if err := r.sendClosed(ctx, s); err != nil {
		return 0, err // the session stays Closing until its closing record is acknowledged
	}
	s.Status.Phase = accessv1.PhaseClosed
	if c := meta.FindStatusCondition(s.Status.Conditions, accessv1.ConditionRecordingHealthy); s.Status.EndReason == accessv1.EndStartFailed || (c != nil && c.Reason == "Tampered") {
		s.Status.Phase = accessv1.PhaseFailed
	}
	return r.TTL, nil
}

// revoke revokes the OpenBao token of a database session's pod once the pod
// is gone (so no rotation of its mount logs in again), and with it the lease
// of the session's database user, whose revocation ends its connections and
// drops it (ACC-132). A second revoke of the accessor is harmless. Without an
// accessor (another kind, or a pod that never reported one) there is nothing
// to revoke: the token's lifetime, the kind's maximum duration, bounds the user.
// The report lives in the controller's memory only: a restart after the pod is
// gone loses an accessor not taken yet, and a database session then closes
// with that logged.
func (r *SessionReconciler) revoke(ctx context.Context, s *accessv1.AccessSession, now time.Time) error {
	if s.Status.TokenAccessor == "" {
		if s.Status.PodRef != nil && !refused(s) && r.database(ctx, s) {
			log.FromContext(ctx).Info("nothing to revoke: no token accessor of the session's pod was taken; the login's own end (55 minutes) bounds the session's database user",
				"session", client.ObjectKeyFromObject(s))
		}
		return nil
	}
	if meta.IsStatusConditionTrue(s.Status.Conditions, accessv1.ConditionRevoked) {
		return nil
	}
	if r.Tokens == nil {
		return errors.New("the session holds a token accessor and no OpenBao client revokes it")
	}
	if err := r.Tokens.RevokeAccessor(ctx, s.Status.TokenAccessor); err != nil {
		return fmt.Errorf("revoke the token of the session's database user: %w", err)
	}
	meta.SetStatusCondition(&s.Status.Conditions, metav1.Condition{Type: accessv1.ConditionRevoked, Status: metav1.ConditionTrue, Reason: "TokenRevoked",
		Message: "the OpenBao token of the session's pod is revoked, and the lease of its database user with it", LastTransitionTime: metav1.NewTime(now)})
	return nil
}

// reasonAccessorRefused marks a session whose pod reported an accessor that is
// not a login of the pod; it is looked up once, and never kept or revoked.
const reasonAccessorRefused = "AccessorRefused"

// database says whether the session's target is of kind database, or can no
// longer be read (it may have been).
func (r *SessionReconciler) database(ctx context.Context, s *accessv1.AccessSession) bool {
	var t accessv1.AccessTarget
	err := r.Get(ctx, types.NamespacedName{Namespace: s.Namespace, Name: s.Spec.TargetRef.Name}, &t)
	return err != nil || t.Spec.Kind == accessv1.KindDatabase
}

// take takes the accessor a session's pod reported, once: a session's
// accessor is set once and never replaced, so a second, different report is
// refused and logged, the first one kept; an accessor another session of the
// cluster holds is refused and logged without asking OpenBao (the
// controller's own sessions say it); any other is looked up (adopt).
func (r *SessionReconciler) take(ctx context.Context, s *accessv1.AccessSession, reported string, now time.Time) error {
	switch {
	case reported == "" || reported == s.Status.TokenAccessor || refused(s):
		return nil
	case s.Status.TokenAccessor != "":
		log.FromContext(ctx).Info("refused a second, different token accessor the session's pod reports: a session's accessor is set once; the first is kept and revoked",
			"session", client.ObjectKeyFromObject(s), "kept", s.Status.TokenAccessor, "reported", reported)
		return nil
	}
	var all accessv1.AccessSessionList
	if err := r.List(ctx, &all); err != nil {
		return fmt.Errorf("list the sessions to check the token accessor the session's pod reports: %w", err)
	}
	for _, o := range all.Items {
		if o.UID != s.UID && o.Status.TokenAccessor == reported {
			r.refuse(ctx, s, now, "it is the token accessor of another session", "other", client.ObjectKeyFromObject(&o))
			return nil
		}
	}
	// The status of a session that takes the accessor at this moment does not
	// say so yet. Whether it keeps it is not known, so this one asks again.
	if holder, held := r.accessors.LoadOrStore(reported, s.UID); held && holder != s.UID {
		return fmt.Errorf("session %s: the token accessor its pod reports is being taken by another session", client.ObjectKeyFromObject(s))
	}
	err := r.adopt(ctx, s, reported, now)
	if s.Status.TokenAccessor != reported {
		r.accessors.CompareAndDelete(reported, s.UID)
	}
	return err
}

// adopt keeps the accessor a session's pod reports only once OpenBao names it
// a token of this session's own login: of login role kinds.DatabaseRole, of
// the session pod's service account, in the pod's namespace (the metadata a
// Kubernetes login writes, openbao.Client.LookupAccessor), created no earlier
// than the session's pod. The controller's
// right to revoke by accessor is not limited to one role, so an accessor of
// any other token (another component's, another role's, another namespace's,
// an older one, or one OpenBao does not know) is refused, logged with the session's name,
// and never revoked (ACC-132). A lookup OpenBao does not answer is tried again.
func (r *SessionReconciler) adopt(ctx context.Context, s *accessv1.AccessSession, accessor string, now time.Time) error {
	if r.Tokens == nil {
		return errors.New("the session's pod reports a token accessor and no OpenBao client looks it up")
	}
	m, created, known, err := r.Tokens.LookupAccessor(ctx, accessor)
	if err != nil {
		return fmt.Errorf("look up the token accessor the session's pod reports: %w", err)
	}
	if !known || s.Status.PodRef == nil || m["role"] != kinds.DatabaseRole || m["service_account_name"] != SessionServiceAccount ||
		m["service_account_namespace"] != s.Status.PodRef.Namespace {
		r.refuse(ctx, s, now, "it is no login of this session's pod", "known", known, "role", m["role"], "serviceAccount", m["service_account_namespace"]+"/"+m["service_account_name"])
		return nil
	}
	born := s.CreationTimestamp.Time
	var pod corev1.Pod
	if err := r.Reader.Get(ctx, types.NamespacedName{Namespace: s.Status.PodRef.Namespace, Name: s.Status.PodRef.Name}, &pod); err == nil {
		born = later(born, pod.CreationTimestamp.Time)
	} else if !apierrors.IsNotFound(err) {
		return err
	}
	if created.Before(born.Truncate(time.Second)) {
		r.refuse(ctx, s, now, "its token was created before the session's pod", "created", created, "pod", born)
		return nil
	}
	s.Status.TokenAccessor = accessor
	return nil
}

func later(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
}

// refuse logs a refused accessor and marks the session, which then takes no
// other: the token's lifetime bounds the session's database user.
func (r *SessionReconciler) refuse(ctx context.Context, s *accessv1.AccessSession, now time.Time, why string, kv ...any) {
	log.FromContext(ctx).Info("refused the token accessor the session's pod reports: "+why+"; it is never revoked", append([]any{"session", client.ObjectKeyFromObject(s)}, kv...)...)
	meta.SetStatusCondition(&s.Status.Conditions, metav1.Condition{
		Type:               accessv1.ConditionRevoked,
		Status:             metav1.ConditionFalse,
		Reason:             reasonAccessorRefused,
		Message:            "the token accessor the session's pod reported is refused (" + why + "); it is not revoked, the token's lifetime bounds the session's database user",
		LastTransitionTime: metav1.NewTime(now),
	})
}

// refused holds once the session's pod reported an accessor adopt refused.
func refused(s *accessv1.AccessSession) bool {
	c := meta.FindStatusCondition(s.Status.Conditions, accessv1.ConditionRevoked)
	return c != nil && c.Reason == reasonAccessorRefused
}

// clear removes the session's objects named key in key's namespace: the pod
// first, and once it is gone the mount class, then the policy. gone holds
// when none is left there; until then wait is how long to wait.
func (r *SessionReconciler) clear(ctx context.Context, s *accessv1.AccessSession, key types.NamespacedName, now time.Time) (time.Duration, bool, error) {
	var pod corev1.Pod
	if err := r.Reader.Get(ctx, key, &pod); err == nil {
		left := s.Status.EndedAt.Add(closeWait).Sub(now)
		if pod.DeletionTimestamp == nil || left <= 0 {
			opts := []client.DeleteOption{}
			if left <= 0 {
				opts = append(opts, client.GracePeriodSeconds(0))
			}
			if err := r.Delete(ctx, &pod, opts...); client.IgnoreNotFound(err) != nil {
				return 0, false, err
			}
		}
		return max(left, 0), false, nil // the pod's deletion wakes the reconciler
	} else if !apierrors.IsNotFound(err) {
		return 0, false, err
	}
	for _, gvk := range []string{"secrets-store.csi.x-k8s.io/v1/SecretProviderClass", "cilium.io/v2/CiliumNetworkPolicy"} {
		o := &unstructured.Unstructured{}
		o.SetAPIVersion(gvk[:strings.LastIndex(gvk, "/")])
		o.SetKind(gvk[strings.LastIndex(gvk, "/")+1:])
		o.SetNamespace(key.Namespace)
		o.SetName(key.Name)
		if err := r.Delete(ctx, o); client.IgnoreNotFound(err) != nil {
			return 0, false, err
		}
		// The policy is removed only once the mount class is gone.
		if err := r.Reader.Get(ctx, key, o); !apierrors.IsNotFound(err) {
			return 0, false, fmt.Errorf("session %s: %s %s is not gone yet (%v)", client.ObjectKeyFromObject(s), o.GetKind(), key, err)
		}
	}
	return 0, true, nil
}

// sendClosed sends session_closed and waits for the acknowledgement. Its id
// is the session's UID and end reason, so a retry, by this leader or the next
// after a restart, sends the same id and the stream drops the copy.
func (r *SessionReconciler) sendClosed(ctx context.Context, s *accessv1.AccessSession) error {
	started, digest := "", ""
	if s.Status.StartedAt != nil {
		started = events.Time(s.Status.StartedAt.Time)
	}
	if s.Status.Recording != nil && s.Status.Recording.State == accessv1.RecordingSealed {
		digest = s.Status.Recording.ManifestSHA256 // a digest recorded for a seal that failed names no sealed manifest
	}
	return r.send(ctx, s, events.SubjectSessionClosed, s.Status.EndReason, events.SessionClosed{OpeningID: s.Annotations[broker.AnnotationOpening],
		SessionUID: string(s.UID), Namespace: s.Namespace, Session: s.Name, Subject: s.Spec.Subject.Email, StartedAt: started,
		EndedAt: events.Time(s.Status.EndedAt.Time), EndReason: s.Status.EndReason, ManifestSHA256: digest})
}

// send sends one subject of the session, its envelope id the session's UID
// and suffix, and waits for the acknowledgement.
func (r *SessionReconciler) send(ctx context.Context, s *accessv1.AccessSession, subject, suffix string, data any) error {
	ce, err := events.Envelope(subject, r.Source, data)
	if err != nil {
		return err
	}
	ce.ID = string(s.UID) + "/" + suffix
	sendCtx, cancel := context.WithTimeout(ctx, sendTimeout)
	defer cancel()
	if err := r.Events.SendCloudEvent(sendCtx, ce); err != nil {
		return fmt.Errorf("session %s: send %s: %w", client.ObjectKeyFromObject(s), subject, err)
	}
	return nil
}

// seal ends a streaming recording once the session pod is gone. Its first
// pass records the instant of the seal, which refuses every later chunk, on
// this leader and the next. The next pass waits for the chunks being stored,
// writes the manifest and its signature, each locked until that instant plus
// the retention, and sends recording_sealed; only then is the recording
// recorded sealed. The digest of the manifest built is recorded in the status
// in a pass that writes nothing to the store, and the manifest is written only
// in a later pass that read it back, so a manifest in the store whose digest
// is not the recorded one was put there by someone else. That later pass comes
// sealRetry or more after the first and builds the manifest from a list of its
// own: a chunk acknowledged just before a restart may be in neither the status
// nor the first list, and a manifest without it, once locked, would call a
// genuine recording broken for good. Another digest starts that time anew, and
// so does a restart. A seal cut short is done again to the same manifest. A
// store that refuses the seal is tried again after sealWait, for as long as it refuses, and the session says so in
// its condition RecordingHealthy, SealFailing, with the refusal (the log has
// every one). A seal that succeeds only after the keeping
// time has ended states that end everywhere and says that no lock is claimed.
//
// A list of the store is never proof alone: while the store restarts it may
// come back empty or short and without an error. The first pass therefore
// records the count of chunks the ingest had acknowledged, and only a list with
// all of them and no gap is sealed; any other is SealFailing and asked again as
// a refusal is, and makes the recording IntegrityFailed only once shortFinal
// has passed and lists sealRetryMax apart lack chunks. A recording of which no
// chunk is known is recorded failed, NothingRecorded, only at a second empty
// list, sealRetry or more after the first. A list or a refusal in between
// starts that time anew, and so does a restart.
//
// What is sealed is what the recorder wrote: the chunks the ingest acknowledged
// or the recorder stated with closed, compared by their bytes and chain value.
// Without the recorder's statement the session says that the end may be missing
// (End, the reason SealedWithoutEnd and the event), and more chunks are taken
// than were counted. Of a stream this ingest has loaded the count is exact, so
// that is one, the chunk whose answer was lost. Of any other the count is the
// status's, which is written only every few seconds and is behind after a
// restart: every chunk whose chain runs on from it is taken, as refusing them
// would call an untouched recording broken for good. Nothing but that chain
// speaks for them, so their number is stated (Unconfirmed, the condition and
// the event).
//
// A recording the store holds broken (a key that does not belong there, a
// chunk without its chain value, one that is not the recorder's) is recorded
// failed, and the session closes without it; a tampered one (a manifest or a signature the seal did not
// write) fails the session, and nothing is signed.
func (r *SessionReconciler) seal(ctx context.Context, s *accessv1.AccessSession, now time.Time) (bool, time.Duration, error) {
	rec := s.Status.Recording
	if rec == nil || rec.State != accessv1.RecordingStreaming {
		return true, 0, nil
	}
	// No chunk is taken from here on: Close refuses every later put, on a cache
	// that has not seen SealedAt yet too, and waits for the puts in flight, so
	// the streams the ingest knows now are all it acknowledged.
	r.Ingest.Close(s.UID)
	counted := r.Ingest.Get(s.UID).Streams
	if rec.End != accessv1.RecordingEndStated {
		acknowledged(rec, counted)
	}
	if rec.SealedAt == nil {
		at := metav1.NewTime(now)
		rec.SealedAt = &at
		return false, 0, nil // the write of the instant wakes the next pass
	}
	stored, stated := map[string]recording.Stored{}, rec.End == accessv1.RecordingEndStated
	for _, st := range rec.Streams {
		exact := slices.ContainsFunc(counted, func(o accessv1.RecordingStream) bool { return o.Name == st.Name })
		stored[st.Name] = recording.Stored{Chunks: st.Chunks, Bytes: st.Bytes, Chain: st.Chain, Exact: exact, Final: exact && st.Unconfirmed > 0}
	}
	days, groups := s.Retention()
	until := rec.SealedAt.Add(time.Duration(days) * 24 * time.Hour).UTC()
	m, err := r.manifest(ctx, s, groups)
	if err != nil {
		return false, 0, err
	}
	lock := until
	if until.Before(now.Add(lockMargin)) {
		lock = now.Add(lateLock)
	}
	m.RetainUntil = until.Format(time.RFC3339)
	v, _ := r.sealing.LoadOrStore(s.UID, &sealTries{})
	tries := v.(*sealTries)
	if rec.ManifestSHA256 != "" {
		if tries.built.IsZero() {
			tries.built = now
		}
		if wait := sealRetry - now.Sub(tries.built); wait > 0 {
			return false, wait, nil // the write of the digest wakes a pass at once
		}
	}
	// The Remover removes nothing of this recording before until, and from its
	// intent on a missing chunk is a removal, never a broken recording.
	if !until.After(now) {
		var gone recording.Removal
		found, err := recording.ReadJSON(ctx, r.Store, recording.IntentKey(rec.Prefix), &gone)
		if err != nil {
			return false, 0, err
		}
		if found {
			r.sealing.Delete(s.UID)
			rec.State = accessv1.RecordingFailed
			meta.SetStatusCondition(&s.Status.Conditions, metav1.Condition{Type: accessv1.ConditionRecordingHealthy, Status: metav1.ConditionFalse, LastTransitionTime: metav1.NewTime(now),
				Reason: "KeepingTimeEnded", Message: "the recording was not sealed before its keeping time ended at " + gone.RetainUntil + ", so it is no longer kept and nothing is signed"})
			return true, 0, nil
		}
	}
	b, signature, err := recording.Seal(ctx, r.Store, r.Signer, rec.Prefix, rec.ManifestSHA256, stored, stated, &m, lock)
	if errors.Is(err, recording.ErrUnrecorded) {
		rec.ManifestSHA256 = recording.Digest(b)
		acknowledged(rec, statusStreams(rec.Streams, m.Streams)) // what a list showed is stored, so no later list has less
		tries.lacking, tries.built = time.Time{}, now
		return false, sealRetry, nil
	}
	c := metav1.Condition{Type: accessv1.ConditionRecordingHealthy, Status: metav1.ConditionFalse, LastTransitionTime: metav1.NewTime(now)}
	var broken *recording.IntegrityError
	nothing := errors.Is(err, recording.ErrNothingRecorded)
	lacks := errors.As(err, &broken) && broken.Short
	switch {
	case !nothing && !lacks:
		tries.lacking = time.Time{}
	case tries.lacking.IsZero():
		tries.lacking = now
	}
	again := nothing && now.Sub(tries.lacking) < sealRetry ||
		lacks && (now.Sub(rec.SealedAt.Time) < shortFinal || now.Sub(tries.lacking) < sealRetryMax)
	if err == nil || !again && (nothing || broken != nil) {
		r.sealing.Delete(s.UID)
	}
	switch {
	case nothing && !again:
		rec.State, c.Reason, c.Message = accessv1.RecordingFailed, "NothingRecorded", "nothing was recorded: "+err.Error()
		meta.SetStatusCondition(&s.Status.Conditions, c)
		return true, 0, nil
	case broken != nil && broken.Tampered:
		rec.State, c.Reason, c.Message = accessv1.RecordingFailed, "Tampered", "the recording is tampered and nothing is signed: "+err.Error()
		meta.SetStatusCondition(&s.Status.Conditions, c)
		return true, 0, nil
	case broken != nil && !again:
		rec.State, c.Reason, c.Message = accessv1.RecordingFailed, "IntegrityFailed", "the recording cannot be sealed: "+err.Error()
		meta.SetStatusCondition(&s.Status.Conditions, c)
		return true, 0, nil
	case err != nil:
		wait := sealWait(now.Sub(rec.SealedAt.Time))
		log.FromContext(ctx).Info("the recording is not sealed yet", "session", client.ObjectKeyFromObject(s), "tryAgainIn", wait.String(), "refusal", err.Error())
		// Each write wakes the next try at once. So the refusal that stands is
		// kept while the wait and the cause are the same (the local port in the
		// text is another one at each try), and another cause replaces it at
		// most once in sealRetry, as causes may take turns.
		text := fmt.Sprintf("the recording is not sealed yet, tried again in %s: ", wait)
		c.Reason, c.Message = "SealFailing", text+err.Error()
		old := meta.FindStatusCondition(s.Status.Conditions, c.Type)
		if old == nil || old.Reason != c.Reason || !strings.HasPrefix(old.Message, text) ||
			localPort.ReplaceAllString(old.Message, "->") != localPort.ReplaceAllString(c.Message, "->") && now.Sub(tries.said) >= sealRetry {
			meta.SetStatusCondition(&s.Status.Conditions, c)
			tries.said = now
		}
		return false, wait, nil
	}
	digest, streams, unconfirmed := recording.Digest(b), statusStreams(rec.Streams, m.Streams), int64(0)
	for _, st := range streams {
		unconfirmed += st.Unconfirmed
	}
	if err := r.send(ctx, s, events.SubjectRecordingSealed, "sealed", events.RecordingSealed{OpeningID: s.Annotations[broker.AnnotationOpening],
		SessionUID: string(s.UID), Namespace: s.Namespace, Session: s.Name, Prefix: rec.Prefix, ManifestSHA256: digest, Signature: signature,
		SealedAt: events.Time(rec.SealedAt.Time), RetainUntil: events.Time(until), EndMissing: !stated, Unconfirmed: unconfirmed}); err != nil {
		return false, 0, err
	}
	rec.State, rec.ManifestSHA256, rec.Streams = accessv1.RecordingSealed, digest, streams
	// An object an earlier pass of this seal stored has that pass's lock, which
	// never ends later than this one.
	rec.RetainUntil, rec.LockedUntil = &metav1.Time{Time: until}, &metav1.Time{Time: lock}
	c.Status, c.Reason, c.Message = metav1.ConditionTrue, "Sealed", "the recording is sealed and its manifest signed"
	if !stated {
		rec.End = accessv1.RecordingEndMissing
		c.Reason = "SealedWithoutEnd"
		c.Message += "; the recorder never stated its end, so its last seconds may be missing"
	}
	if unconfirmed > 0 {
		c.Message += fmt.Sprintf("; its last chunks, %d in number, were never confirmed to the session's status and are held by their chain alone", unconfirmed)
	}
	if !until.After(now) {
		c.Reason = "SealedAfterKeepingTime"
		c.Message += "; its keeping time had already ended at " + events.Time(until) + ", before the seal, so no lock is claimed for it"
	}
	meta.SetStatusCondition(&s.Status.Conditions, c)
	r.index(ctx, s, rec.Prefix, digest, m.Streams)
	return true, 0, nil
}

// statusStreams are a manifest's streams as the status states them. The chunks
// known does not count are added to the stream's unconfirmed ones.
func statusStreams(known []accessv1.RecordingStream, streams []recording.Stream) []accessv1.RecordingStream {
	before := map[string]accessv1.RecordingStream{}
	for _, st := range known {
		before[st.Name] = st
	}
	var out []accessv1.RecordingStream
	for _, st := range streams {
		k := before[st.Name]
		out = append(out, accessv1.RecordingStream{Name: st.Name, Chunks: st.Chunks, Bytes: st.Bytes, Chain: st.Chain,
			Unconfirmed: k.Unconfirmed + max(0, st.Chunks-k.Chunks)})
	}
	return out
}

// index asks the renderer, apart from the pass, to index a sealed recording
// that has a screen stream; a terminal-only recording has no frame to show.
// An ask that fails is logged: the frame tool asks again at its first frame.
func (r *SessionReconciler) index(ctx context.Context, s *accessv1.AccessSession, prefix, digest string, streams []recording.Stream) {
	if r.Frames == nil || !slices.ContainsFunc(streams, func(st recording.Stream) bool { return strings.HasPrefix(st.Name, "screen-") }) {
		return
	}
	logger, key := log.FromContext(ctx), client.ObjectKeyFromObject(s)
	ictx, cancel := context.WithTimeout(context.WithoutCancel(ctx), indexWait)
	if r.indexing != nil {
		r.indexing.Add(1)
	}
	go func() {
		if r.indexing != nil {
			defer r.indexing.Done()
		}
		defer cancel()
		if _, err := r.Frames.Index(ictx, prefix, digest); err != nil {
			logger.Error(err, "the frame renderer was not asked to index the sealed recording; the frame tool asks again", "session", key, "prefix", prefix)
		}
	}()
}

// manifest says what the session was, as the seal writes it. The target's
// kind and display name are empty when the target was deleted, the grant's
// approvals when the grant was.
func (r *SessionReconciler) manifest(ctx context.Context, s *accessv1.AccessSession, groups []string) (recording.Manifest, error) {
	m := recording.Manifest{SessionUID: string(s.UID), Namespace: s.Namespace, Organization: recording.Organization(s.Status.Recording.Prefix),
		Session: s.Name, Target: recording.Target{Name: s.Spec.TargetRef.Name}, Approvals: []recording.Approval{}, Subject: s.Spec.Subject.Email,
		Account: s.Spec.Account, CredentialID: s.Status.CredentialID, ClientAddress: s.Spec.ClientAddress, EndReason: s.Status.EndReason,
		Controls:       recording.Controls{Keystrokes: s.Spec.Controls.Keystrokes, ClipboardCopy: s.Spec.Controls.ClipboardCopy, ClipboardPaste: s.Spec.Controls.ClipboardPaste},
		ReviewerGroups: groups, Sovereign: r.Sovereign, Region: r.Region, CreatedAt: events.Time(s.CreationTimestamp.Time), KeyVersion: r.KeyVersion}
	if s.Status.StartedAt != nil {
		m.StartedAt = events.Time(s.Status.StartedAt.Time)
	}
	if s.Status.EndedAt != nil {
		m.EndedAt = events.Time(s.Status.EndedAt.Time)
	}
	if s.Spec.BreakGlass != nil {
		m.BreakGlassReason = s.Spec.BreakGlass.Reason
	}
	var t accessv1.AccessTarget
	switch err := r.Get(ctx, types.NamespacedName{Namespace: s.Namespace, Name: s.Spec.TargetRef.Name}, &t); {
	case err == nil:
		m.Target.Kind, m.Target.DisplayName = t.Spec.Kind, t.Spec.DisplayName
	case !apierrors.IsNotFound(err):
		return m, err
	}
	if s.Spec.GrantRef == nil {
		return m, nil
	}
	m.Grant = s.Spec.GrantRef.Name
	var g accessv1.AccessGrant
	switch err := r.Get(ctx, types.NamespacedName{Namespace: s.Namespace, Name: m.Grant}, &g); {
	case err == nil:
		for _, a := range g.Spec.Approvals {
			m.Approvals = append(m.Approvals, recording.Approval{By: a.By, At: events.Time(a.At.Time)})
		}
	case !apierrors.IsNotFound(err):
		return m, err
	}
	return m, nil
}

// expire deletes a Closed or Failed session once it is older than the TTL and
// no finding of its review waits for a reviewer's disposition (ACC-204): the
// disposition, a write to the session's status, wakes the next pass.
func (r *SessionReconciler) expire(ctx context.Context, s *accessv1.AccessSession, now time.Time) (time.Duration, error) {
	if s.Status.Review != nil && slices.ContainsFunc(s.Status.Review.Findings, func(f accessv1.ReviewFinding) bool { return f.Disposition == nil }) {
		return 0, nil
	}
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
// reports of the internal port; no ticker. sessionWorkers sessions are
// reconciled at once, so what the passes share is locked: Signals, Ingest,
// Remover, sealing and accessors.
func (r *SessionReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).Named("accesssession").
		WithOptions(controller.Options{MaxConcurrentReconciles: sessionWorkers}).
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
