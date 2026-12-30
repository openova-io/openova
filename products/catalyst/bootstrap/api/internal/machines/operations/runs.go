package operations

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"reflect"
	"slices"
	"sort"
	"strings"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/machines/apis/v1alpha1"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/machines/runner"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/machines/runresult"
)

// Messages the run reconciler writes into status.targets[].message.
const (
	MessageOutsidePolicy    = "outside-policy"
	MessageNotStarted       = "not-started"
	MessageNotEligible      = "not-eligible"
	MessageBaselineNotFound = "baseline-not-found"
	MessageDeadline         = "deadline-exceeded"
	MessageNoMarker         = "completion-marker-missing"
	MessageNoSBOM           = "no-sbom-in-result"
	MessageNoResultsFile    = "no-results-file-in-result"
	MessageResultsInvalid   = "results-file-invalid"
	MessageSSHNotConfigured = "ssh-not-configured"
	MessageNotAnAddress     = "primary-address-not-an-ip"
	// MessageRemoteManagementScan: a machine reached over HTTPS remote management is
	// served facts and patches only, so a scan refuses it.
	MessageRemoteManagementScan = "remote-management-facts-and-patch-only"
	maxMessage                  = 1024
)

// ReasonOSUnknown names why a scan target waits: the operating system of its machine is
// not known yet. A scan passes the family and the version to the runner, so it does not
// start with them empty; it waits until the facts run has written status.os (see
// MachineStatus.OS). The wait is bounded by OSWaitLimit after the run's start, because
// the scheduler creates the next run whether or not this one is open.
const (
	ReasonOSUnknown     = "OSUnknown"
	MessageOSUnknown    = ReasonOSUnknown + ": the operating system of the machine is not known yet; the scan waits until the facts run has written it"
	MessageOSNeverKnown = ReasonOSUnknown + ": the operating system of the machine was not known within an hour of the run's start; the scan did not start"
	OSWaitInterval      = time.Minute
	OSWaitLimit         = time.Hour
)

// OSKnown reports whether the Machine's status.os carries both a family and a version.
func OSKnown(m *v1alpha1.Machine) bool {
	return m.Status.OS != nil && m.Status.OS.Family != "" && m.Status.OS.Version != ""
}

// RunReconciler brings one MachineRun to its end. It starts one runner Job per target,
// at most spec.maxParallel of the policy at a time, reads the result document of every
// finished Job, writes the hardening report and Machine.status.sbom, and deletes the run
// when it has been finished for Settings.Retention. When the policy has the profile
// vulnerability, the run ends with one match Job over the bills of materials of its
// targets, and the vulnerability reports follow from it. A rematch run starts no Job on a
// machine: it has the match Job only. The Jobs themselves write no object.
type RunReconciler struct {
	Client   client.Client
	Reader   client.Reader // reads Jobs and their Pods from the API server, not from a cache
	Store    Store
	Settings Settings
	Now      func() time.Time
	Eraser   Eraser // erases the one-time credential of an enrol run once the run has ended
}

// SetupWithManager registers the controller: one reconcile when a MachineRun is created,
// one for every event of a runner Job, and one at each time the reconcile asked for.
func (r *RunReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		Named("machine-run").
		For(newObject(v1alpha1.MachineRunKind), builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		Watches(&batchv1.Job{}, handler.EnqueueRequestsFromMapFunc(JobRun)).
		Complete(r)
}

// JobRun maps a runner Job to its MachineRun, named by the annotation machines.openova.io/run.
func JobRun(_ context.Context, o client.Object) []reconcile.Request {
	ns, name, ok := strings.Cut(o.GetAnnotations()[AnnotationRun], "/")
	if !ok {
		return nil
	}
	return []reconcile.Request{{NamespacedName: types.NamespacedName{Namespace: ns, Name: name}}}
}

// Offset is the stable start offset of one target inside the jitter of its policy: the
// first eight bytes of the SHA-256 of the target, <namespace>/<name>, modulo the jitter
// in seconds.
func Offset(target string, jitter time.Duration) time.Duration {
	seconds := uint64(jitter / time.Second) // #nosec G115 -- PlanOf refuses a negative jitter
	if seconds == 0 {
		return 0
	}
	sum := sha256.Sum256([]byte(target))
	return time.Duration(binary.BigEndian.Uint64(sum[:8])%seconds) * time.Second // #nosec G115 -- less than the jitter
}

// Quarantined reports whether a Machine carries the condition Quarantined with status True.
func Quarantined(u *unstructured.Unstructured) bool {
	conditions, _, _ := unstructured.NestedSlice(u.Object, "status", "conditions")
	for _, c := range conditions {
		if m, ok := c.(map[string]interface{}); ok && m["type"] == "Quarantined" && m["status"] == "True" {
			return true
		}
	}
	return false
}

// Eligible reports whether a run may start a Job for a Machine: class node, phase Active
// and not quarantined.
func Eligible(u *unstructured.Unstructured, m *v1alpha1.Machine) bool {
	return m.Spec.Class == v1alpha1.ClassNode && m.Status.Phase == v1alpha1.PhaseActive && !Quarantined(u)
}

// SSHEligible reports whether a facts run may reach a Machine over SSH: class
// virtual-machine or host, phase Active, a primary address, and a namespace whose SSH
// principal is not the service account of the node runs. A quarantined Machine is
// eligible only when clearable: its identity quarantine may be cleared by the run.
func SSHEligible(u *unstructured.Unstructured, m *v1alpha1.Machine, clearable bool) bool {
	return (m.Spec.Class == v1alpha1.ClassVirtualMachine || m.Spec.Class == v1alpha1.ClassHost) &&
		m.Status.Phase == v1alpha1.PhaseActive && m.Status.PrimaryAddress != "" &&
		SSHServiceAccount(m.Namespace) != NodeServiceAccount && (!Quarantined(u) || clearable)
}

// eligible applies the eligibility of the run's kind: SSHEligible for a facts run,
// Eligible or SSHEligible without clearing for a scan run, SSHEligible without clearing
// and not Enrolled for an enrol run, Eligible for every other.
func (r *RunReconciler) eligible(ctx context.Context, kind string, u *unstructured.Unstructured, m *v1alpha1.Machine) (bool, error) {
	if kind == v1alpha1.RunKindScan {
		return Eligible(u, m) || SSHEligible(u, m, false), nil
	}
	if kind == v1alpha1.RunKindEnrol {
		return SSHEligible(u, m, false) && !Enrolled(m), nil
	}
	if kind != v1alpha1.RunKindFacts {
		return Eligible(u, m), nil
	}
	clearable := false
	if Quarantined(u) {
		var err error
		if clearable, err = r.clearable(ctx, m); err != nil {
			return false, err
		}
	}
	return SSHEligible(u, m, clearable), nil
}

func succeeded(o runresult.Outcome) bool { return o == runresult.Succeeded || o == runresult.NoChange }

// Summary gives the phase of a run whose targets have all finished, and the number of
// targets per outcome: Succeeded when none failed, Failed when none succeeded,
// PartiallyFailed otherwise.
func Summary(targets []v1alpha1.RunTarget) (string, map[string]int32) {
	counts := map[string]int32{}
	good, bad := 0, 0
	for _, t := range targets {
		counts[t.Outcome]++
		if succeeded(runresult.Outcome(t.Outcome)) {
			good++
		} else {
			bad++
		}
	}
	switch {
	case bad == 0:
		return v1alpha1.RunSucceeded, counts
	case good == 0:
		return v1alpha1.RunFailed, counts
	}
	return v1alpha1.RunPartiallyFailed, counts
}

func final(phase string) bool {
	return phase == v1alpha1.RunSucceeded || phase == v1alpha1.RunPartiallyFailed || phase == v1alpha1.RunFailed
}

// Reconcile moves one MachineRun one step forward.
func (r *RunReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	u := newObject(v1alpha1.MachineRunKind)
	if err := r.Client.Get(ctx, req.NamespacedName, u); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	run, err := v1alpha1.MachineRunFromUnstructured(u)
	if err != nil {
		return ctrl.Result{}, err
	}
	if run.Spec.Kind == v1alpha1.RunKindPatch || run.Spec.Kind == v1alpha1.RunKindTest {
		return ctrl.Result{}, nil // PatchRunReconciler and TestRunReconciler carry those runs
	}
	now := r.now()
	if final(run.Status.Phase) {
		if err := r.eraseCredential(ctx, run); err != nil {
			return ctrl.Result{}, err
		}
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
	policy, plan, outside, err := r.policyOf(ctx, run)
	if err != nil {
		return ctrl.Result{}, err
	}
	stamp := metav1.NewTime(now)
	if run.Status.StartedAt == nil {
		run.Status.StartedAt = &stamp
		if err := r.freeze(ctx, run, policy, plan, outside, stamp); err != nil {
			return ctrl.Result{}, err
		}
	}
	scheduled, _ := time.Parse(time.RFC3339, run.Annotations[v1alpha1.AnnotationScheduledFor])
	dueAt := func(t *v1alpha1.RunTarget) time.Time {
		if scheduled.IsZero() {
			return time.Time{}
		}
		return scheduled.Add(Offset(t.Machine, plan.Jitter))
	}
	running := 0
	var waiting []*v1alpha1.RunTarget
	for i := range run.Status.Targets {
		t := &run.Status.Targets[i]
		switch {
		case t.Outcome != "":
		case t.JobName == "" && outside != "":
			t.Outcome, t.Message, t.FinishedAt = string(runresult.Refused), MessageOutsidePolicy, &stamp
		case run.Spec.Kind == v1alpha1.RunKindRematch:
			// A rematch target starts no Job: it ends with the match.
		case t.JobName == "":
			waiting = append(waiting, t)
		default:
			done, err := r.collect(ctx, run, t, stamp)
			if err != nil {
				return ctrl.Result{}, err
			}
			if !done {
				running++
			}
		}
	}
	sort.SliceStable(waiting, func(i, j int) bool { return dueAt(waiting[i]).Before(dueAt(waiting[j])) })
	var wake time.Time
	// holdErr: the machines under migration are not known, so nothing more starts; what the
	// pass collected is still written, and the reconcile then fails on it.
	var holdErr error
	for _, t := range waiting {
		if at := dueAt(t); at.After(now) {
			wake = at
			break
		}
		if running >= plan.MaxParallel {
			break
		}
		started, err := r.start(ctx, run, policy, t, stamp)
		if errors.Is(err, ErrMigrationHoldNotSynced) {
			holdErr = err
			break
		}
		if err != nil {
			return ctrl.Result{}, err
		}
		if started {
			running++
		}
	}
	nodeWork := false
	for _, t := range run.Status.Targets {
		nodeWork = nodeWork || (t.Outcome == "" && run.Spec.Kind != v1alpha1.RunKindRematch)
	}
	matching := false
	if !final(run.Status.Phase) && outside == "" && !nodeWork && run.Spec.Kind != v1alpha1.RunKindFacts && run.Spec.Kind != v1alpha1.RunKindEnrol && NeedsMatch(policy) {
		done, err := r.match(ctx, run, stamp)
		if err != nil {
			return ctrl.Result{}, err
		}
		matching = !done
	}
	open, begun := 0, run.Status.Match != nil
	for _, t := range run.Status.Targets {
		if t.Outcome == "" {
			open++
		}
		// A target waiting for its machine's OS is looked at again after OSWaitInterval:
		// no event of this run's objects tells when the facts run writes it.
		if t.Outcome == "" && t.JobName == "" && t.Message == MessageOSUnknown {
			if at := now.Add(OSWaitInterval); wake.IsZero() || at.Before(wake) {
				wake = at
			}
		}
		// A facts target waiting for the patch of its machine is looked at again after
		// PatchBusyRetry, as a patch run looks at a busy machine.
		if t.Outcome == "" && t.JobName == "" && strings.HasPrefix(t.Message, MessageMachineBusy) {
			if at := now.Add(PatchBusyRetry); wake.IsZero() || at.Before(wake) {
				wake = at
			}
		}
		begun = begun || t.Outcome != "" || t.JobName != ""
	}
	switch {
	case final(run.Status.Phase):
	case open == 0 && !matching:
		run.Status.Phase, run.Status.Counts = Summary(run.Status.Targets)
		run.Status.FinishedAt = &stamp
	case !begun:
		run.Status.Phase = v1alpha1.RunPending
	default:
		run.Status.Phase = v1alpha1.RunRunning
	}
	obj, err := v1alpha1.MachineRunToUnstructured(run)
	if err != nil {
		return ctrl.Result{}, err
	}
	if !reflect.DeepEqual(obj.Object["status"], u.Object["status"]) {
		if err := r.Client.Status().Update(ctx, obj); err != nil {
			return ctrl.Result{}, fmt.Errorf("update the status of MachineRun %s/%s: %w", run.Namespace, run.Name, err)
		}
	}
	if err := r.eraseCredential(ctx, run); err != nil {
		return ctrl.Result{}, err
	}
	switch {
	case holdErr != nil:
		return ctrl.Result{}, holdErr
	case final(run.Status.Phase):
		return ctrl.Result{RequeueAfter: r.Settings.Retention}, nil
	case !wake.IsZero():
		return ctrl.Result{RequeueAfter: wake.Sub(now)}, nil
	}
	return ctrl.Result{}, nil
}

func (r *RunReconciler) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

// policyOf reads the ScanPolicy of a run. outside is not empty when the run is outside
// its policy: its kind does not fit, the policy is absent, invalid or suspended, or the
// run is a rematch run and the policy has no profile vulnerability.
func (r *RunReconciler) policyOf(ctx context.Context, run *v1alpha1.MachineRun) (p *v1alpha1.ScanPolicy, plan PolicyPlan, outside string, err error) {
	if !slices.Contains([]string{v1alpha1.RunKindScan, v1alpha1.RunKindRematch, v1alpha1.RunKindFacts, v1alpha1.RunKindEnrol}, run.Spec.Kind) || run.Spec.PolicyRef.Kind != v1alpha1.ScanPolicyKind.Kind {
		return nil, plan, "the kind of the run does not fit the kind of its policy", nil
	}
	u := newObject(v1alpha1.ScanPolicyKind)
	if err := r.Client.Get(ctx, types.NamespacedName{Namespace: run.Namespace, Name: run.Spec.PolicyRef.Name}, u); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, plan, "the policy does not exist", nil
		}
		return nil, plan, "", err
	}
	if p, err = v1alpha1.ScanPolicyFromUnstructured(u); err != nil {
		return nil, plan, "", err
	}
	if plan, err = PlanOf(p); err != nil {
		return p, plan, err.Error(), nil
	}
	if p.Spec.Suspended {
		return p, plan, "the policy is suspended", nil
	}
	if run.Spec.Kind == v1alpha1.RunKindRematch && !NeedsMatch(p) {
		return p, plan, "a rematch run needs a policy with the profile vulnerability", nil
	}
	return p, plan, "", nil
}

// freeze writes the targets of a run once: the Machines the policy selects now, or
// spec.targets when every one of them is selected. A run outside its policy gets every
// requested target as Refused and the phase Failed, and starts nothing.
func (r *RunReconciler) freeze(ctx context.Context, run *v1alpha1.MachineRun, policy *v1alpha1.ScanPolicy, plan PolicyPlan, reason string, at metav1.Time) error {
	names, outside := run.Spec.Targets, map[string]bool{}
	if reason != "" {
		ctrl.LoggerFrom(ctx).Info("the run is outside its policy", "reason", reason)
		for _, n := range names {
			outside[n] = true
		}
	} else {
		selector, _ := metav1.LabelSelectorAsSelector(&policy.Spec.MachineSelector)
		selected := map[string]bool{}
		for _, ns := range plan.Namespaces {
			list := &unstructured.UnstructuredList{}
			list.SetGroupVersionKind(v1alpha1.MachineListKind)
			if err := r.Client.List(ctx, list, client.InNamespace(ns), client.MatchingLabelsSelector{Selector: selector}); err != nil {
				return fmt.Errorf("list Machines of %s: %w", ns, err)
			}
			for i := range list.Items {
				m, err := v1alpha1.MachineFromUnstructured(&list.Items[i])
				if err != nil {
					continue
				}
				ok, err := r.eligible(ctx, run.Spec.Kind, &list.Items[i], m)
				if err != nil {
					return err
				}
				if ok {
					selected[m.Namespace+"/"+m.Name] = true
				}
			}
		}
		if len(names) == 0 {
			for n := range selected {
				names = append(names, n)
			}
			sort.Strings(names)
		}
		for _, n := range names {
			if !selected[n] {
				outside[n] = true
			}
		}
	}
	run.Status.Targets = nil
	for _, n := range names {
		t := v1alpha1.RunTarget{Machine: n}
		if len(outside) > 0 {
			t.Outcome, t.Message, t.FinishedAt = string(runresult.Refused), MessageNotStarted, &at
			if outside[n] {
				t.Message = MessageOutsidePolicy
			}
		}
		run.Status.Targets = append(run.Status.Targets, t)
	}
	if reason != "" || len(outside) > 0 {
		_, run.Status.Counts = Summary(run.Status.Targets)
		run.Status.Phase, run.Status.FinishedAt = v1alpha1.RunFailed, &at
	}
	return nil
}

// machine reads one Machine named <namespace>/<name>. A Machine that is gone gives nil.
func (r *RunReconciler) machine(ctx context.Context, target string) (*v1alpha1.Machine, *unstructured.Unstructured, error) {
	ns, name, _ := strings.Cut(target, "/")
	u := newObject(v1alpha1.MachineKind)
	if err := r.Client.Get(ctx, types.NamespacedName{Namespace: ns, Name: name}, u); err != nil {
		return nil, nil, client.IgnoreNotFound(err)
	}
	m, err := v1alpha1.MachineFromUnstructured(u)
	return m, u, err
}

// start creates the Job of one target, or finishes the target when no Job is needed. It
// reports whether a Job now runs.
func (r *RunReconciler) start(ctx context.Context, run *v1alpha1.MachineRun, policy *v1alpha1.ScanPolicy, t *v1alpha1.RunTarget, at metav1.Time) (bool, error) {
	refuse := func(message string) (bool, error) {
		t.Outcome, t.Message, t.FinishedAt = string(runresult.Refused), message, &at
		return false, nil
	}
	m, u, err := r.machine(ctx, t.Machine)
	if err != nil {
		return false, err
	}
	if m == nil {
		return refuse(MessageNotEligible)
	}
	if stop, err := r.migrating(m, t, at); stop {
		return false, err
	}
	if ok, err := r.eligible(ctx, run.Spec.Kind, u, m); err != nil || !ok {
		if err != nil {
			return false, err
		}
		return refuse(MessageNotEligible)
	}
	if run.Spec.Kind == v1alpha1.RunKindFacts {
		if r.Settings.OpenBaoAddress == "" {
			return refuse(MessageSSHNotConfigured)
		}
		busy, err := r.patchBusy(ctx, m)
		if err != nil {
			return false, err
		}
		if t.Message = busy; busy != "" {
			return false, nil
		}
		// The run that may clear an identity quarantine carries no pinned key: the
		// machine may offer new keys, and ApplyIdentity pins them only when a recorded
		// identifier compares equal or the run's spec.targets names the machine.
		clearing, err := r.clearing(ctx, m, at.Time)
		if err != nil {
			return false, err
		}
		args, err := r.Settings.FactsArgs(run, m, clearing)
		if err != nil {
			return false, err
		}
		return r.startSSH(ctx, run, m, t, []Task{{Name: runner.TaskFacts, Args: args}}, at)
	}
	if run.Spec.Kind == v1alpha1.RunKindEnrol {
		if r.Settings.OpenBaoAddress == "" {
			return refuse(MessageSSHNotConfigured)
		}
		args, err := r.Settings.EnrolArgs(run, m)
		if err != nil {
			return false, err
		}
		return r.startSSH(ctx, run, m, t, []Task{{Name: runner.TaskEnrol, Args: args}}, at)
	}
	// A scan of a machine reached over SSH runs its tasks with the arguments of that mode.
	ssh := m.Spec.Class != v1alpha1.ClassNode
	if ssh && r.Settings.OpenBaoAddress == "" {
		return refuse(MessageSSHNotConfigured)
	}
	if ssh && RemoteMode(m) == runner.ModeWinRM {
		return refuse(MessageRemoteManagementScan)
	}
	if !OSKnown(m) {
		if run.Status.StartedAt != nil && !at.Time.Before(run.Status.StartedAt.Add(OSWaitLimit)) {
			return refuse(MessageOSNeverKnown)
		}
		t.Message = MessageOSUnknown
		return false, nil
	}
	if t.Message == MessageOSUnknown {
		t.Message = ""
	}
	taskArgs := func(task, profile string, baseline *v1alpha1.HardeningBaseline) ([]string, error) {
		if ssh {
			return r.Settings.SSHTaskArgs(task, run, m, profile, baseline)
		}
		return r.Settings.TaskArgs(task, run, m, profile, baseline), nil
	}
	var tasks []Task
	for _, profile := range []string{v1alpha1.ProfileInventory, v1alpha1.ProfileHardening} {
		if !slices.Contains(policy.Spec.Profiles, profile) && (profile != v1alpha1.ProfileInventory || !NeedsMatch(policy)) {
			continue
		}
		if profile == v1alpha1.ProfileInventory {
			args, err := taskArgs(runner.TaskInventory, "", nil)
			if err != nil {
				return false, err
			}
			tasks = append(tasks, Task{Name: runner.TaskInventory, Args: args})
			continue
		}
		bu := newObject(v1alpha1.HardeningBaselineKind)
		if err := r.Client.Get(ctx, types.NamespacedName{Namespace: policy.Namespace, Name: policy.Spec.HardeningBaselineRef.Name}, bu); err != nil {
			if apierrors.IsNotFound(err) {
				return refuse(MessageBaselineNotFound)
			}
			return false, err
		}
		baseline, err := v1alpha1.HardeningBaselineFromUnstructured(bu)
		if err != nil {
			return false, err
		}
		if id := ProfileFor(baseline, m); id != "" {
			args, err := taskArgs(runner.TaskHardening, id, baseline)
			if err != nil {
				return false, err
			}
			tasks = append(tasks, Task{Name: runner.TaskHardening, Args: args})
			continue
		}
		res := runner.HardeningResults{ContentRelease: baseline.Spec.Content.Release, Reason: runner.MessageNoProfile}
		if err := r.putReport(ctx, HardeningReport(m, run.Name, res, "", at.Time)); err != nil {
			return false, err
		}
		t.ReportName, t.Message = HardeningReportName(m.Name), runner.TaskHardening+": "+runner.MessageNoProfile
	}
	t.StartedAt = &at
	if len(tasks) == 0 {
		t.Outcome, t.FinishedAt = string(runresult.Succeeded), &at
		return false, nil
	}
	if ssh {
		return r.startSSH(ctx, run, m, t, tasks, at)
	}
	job := r.Settings.NodeJob(run, m, tasks)
	if err := r.Client.Create(ctx, job); err != nil && !apierrors.IsAlreadyExists(err) {
		return false, fmt.Errorf("create Job %s/%s: %w", job.Namespace, job.Name, err)
	}
	t.JobName = job.Name
	return true, nil
}

// patchBusy is the message of a facts target whose machine is reached over HTTPS remote
// management while a patch Job of the machine has not ended, otherwise "". Each run of
// that mode ends by setting a new password on the machine, so a facts run beside the
// patch would cut the patch's session: it waits until the patch Job has ended.
func (r *RunReconciler) patchBusy(ctx context.Context, m *v1alpha1.Machine) (string, error) {
	if RemoteMode(m) != runner.ModeWinRM {
		return "", nil
	}
	job := &batchv1.Job{}
	err := r.Reader.Get(ctx, types.NamespacedName{Namespace: r.Settings.JobNamespace, Name: PatchJobName(m.Namespace + "/" + m.Name)}, job)
	switch {
	case apierrors.IsNotFound(err):
		return "", nil
	case err != nil:
		return "", fmt.Errorf("read the patch Job of %s/%s: %w", m.Namespace, m.Name, err)
	}
	if ended, _ := jobEnded(job); ended {
		return "", nil
	}
	return MessageMachineBusy + ": patched by the run " + job.Annotations[AnnotationRun], nil
}

// startSSH creates the Job of the tasks on one machine reached over SSH, with its
// service account and its egress policy, and reports whether the Job now runs.
func (r *RunReconciler) startSSH(ctx context.Context, run *v1alpha1.MachineRun, m *v1alpha1.Machine, t *v1alpha1.RunTarget, tasks []Task, at metav1.Time) (bool, error) {
	job := r.Settings.SSHJob(run, m, tasks)
	started, holder, err := r.startSSHJob(ctx, m, t, job, at)
	if err == nil && holder != nil {
		return false, fmt.Errorf("create Job %s/%s: it belongs to the run %s", job.Namespace, job.Name, holder.Annotations[AnnotationRun])
	}
	return started, err
}

// startSSHJob creates job, the Job of tasks on one machine reached over SSH, with its
// service account and its egress policy, and reports whether the Job now runs. A Job of
// that name this run made before is taken as its own; one another run made is left alone
// and returned as the holder, with nothing started and no policy of the holder's touched.
func (r *RunReconciler) startSSHJob(ctx context.Context, m *v1alpha1.Machine, t *v1alpha1.RunTarget, job *batchv1.Job, at metav1.Time) (bool, *batchv1.Job, error) {
	egress, err := r.Settings.EgressOn(job.Name, m.Status.PrimaryAddress, RemotePort(job.Labels[labelMode]))
	if err != nil && net.ParseIP(m.Status.PrimaryAddress) == nil {
		t.Outcome, t.Message, t.FinishedAt = string(runresult.Refused), MessageNotAnAddress, &at
		return false, nil, nil
	}
	if err != nil {
		return false, nil, err
	}
	return r.startWithEgress(ctx, m, t, job, egress, at)
}

// startWithEgress creates job with the service account of the machine's namespace and the
// egress policy egress, as startSSHJob says.
func (r *RunReconciler) startWithEgress(ctx context.Context, m *v1alpha1.Machine, t *v1alpha1.RunTarget, job *batchv1.Job, egress *unstructured.Unstructured, at metav1.Time) (bool, *batchv1.Job, error) {
	// The service account takes the pull secrets of mr-node, the account of the
	// other runner Jobs, so the runner image is pulled as theirs is.
	sa := r.Settings.SSHServiceAccountObject(m.Namespace)
	node := &corev1.ServiceAccount{}
	if err := r.Reader.Get(ctx, types.NamespacedName{Namespace: r.Settings.JobNamespace, Name: NodeServiceAccount}, node); err == nil {
		sa.ImagePullSecrets = node.ImagePullSecrets
	} else if !apierrors.IsNotFound(err) {
		return false, nil, err
	}
	// The service account first, the policy second: the Pod never runs without the
	// policy that limits where it may connect. A Job that cannot be made takes the
	// policy this call made with it. The three go through the one create of the runner.
	made := true
	drop := func(cause error) error {
		if !made {
			return cause
		}
		return errors.Join(cause, r.deleteEgress(ctx, job.Name))
	}
	for _, o := range []client.Object{sa, egress, job} {
		err := r.Client.Create(ctx, o)
		switch {
		case err == nil:
		case !apierrors.IsAlreadyExists(err) && o == job:
			return false, nil, drop(fmt.Errorf("create Job %s/%s: %w", job.Namespace, job.Name, err))
		case !apierrors.IsAlreadyExists(err):
			return false, nil, fmt.Errorf("create %T %s/%s: %w", o, o.GetNamespace(), o.GetName(), err)
		case o == egress:
			made = false
		case o == job:
			got := &batchv1.Job{}
			if err := r.Reader.Get(ctx, types.NamespacedName{Namespace: job.Namespace, Name: job.Name}, got); err != nil {
				return false, nil, drop(fmt.Errorf("read Job %s/%s: %w", job.Namespace, job.Name, err))
			}
			if got.Annotations[AnnotationRun] != job.Annotations[AnnotationRun] {
				return false, got, drop(nil)
			}
			job = got
		}
	}
	if err := r.ownEgress(ctx, job); err != nil {
		return false, nil, err
	}
	t.StartedAt, t.JobName = &at, job.Name
	return true, nil, nil
}

// deleteEgress removes the egress policy of an SSH-mode Job; a policy already gone is no
// error.
func (r *RunReconciler) deleteEgress(ctx context.Context, name string) error {
	egress := newObject(CiliumNetworkPolicyKind)
	egress.SetNamespace(r.Settings.JobNamespace)
	egress.SetName(name)
	if err := r.remove(ctx, egress); err != nil {
		return fmt.Errorf("delete the egress policy %s/%s: %w", r.Settings.JobNamespace, name, err)
	}
	return nil
}

// remove deletes an object the runner of a target made: the egress policy of an SSH-mode
// Job, or the ended patch Job of a machine with the policy it owns. One already gone is
// no error.
func (r *RunReconciler) remove(ctx context.Context, o client.Object, opts ...client.DeleteOption) error {
	return client.IgnoreNotFound(r.Client.Delete(ctx, o, opts...))
}

// ownEgress makes the Job the owner of its egress policy, so the policy goes with the Job
// when its time to live ends, also when the run is deleted before it collected the Job.
func (r *RunReconciler) ownEgress(ctx context.Context, job *batchv1.Job) error {
	uid := job.UID
	if uid == "" { // the Job existed already: read its uid
		got := &batchv1.Job{}
		if err := r.Reader.Get(ctx, types.NamespacedName{Namespace: job.Namespace, Name: job.Name}, got); err != nil {
			return err
		}
		uid = got.UID
	}
	if uid == "" {
		return fmt.Errorf("own the egress policy %s/%s: the Job has no uid", job.Namespace, job.Name)
	}
	patch, err := json.Marshal(map[string]interface{}{"metadata": map[string]interface{}{"ownerReferences": []interface{}{
		map[string]interface{}{"apiVersion": "batch/v1", "kind": "Job", "name": job.Name, "uid": string(uid)},
	}}})
	if err != nil {
		return err
	}
	egress := newObject(CiliumNetworkPolicyKind)
	egress.SetNamespace(job.Namespace)
	egress.SetName(job.Name)
	if err := r.Client.Patch(ctx, egress, client.RawPatch(types.MergePatchType, patch)); err != nil {
		return fmt.Errorf("own the egress policy %s/%s: %w", job.Namespace, job.Name, err)
	}
	return nil
}

// ProfileFor returns the profile of a baseline for the operating-system release of a
// Machine: the entry whose family and version equal the Machine's. No entry gives "".
func ProfileFor(b *v1alpha1.HardeningBaseline, m *v1alpha1.Machine) string {
	if m.Status.OS == nil {
		return ""
	}
	for _, p := range b.Spec.Profiles {
		if p.OSFamily == m.Status.OS.Family && p.OSVersion == m.Status.OS.Version {
			return p.ProfileID
		}
	}
	return ""
}

// collect reads the Job of a started target. While the Job runs it reports false. When
// the Job has ended, or is gone, it fills the target from the result document of every
// container and reports true. A container without a parsable document is Failed with
// no-result; a document that says success without completed is Incomplete.
func (r *RunReconciler) collect(ctx context.Context, run *v1alpha1.MachineRun, t *v1alpha1.RunTarget, at metav1.Time) (bool, error) {
	finish := func(outcome runresult.Outcome, messages []string) (bool, error) {
		message := strings.Join(strings.Fields(strings.Join(messages, "; ")), " ")
		if len(message) > maxMessage {
			message = message[:maxMessage]
		}
		t.Outcome, t.Message, t.FinishedAt = string(outcome), strings.ToValidUTF8(message, ""), &at
		return true, nil
	}
	job := &batchv1.Job{}
	gone := false
	if err := r.Reader.Get(ctx, types.NamespacedName{Namespace: r.Settings.JobNamespace, Name: t.JobName}, job); err != nil {
		if !apierrors.IsNotFound(err) {
			return false, err
		}
		gone = true
	}
	// A Job of that name another run made (the patch Job of a machine is named after the
	// machine alone) is not this target's: this target's Job is gone, and the policy of the
	// name is the other Job's.
	if !gone && job.Annotations[AnnotationRun] != run.Namespace+"/"+run.Name {
		return finish(runresult.Failed, []string{runresult.MessageNoResult})
	}
	ended, deadline := jobEnded(job)
	if !gone && !ended {
		return false, nil
	}
	// Every Job of the SSH mode, facts, enrol or scan, has an egress policy of its own.
	if mode := job.Labels[labelMode]; run.Spec.Kind == v1alpha1.RunKindFacts || mode == runner.ModeSSH || mode == runner.ModeWinRM {
		if err := r.deleteEgress(ctx, t.JobName); err != nil {
			return false, err
		}
	}
	if gone {
		return finish(runresult.Failed, []string{runresult.MessageNoResult})
	}
	terminated, err := r.terminated(ctx, job)
	if err != nil {
		return false, err
	}
	m, _, err := r.machine(ctx, t.Machine)
	if err != nil {
		return false, err
	}
	// A Machine deleted and made again under the same name is another machine: the
	// result of a Job made for the old one is not applied to it.
	if m != nil && job.Annotations[AnnotationMachineUID] != string(m.UID) {
		return finish(runresult.Failed, []string{MessageMachineReplaced})
	}
	outcome, messages := runresult.Succeeded, []string{}
	if t.Message != "" {
		messages = append(messages, t.Message)
	}
	// The init containers run first, one after the other; a container after an init
	// container that failed never starts, and only the failure is reported. An init
	// container that exited with a code other than 0 stopped the Job there. The remediation
	// of a harden container may have changed the machine whenever the container ran, so
	// its scans start unless it refused, which it does before it logs in, or never started;
	// a container without a state, its Pod gone at the deadline, may have run.
	inits, initFailed, stopped, hardened := len(job.Spec.Template.Spec.InitContainers), false, false, false
	for i, c := range slices.Concat(job.Spec.Template.Spec.InitContainers, job.Spec.Template.Spec.Containers) {
		doc, collected := runresult.OrNoResult(nil), at
		state := terminated[c.Name]
		if state != nil {
			doc, collected = runresult.OrNoResult([]byte(state.Message)), state.FinishedAt
		}
		if c.Name == runner.TaskHarden {
			hardened = state != nil && doc.Outcome != runresult.Refused || state == nil && !stopped
		}
		stopped = stopped || i < inits && state != nil && state.ExitCode != 0
		if state == nil && initFailed {
			continue
		}
		switch {
		case deadline && !succeeded(doc.Outcome):
			doc = runresult.Document{Outcome: runresult.Timeout, Message: MessageDeadline}
		case succeeded(doc.Outcome) && !doc.Completed:
			doc = runresult.Document{Outcome: runresult.Incomplete, Message: MessageNoMarker}
		case succeeded(doc.Outcome) && c.Name == runner.TaskInventory:
			err = r.writeSBOM(ctx, m, &doc, collected)
		case succeeded(doc.Outcome) && c.Name == runner.TaskHardening:
			err = r.writeHardening(ctx, run, m, t, &doc, at)
		case succeeded(doc.Outcome) && c.Name == runner.TaskHarden && evidenceOf(&doc, runner.KindHardenResults) == nil:
			doc = runresult.Document{Outcome: runresult.Failed, Message: MessageNoResultsFile}
		case (c.Name == runner.TaskFacts || c.Name == runner.TaskEnrol) && (doc.Outcome == runresult.Succeeded || doc.Outcome == runresult.IdentityMismatch):
			started := at.Time
			if t.StartedAt != nil {
				started = t.StartedAt.Time
			}
			var reason string
			if reason, err = r.writeIdentity(ctx, run, m, &doc, started); reason != "" {
				doc = runresult.Document{Outcome: runresult.Failed, Message: reason}
			}
		}
		if err != nil {
			return false, err
		}
		if c.Name == runner.TaskPatch {
			if err = r.writePatch(ctx, run, m, t, &doc, at); err != nil {
				return false, err
			}
		}
		if succeeded(doc.Outcome) {
			for _, e := range doc.Evidence {
				t.Evidence = append(t.Evidence, e.Key)
			}
		} else if succeeded(outcome) {
			outcome = doc.Outcome
		}
		initFailed = initFailed || i < inits && !succeeded(doc.Outcome)
		if doc.Message != "" {
			messages = append(messages, c.Name+": "+doc.Message)
		}
	}
	if hardened {
		if err := r.hardeningApplied(ctx, run, m, outcome == runresult.Succeeded); err != nil {
			return false, err
		}
	}
	return finish(outcome, messages)
}

func evidenceOf(doc *runresult.Document, kind string) *runresult.Evidence {
	for i := range doc.Evidence {
		if doc.Evidence[i].Kind == kind {
			return &doc.Evidence[i]
		}
	}
	return nil
}

// writeSBOM sets Machine.status.sbom to the bill of materials of a finished inventory
// task. A document without one turns to Failed.
func (r *RunReconciler) writeSBOM(ctx context.Context, m *v1alpha1.Machine, doc *runresult.Document, at metav1.Time) error {
	e := evidenceOf(doc, runner.KindSBOM)
	if e == nil {
		*doc = runresult.Document{Outcome: runresult.Failed, Message: MessageNoSBOM}
		return nil
	}
	if m == nil {
		return nil
	}
	patch, err := json.Marshal(map[string]interface{}{"status": map[string]interface{}{"sbom": v1alpha1.SBOM{Key: e.Key, SHA256: e.SHA256, CollectedAt: at}}})
	if err != nil {
		return err
	}
	u := newObject(v1alpha1.MachineKind)
	u.SetNamespace(m.Namespace)
	u.SetName(m.Name)
	if err := r.Client.Status().Patch(ctx, u, client.RawPatch(types.MergePatchType, patch)); client.IgnoreNotFound(err) != nil {
		return fmt.Errorf("patch the status of Machine %s/%s: %w", m.Namespace, m.Name, err)
	}
	return nil
}

// writeHardening writes the hardening report of a finished hardening task from the file
// hardening.results.json in the evidence bucket. A document without that file, or a file
// that does not match its checksum or its schema, turns the document to Failed and
// leaves the report as it was. A file that cannot be fetched is an error, tried again.
func (r *RunReconciler) writeHardening(ctx context.Context, run *v1alpha1.MachineRun, m *v1alpha1.Machine, t *v1alpha1.RunTarget, doc *runresult.Document, at metav1.Time) error {
	e := evidenceOf(doc, runner.KindHardeningResults)
	if e == nil {
		*doc = runresult.Document{Outcome: runresult.Failed, Message: MessageNoResultsFile}
		return nil
	}
	data, err := r.Store.Get(ctx, e.Key)
	if err != nil {
		return fmt.Errorf("fetch %s: %w", e.Key, err)
	}
	var res runner.HardeningResults
	sum := sha256.Sum256(data)
	if hex.EncodeToString(sum[:]) != e.SHA256 || json.Unmarshal(data, &res) != nil || res.Schema != runner.HardeningResultsSchema {
		*doc = runresult.Document{Outcome: runresult.Failed, Message: MessageResultsInvalid}
		return nil
	}
	if m == nil {
		return nil
	}
	if err := r.putReport(ctx, HardeningReport(m, run.Name, res, e.Key, at.Time)); err != nil {
		return err
	}
	t.ReportName = HardeningReportName(m.Name)
	return nil
}

// putReport creates a report or replaces the one of the same name.
func (r *RunReconciler) putReport(ctx context.Context, report *unstructured.Unstructured) error {
	old := newObject(PolicyReportKind)
	err := r.Client.Get(ctx, client.ObjectKeyFromObject(report), old)
	switch {
	case apierrors.IsNotFound(err):
		err = r.Client.Create(ctx, report)
	case err == nil:
		report.SetResourceVersion(old.GetResourceVersion())
		err = r.Client.Update(ctx, report)
	}
	if err != nil {
		return fmt.Errorf("write PolicyReport %s/%s: %w", report.GetNamespace(), report.GetName(), err)
	}
	return nil
}
