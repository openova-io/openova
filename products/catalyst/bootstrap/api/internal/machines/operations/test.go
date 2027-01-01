package operations

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/machines/apis/v1alpha1"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/machines/runner"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/machines/runresult"
)

// The reasons a test run, or a target of one, is refused or stopped.
const (
	MessageTestingDisabled = "testing-disabled"
	MessageScopeMissing    = "scope-not-found"
	MessageScopeDisabled   = "scope-disabled"
	MessageScopeExpired    = "scope-expired"
	MessageScopeKilled     = "scope-killed"
	MessageScopeInvalid    = "scope-invalid"
	MessageKilled          = "killed"
	MessageTestOSUnknown   = ReasonOSUnknown + ": the operating system of the machine is not known; the test did not start"
)

// scopeReasons are the reasons of a TestScope's condition Ready (ConditionReady), by the
// message that refuses a run.
var scopeReasons = map[string]string{
	"":                        "Valid",
	MessageTestingDisabled:    "TestingDisabled",
	MessageScopeDisabled:      "Disabled",
	MessageScopeExpired:       "Expired",
	MessageScopeKilled:        "Killed",
	MessageScopeInvalid:       "InvalidSpec",
	MessagePatchWindowMissing: "WindowNotFound",
	MessagePatchWindowInvalid: "WindowInvalid",
}

// identityVolume is the volume of the projected token an SSH-mode Job logs in to OpenBao
// with. A test Job has none: it opens no SSH session and reads no secret.
const identityVolume = "openbao-token"

func testFinal(phase string) bool {
	return final(phase) || phase == v1alpha1.RunCancelled || phase == v1alpha1.RunKilled
}

// CheckTestScope reports the first field of a TestScope that does not bound a test. The
// API server refuses most of these; the controller refuses them again, so a scope written
// around the schema allows nothing.
func CheckTestScope(s *v1alpha1.TestScope) error {
	if len(s.Spec.Profiles) == 0 {
		return errors.New("spec.profiles names no profile")
	}
	seen := map[string]bool{}
	for _, p := range s.Spec.Profiles {
		if p != runner.ProfileWebPassive && p != runner.ProfileNetworkPassive {
			return fmt.Errorf("spec.profiles: %q is not a test profile", p)
		}
		if seen[p] {
			return fmt.Errorf("spec.profiles names %q twice", p)
		}
		seen[p] = true
	}
	if _, err := testPorts(s); err != nil {
		return err
	}
	if _, err := testRate(s); err != nil {
		return err
	}
	if _, err := testDuration(s); err != nil {
		return err
	}
	sel := s.Spec.MachineSelector
	if len(sel.MatchLabels) == 0 && len(sel.MatchExpressions) == 0 {
		return errors.New("spec.machineSelector is empty; a scope selects machines by label, never all of them")
	}
	if _, err := metav1.LabelSelectorAsSelector(&sel); err != nil {
		return fmt.Errorf("spec.machineSelector: %w", err)
	}
	if sel.MatchLabels[v1alpha1.LabelClass] == v1alpha1.ClassNode {
		return errors.New("spec.machineSelector selects the cluster's own nodes, which are never tested")
	}
	if len(s.Spec.Approvers) == 0 {
		return errors.New("spec.approvers names no one")
	}
	if s.Spec.ExpiresAt.IsZero() {
		return errors.New("spec.expiresAt is not set")
	}
	_, err := testNamespaces(s)
	return err
}

// testPorts are the ports a test of the scope may reach; never the SSH port 22 and never the
// ports 8200 and 8202 of the secrets store OpenBao.
func testPorts(s *v1alpha1.TestScope) ([]int32, error) {
	if len(s.Spec.Ports) == 0 {
		return slices.Clone(v1alpha1.DefaultTestPorts), nil
	}
	seen := map[int32]bool{}
	for _, p := range s.Spec.Ports {
		if p < 1 || p > 65535 {
			return nil, fmt.Errorf("spec.ports: %d is not a port", p)
		}
		if p == sshPort {
			return nil, fmt.Errorf("spec.ports: %d is the SSH port, which a test never reaches", p)
		}
		if isOpenBaoPort(p) {
			return nil, fmt.Errorf("spec.ports: %d is a port of the secrets store OpenBao, which a test never reaches", p)
		}
		if seen[p] {
			return nil, fmt.Errorf("spec.ports names %d twice", p)
		}
		seen[p] = true
	}
	return slices.Clone(s.Spec.Ports), nil
}

// testRate is the number of requests per second a test sends to one machine.
func testRate(s *v1alpha1.TestScope) (int32, error) {
	if s.Spec.RateLimit == nil || s.Spec.RateLimit.RequestsPerSecond == 0 {
		return v1alpha1.DefaultTestRequestsPerSecond, nil
	}
	if n := s.Spec.RateLimit.RequestsPerSecond; n < 1 || n > v1alpha1.MaxTestRequestsPerSecond {
		return 0, fmt.Errorf("spec.rateLimit.requestsPerSecond %d is not between 1 and %d", n, v1alpha1.MaxTestRequestsPerSecond)
	}
	return s.Spec.RateLimit.RequestsPerSecond, nil
}

// testDuration is the longest a Job of a run of the scope may run.
func testDuration(s *v1alpha1.TestScope) (time.Duration, error) {
	text := s.Spec.MaxRunDuration
	if text == "" {
		text = v1alpha1.DefaultTestMaxRunDuration
	}
	d, err := time.ParseDuration(text)
	if err != nil || d <= 0 || d > v1alpha1.MaxTestRunDurationSeconds*time.Second {
		return 0, fmt.Errorf("spec.maxRunDuration %q is not a duration above 0s and at most 4h", s.Spec.MaxRunDuration)
	}
	return d, nil
}

// testNamespaces are the namespaces whose machines a TestScope reaches, by the rule of
// PatchPolicies: a scope outside the platform's namespace reaches its own namespace only,
// and a list that names another namespace is refused, never narrowed.
func testNamespaces(s *v1alpha1.TestScope) ([]string, error) {
	if s.Namespace == PlatformNamespace && len(s.Spec.Namespaces) > 0 {
		return s.Spec.Namespaces, nil
	}
	for _, namespace := range s.Spec.Namespaces {
		if namespace != s.Namespace {
			return nil, fmt.Errorf("spec.namespaces names the namespace %s; a scope outside the namespace %s reaches only its own namespace", namespace, PlatformNamespace)
		}
	}
	return []string{s.Namespace}, nil
}

// KillState gives the time of the scope's last kill, zero when it was never killed, whether
// it is killed now, and whether its kill request cannot be read. A kill holds until
// spec.rearmAfter, set later than the kill, has passed. A request that cannot be read is a
// kill that is never re-armed: it keeps the recorded kill while that holds, else it is a kill
// at now, so an older kill never returns as a time a later run is made after.
func KillState(s *v1alpha1.TestScope, now time.Time) (at time.Time, killed, unreadable bool) {
	if s.Status.KilledAt != nil {
		at = s.Status.KilledAt.Time
	}
	rearm := s.Spec.RearmAfter
	holds := func() bool { return rearm == nil || !rearm.After(at) || now.Before(rearm.Time) }
	if text, ok := s.Annotations[v1alpha1.AnnotationKillRequestedAt]; ok {
		requested, err := time.Parse(time.RFC3339, strings.TrimSpace(text))
		if err != nil {
			if at.IsZero() || !holds() {
				at = now
			}
			return at, true, true
		}
		if requested.After(at) {
			at = requested
		}
	}
	if at.IsZero() {
		return at, false, false
	}
	return at, holds(), false
}

// killReaches says whether the scope's kill stops a run: every unfinished run while the
// scope is killed, whenever it was made; once the scope is re-armed, a run made before the
// re-arm, never one made after it.
func killReaches(s *v1alpha1.TestScope, run *v1alpha1.MachineRun, now time.Time) bool {
	at, killed, _ := KillState(s, now)
	switch {
	case killed:
		return true
	case at.IsZero():
		return false
	}
	return run.CreationTimestamp.Before(s.Spec.RearmAfter)
}

// testScopeOf reads a TestScope; nil when it does not exist.
func testScopeOf(ctx context.Context, c client.Reader, namespace, name string) (*v1alpha1.TestScope, error) {
	u := newObject(v1alpha1.TestScopeKind)
	if err := c.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, u); err != nil {
		return nil, client.IgnoreNotFound(err)
	}
	return v1alpha1.TestScopeFromUnstructured(u)
}

// testSelected are the machines a TestScope selects that a test can reach, keyed
// <namespace>/<name>. An empty selector selects nothing, and the cluster's own nodes are
// never selected, whatever the selector says.
func testSelected(ctx context.Context, c client.Reader, s *v1alpha1.TestScope) (map[string]bool, error) {
	out := map[string]bool{}
	if len(s.Spec.MachineSelector.MatchLabels) == 0 && len(s.Spec.MachineSelector.MatchExpressions) == 0 {
		return out, nil
	}
	sel, err := metav1.LabelSelectorAsSelector(&s.Spec.MachineSelector)
	if err != nil {
		return nil, err
	}
	namespaces, err := testNamespaces(s)
	if err != nil {
		return nil, err
	}
	for _, namespace := range namespaces {
		items, err := listOf(ctx, c, v1alpha1.MachineKind, namespace, client.MatchingLabelsSelector{Selector: sel})
		if err != nil {
			return nil, err
		}
		for i := range items {
			m, err := v1alpha1.MachineFromUnstructured(&items[i])
			if err != nil || m.Labels[v1alpha1.LabelClass] == v1alpha1.ClassNode || !SSHEligible(&items[i], m, false) {
				continue
			}
			out[m.Namespace+"/"+m.Name] = true
		}
	}
	return out, nil
}

// TestRunReconciler carries the MachineRuns of kind test: it checks the run against its
// TestScope, freezes the targets the scope selects, holds the run until an approver other
// than the requester approves it, starts one Job per target while the window is open with an
// egress policy that reaches the target's address on the scope's ports only, and stops every
// unfinished run of a scope at once when the scope is killed.
type TestRunReconciler struct {
	*RunReconciler
}

// SetupWithManager registers the reconciler: runs, their Jobs, the windows of their scopes
// and the scopes, so a kill reaches every run of the scope at once.
func (r *TestRunReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).Named("machine-test-run").
		For(newObject(v1alpha1.MachineRunKind), builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		Watches(&batchv1.Job{}, handler.EnqueueRequestsFromMapFunc(JobRun)).
		Watches(newObject(v1alpha1.MaintenanceWindowKind), handler.EnqueueRequestsFromMapFunc(r.windowRuns)).
		Watches(newObject(v1alpha1.TestScopeKind), handler.EnqueueRequestsFromMapFunc(r.scopeRuns)).
		Complete(r)
}

// windowRuns are the unfinished test runs of the scopes that use a window.
func (r *TestRunReconciler) windowRuns(ctx context.Context, o client.Object) []reconcile.Request {
	return r.testRuns(ctx, o.GetNamespace(), windowScopes(ctx, r.Client, o))
}

// windowScopes are the names of the TestScopes that use a window, in its namespace.
func windowScopes(ctx context.Context, c client.Reader, o client.Object) map[string]bool {
	scopes := map[string]bool{}
	items, err := listOf(ctx, c, v1alpha1.TestScopeKind, o.GetNamespace())
	if err != nil {
		return scopes
	}
	for i := range items {
		s, err := v1alpha1.TestScopeFromUnstructured(&items[i])
		if err == nil && s.Spec.WindowRef.Name == o.GetName() {
			scopes[s.Name] = true
		}
	}
	return scopes
}

// scopeRuns are the unfinished test runs of a scope.
func (r *TestRunReconciler) scopeRuns(ctx context.Context, o client.Object) []reconcile.Request {
	return r.testRuns(ctx, o.GetNamespace(), map[string]bool{o.GetName(): true})
}

func (r *TestRunReconciler) testRuns(ctx context.Context, namespace string, scopes map[string]bool) []reconcile.Request {
	items, err := listOf(ctx, r.Client, v1alpha1.MachineRunKind, namespace)
	if err != nil {
		return nil
	}
	var out []reconcile.Request
	for i := range items {
		run, err := v1alpha1.MachineRunFromUnstructured(&items[i])
		if err == nil && run.Spec.Kind == v1alpha1.RunKindTest && scopes[run.Spec.PolicyRef.Name] && !testFinal(run.Status.Phase) {
			out = append(out, reconcile.Request{NamespacedName: types.NamespacedName{Namespace: run.Namespace, Name: run.Name}})
		}
	}
	return out
}

// scopeAndWindow reads the run's scope and window. why names what makes the run unable to
// start targets, empty when nothing does; killAt is the time of the scope's last kill.
func (r *TestRunReconciler) scopeAndWindow(ctx context.Context, run *v1alpha1.MachineRun, now time.Time) (s *v1alpha1.TestScope, w *v1alpha1.MaintenanceWindow, why string, killAt time.Time, err error) {
	if run.Spec.PolicyRef.Kind == v1alpha1.TestScopeKind.Kind {
		if s, err = testScopeOf(ctx, r.Client, run.Namespace, run.Spec.PolicyRef.Name); err != nil {
			return nil, nil, MessageScopeMissing, killAt, err
		}
	}
	if s == nil {
		return nil, nil, MessageScopeMissing, killAt, nil
	}
	w, why, killAt, err = testScopeState(ctx, r.Client, r.Settings.TestingEnabled, s, now)
	return s, w, why, killAt, err
}

// testScopeState says what makes a scope unable to start targets, empty when nothing does,
// checked in this order: testing off, the scope disabled, killed, expired, invalid, its
// window missing, its window invalid. w is the scope's window once it is read; killAt is the
// time of the scope's last kill.
func testScopeState(ctx context.Context, c client.Reader, testing bool, s *v1alpha1.TestScope, now time.Time) (w *v1alpha1.MaintenanceWindow, why string, killAt time.Time, err error) {
	killAt, killed, _ := KillState(s, now)
	switch {
	case !testing:
		return nil, MessageTestingDisabled, killAt, nil
	case !s.Spec.Enabled:
		return nil, MessageScopeDisabled, killAt, nil
	case killed:
		return nil, MessageScopeKilled, killAt, nil
	case !now.Before(s.Spec.ExpiresAt.Time):
		return nil, MessageScopeExpired, killAt, nil
	case CheckTestScope(s) != nil:
		return nil, MessageScopeInvalid, killAt, nil
	}
	if w, err = windowOf(ctx, c, s.Namespace, s.Spec.WindowRef.Name); err != nil || w == nil {
		return nil, MessagePatchWindowMissing, killAt, err
	}
	if _, rerr := readWindow(w); rerr != nil {
		return w, MessagePatchWindowInvalid, killAt, nil
	}
	return w, "", killAt, nil
}

// freezeTest fixes the targets of a run once: every machine the scope selects when
// spec.targets is empty, else each named machine, refused when the scope does not select it.
func (r *TestRunReconciler) freezeTest(ctx context.Context, run *v1alpha1.MachineRun, s *v1alpha1.TestScope, at metav1.Time) ([]v1alpha1.RunTarget, error) {
	in, err := testSelected(ctx, r.Client, s)
	if err != nil {
		return nil, err
	}
	targets := []v1alpha1.RunTarget{}
	if len(run.Spec.Targets) == 0 {
		keys := make([]string, 0, len(in))
		for k := range in {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			targets = append(targets, v1alpha1.RunTarget{Machine: k})
		}
		return targets, nil
	}
	for _, k := range run.Spec.Targets {
		t := v1alpha1.RunTarget{Machine: k}
		if !in[k] {
			t.Outcome, t.Message, t.FinishedAt = string(runresult.Refused), MessageOutsidePolicy, &at
		}
		targets = append(targets, t)
	}
	return targets, nil
}

// Reconcile moves one test run on.
func (r *TestRunReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	u := newObject(v1alpha1.MachineRunKind)
	if err := r.Client.Get(ctx, req.NamespacedName, u); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	run, err := v1alpha1.MachineRunFromUnstructured(u)
	if err != nil || run.Spec.Kind != v1alpha1.RunKindTest {
		return ctrl.Result{}, err
	}
	now := r.now()
	if testFinal(run.Status.Phase) {
		due := now
		if run.Status.FinishedAt != nil {
			due = run.Status.FinishedAt.Add(r.Settings.Retention)
		}
		if now.Before(due) {
			return ctrl.Result{RequeueAfter: due.Sub(now)}, nil
		}
		uid := u.GetUID()
		return ctrl.Result{}, client.IgnoreNotFound(r.Client.Delete(ctx, u, client.Preconditions{UID: &uid}))
	}
	at := metav1.NewTime(now.UTC().Truncate(time.Second))
	before, err := json.Marshal(run.Status)
	if err != nil {
		return ctrl.Result{}, err
	}
	s, w, why, killAt, err := r.scopeAndWindow(ctx, run, now)
	if err != nil {
		return ctrl.Result{}, err
	}
	if s != nil && killReaches(s, run, now) {
		// The scope is killed, or was killed before a re-arm the run was made before: its Jobs
		// and their policies go now, and what had not finished ends Killed.
		if err := r.kill(ctx, run, s, at); err != nil {
			return ctrl.Result{}, err
		}
		return r.writeStatus(ctx, run, before, s, nil, why, killAt, at, -1, now)
	}
	if why != "" && run.Status.StartedAt == nil && !run.Spec.CancelRequested {
		// Refused before it tested anything: Failed with the reason, never Succeeded with no
		// targets.
		if run.Status.Phase == "" {
			run.Status.Targets = specTargets(run)
		}
		// A Job made in a pass whose status write failed is not recorded: it goes too.
		if err := r.stopJobs(ctx, run); err != nil {
			return ctrl.Result{}, err
		}
		for i := range run.Status.Targets {
			if t := &run.Status.Targets[i]; t.Outcome == "" {
				t.Outcome, t.Message, t.FinishedAt = string(runresult.Refused), why, &at
			}
		}
		_, run.Status.Counts = Summary(run.Status.Targets)
		run.Status.Phase, run.Status.Message, run.Status.FinishedAt = v1alpha1.RunFailed, why, &at
		return r.writeStatus(ctx, run, before, s, nil, why, killAt, at, -1, now)
	}
	// resolved is how many machines the scope selected for the run when its targets were
	// fixed in this pass, 0 when it selected none; -1 when they were fixed before or the
	// scope did not resolve them.
	resolved := int32(-1)
	switch {
	case run.Status.Phase == "" && why != "":
		// A cancelled run the scope refuses resolves nothing: its named targets end Cancelled.
		run.Status.Targets, run.Status.Phase = specTargets(run), v1alpha1.RunPending
	case run.Status.Phase == "":
		if run.Status.Targets, err = r.freezeTest(ctx, run, s, at); err != nil {
			return ctrl.Result{}, err
		}
		run.Status.Phase, resolved = v1alpha1.RunPending, 0
		for _, t := range run.Status.Targets {
			if t.Outcome == "" {
				resolved++
			}
		}
	}
	approved := why == "" && Approved(run, &v1alpha1.ApprovalRule{Required: true, Approvers: s.Spec.Approvers})
	open := why == "" && IsOpen(w, now)
	var waiting, running []string
	// holdErr: the machines under migration are not known, so nothing more starts; what the
	// pass collected is still written, and the reconcile then fails on it.
	var holdErr error
	for i := range run.Status.Targets {
		t := &run.Status.Targets[i]
		switch {
		case t.Outcome != "":
		case t.JobName != "":
			if _, err := r.collect(ctx, run, t, at); err != nil {
				return ctrl.Result{}, err
			}
			if t.Outcome == "" {
				running = append(running, t.Machine)
			}
		case run.Spec.CancelRequested:
			t.Outcome, t.Message, t.FinishedAt = string(runresult.Cancelled), MessagePatchCancelled, &at
		case why != "":
			t.Outcome, t.Message, t.FinishedAt = string(runresult.Refused), why, &at
		case !open && run.Status.StartedAt != nil:
			t.Outcome, t.Message, t.FinishedAt = string(runresult.WindowClosed), MessagePatchWindowClosed, &at
		case approved && open && holdErr == nil:
			err := r.startTest(ctx, run, s, t, at, now)
			switch {
			case errors.Is(err, ErrMigrationHoldNotSynced):
				holdErr = err
				waiting = append(waiting, t.Machine)
			case err != nil:
				return ctrl.Result{}, err
			case t.JobName != "":
				running = append(running, t.Machine)
				if run.Status.StartedAt == nil {
					run.Status.StartedAt = &at
				}
			}
		default:
			waiting = append(waiting, t.Machine)
		}
	}
	switch {
	case len(running) == 0 && len(waiting) == 0:
		// The run ends: a Job a failed status write left unrecorded goes with it.
		if err := r.stopJobs(ctx, run); err != nil {
			return ctrl.Result{}, err
		}
		var phase string
		phase, run.Status.Counts = Summary(run.Status.Targets)
		if run.Spec.CancelRequested {
			phase = v1alpha1.RunCancelled
		}
		run.Status.Phase, run.Status.FinishedAt = phase, &at
	case run.Status.StartedAt != nil:
		run.Status.Phase = v1alpha1.RunRunning
	case !approved:
		run.Status.Phase = v1alpha1.RunAwaitingApproval
	default:
		run.Status.Phase = v1alpha1.RunPending
	}
	res, err := r.writeStatus(ctx, run, before, s, w, why, killAt, at, resolved, now)
	if err != nil || holdErr == nil {
		return res, err
	}
	return ctrl.Result{}, holdErr
}

// specTargets are the targets a run names, none of them started.
func specTargets(run *v1alpha1.MachineRun) []v1alpha1.RunTarget {
	targets := []v1alpha1.RunTarget{}
	for _, k := range run.Spec.Targets {
		targets = append(targets, v1alpha1.RunTarget{Machine: k})
	}
	return targets
}

// kill stops a run its scope killed: the Job of each unfinished target is deleted, by the
// name the run gives it, with its egress policy, and the run ends Killed. A run whose targets
// are not fixed yet takes those it names, or, naming none, the machines a valid scope selects,
// so a Job a pass whose status write failed made goes too. A Job another run made is never
// touched.
func (r *TestRunReconciler) kill(ctx context.Context, run *v1alpha1.MachineRun, s *v1alpha1.TestScope, at metav1.Time) error {
	var unread error
	if run.Status.Phase == "" {
		run.Status.Targets = specTargets(run)
		if len(run.Spec.Targets) == 0 && CheckTestScope(s) == nil {
			run.Status.Targets, unread = r.freezeTest(ctx, run, s, at)
		}
	}
	if err := r.stopJobs(ctx, run); err != nil {
		return err
	}
	if unread != nil {
		// The Jobs found are gone; the kill is tried again until the machines are read.
		return unread
	}
	for i := range run.Status.Targets {
		if t := &run.Status.Targets[i]; t.Outcome == "" {
			t.Outcome, t.Message, t.FinishedAt = string(runresult.Killed), MessageKilled, &at
		}
	}
	_, run.Status.Counts = Summary(run.Status.Targets)
	run.Status.Phase, run.Status.Message, run.Status.FinishedAt = v1alpha1.RunKilled, MessageKilled, &at
	return nil
}

// stopJobs deletes, each with its egress policy, the Job of every unfinished target by the
// name the run gives it, also one whose start the status does not yet record because its
// write failed, and every other Job the run made that is not the recorded Job of a finished
// target.
func (r *TestRunReconciler) stopJobs(ctx context.Context, run *v1alpha1.MachineRun) error {
	key := run.Namespace + "/" + run.Name
	kept, names := map[string]bool{}, map[string]bool{}
	for _, t := range run.Status.Targets {
		switch {
		case t.Outcome == "":
			names[JobName(key, t.Machine)] = true
			if t.JobName != "" {
				names[t.JobName] = true
			}
		case t.JobName != "":
			kept[t.JobName] = true
		}
	}
	jobs := &batchv1.JobList{}
	if err := r.Reader.List(ctx, jobs, client.InNamespace(r.Settings.JobNamespace), client.MatchingLabels{LabelManagedBy: ManagedBy}); err != nil {
		return fmt.Errorf("list the Jobs of the run %s: %w", key, err)
	}
	for _, j := range jobs.Items {
		if j.Annotations[AnnotationRun] == key && !kept[j.Name] {
			names[j.Name] = true
		}
	}
	for _, name := range slices.Sorted(maps.Keys(names)) {
		if err := r.stopJob(ctx, run, name); err != nil {
			return err
		}
	}
	return nil
}

// stopJob deletes the run's Job of one target and its egress policy.
func (r *TestRunReconciler) stopJob(ctx context.Context, run *v1alpha1.MachineRun, name string) error {
	job := &batchv1.Job{}
	err := r.Reader.Get(ctx, types.NamespacedName{Namespace: r.Settings.JobNamespace, Name: name}, job)
	switch {
	case apierrors.IsNotFound(err):
	case err != nil:
		return err
	case job.Annotations[AnnotationRun] != run.Namespace+"/"+run.Name:
		return nil
	default:
		uid, background := job.UID, metav1.DeletePropagationBackground
		if err := r.remove(ctx, job, client.Preconditions{UID: &uid}, client.PropagationPolicy(background)); err != nil {
			return fmt.Errorf("delete Job %s/%s: %w", job.Namespace, job.Name, err)
		}
	}
	return r.deleteEgress(ctx, name)
}

// startTest makes the test Job of one target with its egress policy, or refuses the target.
func (r *TestRunReconciler) startTest(ctx context.Context, run *v1alpha1.MachineRun, s *v1alpha1.TestScope, t *v1alpha1.RunTarget, at metav1.Time, now time.Time) error {
	refuse := func(msg string) { t.Outcome, t.Message, t.FinishedAt = string(runresult.Refused), msg, &at }
	m, u, err := r.machine(ctx, t.Machine)
	switch {
	case err != nil:
		return err
	case m == nil || m.Labels[v1alpha1.LabelClass] == v1alpha1.ClassNode || !SSHEligible(u, m, false):
		refuse(MessageNotEligible)
		return nil
	case !OSKnown(m):
		refuse(MessageTestOSUnknown)
		return nil
	case addressMessage(m.Status.PrimaryAddress) != "":
		refuse(addressMessage(m.Status.PrimaryAddress))
		return nil
	}
	if stop, err := r.migrating(m, t, at); stop {
		return err
	}
	ports, perr := testPorts(s)
	rate, rerr := testRate(s)
	limit, derr := testDuration(s)
	if err := errors.Join(perr, rerr, derr); err != nil {
		refuse(MessageScopeInvalid)
		return nil
	}
	job := r.Settings.SSHJob(run, m, []Task{{Name: runner.TaskTest, Args: r.Settings.TestArgs(run, m, s.Spec.Profiles, ports, rate)}})
	withoutIdentity(job)
	// The Job ends at the scope's longest run, and never after the scope expires.
	if left := s.Spec.ExpiresAt.Sub(now); left < limit {
		limit = left
	}
	deadline := max(int64(math.Ceil(limit.Seconds())), 1)
	job.Spec.ActiveDeadlineSeconds = &deadline
	egress, err := r.Settings.TestEgress(job.Name, m.Status.PrimaryAddress, ports)
	if err != nil {
		refuse(MessageScopeInvalid)
		return nil
	}
	_, holder, err := r.startWithEgress(ctx, m, t, job, egress, at)
	switch {
	case err != nil:
		return err
	case holder != nil:
		refuse(MessageMachineBusy + ": the Job is held by the run " + holder.Annotations[AnnotationRun])
	}
	return nil
}

// TestArgs are the arguments of the runner for the task test: the target's address reached
// from the Job's Pod, the profiles, the ports and the rate, and no SSH identity.
func (s Settings) TestArgs(run *v1alpha1.MachineRun, m *v1alpha1.Machine, profiles []string, ports []int32, rate int32) []string {
	args := s.TaskArgs(runner.TaskTest, run, m, "", nil)
	for i, a := range args {
		if a == "--mode="+runner.ModeNode {
			args[i] = "--mode=" + runner.ModeSSH
		}
	}
	text := make([]string, 0, len(ports))
	for _, p := range ports {
		text = append(text, strconv.Itoa(int(p)))
	}
	return append(args, "--test-profile="+strings.Join(profiles, ","), "--ports="+strings.Join(text, ","),
		"--requests-per-second="+strconv.Itoa(int(rate)))
}

// withoutIdentity removes the OpenBao token from a Job.
func withoutIdentity(job *batchv1.Job) {
	pod := &job.Spec.Template.Spec
	pod.Volumes = slices.DeleteFunc(pod.Volumes, func(v corev1.Volume) bool { return v.Name == identityVolume })
	for i := range pod.Containers {
		c := &pod.Containers[i]
		c.VolumeMounts = slices.DeleteFunc(c.VolumeMounts, func(v corev1.VolumeMount) bool { return v.Name == identityVolume })
	}
}

// writeStatus writes the scope's status, then the run's, each only when it changed, and
// says when to look again: after the retention once final, else at the window's next change
// or the scope's expiry, whichever is first.
func (r *TestRunReconciler) writeStatus(ctx context.Context, run *v1alpha1.MachineRun, before []byte, s *v1alpha1.TestScope, w *v1alpha1.MaintenanceWindow, why string, killAt time.Time, at metav1.Time, resolved int32, now time.Time) (ctrl.Result, error) {
	if s != nil {
		if err := r.writeScope(ctx, s, why, killAt, at, resolved); err != nil {
			return ctrl.Result{}, err
		}
	}
	after, err := json.Marshal(run.Status)
	if err != nil {
		return ctrl.Result{}, err
	}
	if string(after) != string(before) {
		out, err := v1alpha1.MachineRunToUnstructured(run)
		if err != nil {
			return ctrl.Result{}, err
		}
		if err := r.Client.Status().Update(ctx, out); err != nil {
			return ctrl.Result{}, err
		}
	}
	if testFinal(run.Status.Phase) {
		return ctrl.Result{RequeueAfter: max(r.Settings.Retention, time.Second)}, nil
	}
	var next time.Duration
	if w != nil {
		next = untilChange(w, now)
	}
	if s != nil {
		if left := s.Spec.ExpiresAt.Sub(now); left > 0 && (next == 0 || left < next) {
			next = left
		}
	}
	return ctrl.Result{RequeueAfter: next}, nil
}

// writeScope records on the scope its last kill, how many machines it resolved for a run
// whose targets were fixed now, and whether it lets runs start.
func (r *RunReconciler) writeScope(ctx context.Context, s *v1alpha1.TestScope, why string, killAt time.Time, at metav1.Time, resolved int32) error {
	before, err := json.Marshal(s.Status)
	if err != nil {
		return err
	}
	if !killAt.IsZero() && (s.Status.KilledAt == nil || killAt.After(s.Status.KilledAt.Time)) {
		killed := metav1.NewTime(killAt.UTC().Truncate(time.Second))
		s.Status.KilledAt = &killed
	}
	if resolved >= 0 {
		s.Status.ResolvedTargets = resolved
	}
	ready := metav1.Condition{Type: ConditionReady, Status: metav1.ConditionTrue, Reason: scopeReasons[""],
		Message: "the scope lets runs start", ObservedGeneration: s.Generation, LastTransitionTime: at}
	if why != "" {
		ready.Status, ready.Reason, ready.Message = metav1.ConditionFalse, scopeReasons[why], why
	}
	if _, _, unreadable := KillState(s, at.Time); unreadable {
		ready.Message += "; the annotation " + v1alpha1.AnnotationKillRequestedAt + " cannot be read, so the scope stays killed"
	}
	meta.SetStatusCondition(&s.Status.Conditions, ready)
	after, err := json.Marshal(s.Status)
	if err != nil || string(after) == string(before) {
		return err
	}
	out, err := v1alpha1.TestScopeToUnstructured(s)
	if err != nil {
		return err
	}
	return r.Client.Status().Update(ctx, out)
}

// TestScopeReconciler keeps the status of every TestScope true without a run: it sets Ready
// when the scope is enabled, disabled, killed, re-armed, expires, or its window changes. A
// kill stands in status.killedAt, written by the kill route; one asked by the annotation is
// recorded there too, so it holds until the scope is re-armed also once the annotation is
// removed.
type TestScopeReconciler struct {
	*RunReconciler
}

// scopeChanged wakes the scope controller on a change of a scope's spec, of its annotations
// or of the time of its kill, which the kill route writes to the status. The controller's own
// writes of the rest of the status do not wake it.
var scopeChanged = predicate.Or(predicate.GenerationChangedPredicate{}, predicate.AnnotationChangedPredicate{},
	predicate.Funcs{UpdateFunc: func(e event.UpdateEvent) bool { return killedAt(e.ObjectOld) != killedAt(e.ObjectNew) }})

// killedAt is the text of status.killedAt of a watched scope, empty when there is none.
func killedAt(o client.Object) string {
	u, ok := o.(*unstructured.Unstructured)
	if !ok {
		return ""
	}
	at, _, _ := unstructured.NestedString(u.Object, "status", "killedAt")
	return at
}

// SetupWithManager registers the reconciler: scopes, on a change of their spec, their
// annotations or the time of their kill, and the windows they use.
func (r *TestScopeReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).Named("machine-test-scope").
		For(newObject(v1alpha1.TestScopeKind), builder.WithPredicates(scopeChanged)).
		Watches(newObject(v1alpha1.MaintenanceWindowKind), handler.EnqueueRequestsFromMapFunc(r.windowScopes)).
		Complete(r)
}

// windowScopes are the scopes that use a window.
func (r *TestScopeReconciler) windowScopes(ctx context.Context, o client.Object) []reconcile.Request {
	var out []reconcile.Request
	for name := range windowScopes(ctx, r.Client, o) {
		out = append(out, reconcile.Request{NamespacedName: types.NamespacedName{Namespace: o.GetNamespace(), Name: name}})
	}
	return out
}

// Reconcile writes the kill and the condition Ready of one scope, and looks again when the
// scope expires or its re-arm time passes, whichever is first.
func (r *TestScopeReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	s, err := testScopeOf(ctx, r.Client, req.Namespace, req.Name)
	if err != nil || s == nil {
		return ctrl.Result{}, err
	}
	now := r.now()
	_, why, killAt, err := testScopeState(ctx, r.Client, r.Settings.TestingEnabled, s, now)
	if err != nil {
		return ctrl.Result{}, err
	}
	if err := r.writeScope(ctx, s, why, killAt, metav1.NewTime(now.UTC().Truncate(time.Second)), -1); err != nil {
		return ctrl.Result{}, err
	}
	var next time.Duration
	for _, t := range []*metav1.Time{&s.Spec.ExpiresAt, s.Spec.RearmAfter} {
		if t == nil {
			continue
		}
		if left := t.Sub(now); left > 0 && (next == 0 || left < next) {
			next = left
		}
	}
	return ctrl.Result{RequeueAfter: next}, nil
}
