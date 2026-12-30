package operations

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime/schema"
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

// The reason of the scan runs a finished patch starts, the condition of a PatchPolicy whose
// ring fell short, and the messages the patch controllers write.
const (
	ReasonPatchFinished       = "patch-finished"
	ConditionStalled          = "Stalled"
	ReasonBelowSuccessPercent = "BelowSuccessPercent"
	ReasonRunCancelled        = "RunCancelled"
	ReasonRingPassed          = "RingPassed"
	ReasonRunRefused          = "RunRefused"
	ReasonRingHeld            = "RingHeld"

	MessageNoRing               = "no-ring"
	MessagePatchResultMissing   = "patch-result-missing"
	MessageUpdatesPending       = "updates-still-pending"
	MessageHealthChecksFailed   = "health-checks-failed"
	MessagePatchWindowClosed    = "window-closed"
	MessagePatchCancelled       = "cancelled"
	MessagePatchPolicyMissing   = "policy-not-found"
	MessagePatchPolicySuspended = "policy-suspended"
	MessagePatchPolicyInvalid   = "policy-invalid"
	MessagePatchWindowMissing   = "window-not-found"
	MessagePatchWindowInvalid   = "window-invalid"
	MessagePatchOSUnknown       = ReasonOSUnknown + ": the operating system of the machine is not known; the patch did not start"
	MessageMachineBusy          = "machine-busy"
)

// LabelPatchPolicy carries, on a patch Job, the UID of the PatchPolicy whose run started
// it, so maxParallel counts the policy's Jobs across all of its runs. PatchBusyRetry is how
// soon a run tries again a machine whose patch Job belongs to another run.
const (
	LabelPatchPolicy = "machines.openova.io/patch-policy"
	PatchBusyRetry   = time.Minute
)

// PatchJobName is the name of the patch Job of a machine (<namespace>/<name>). It comes
// from the machine alone, so a second patch run of any policy, ring or manual run meets
// 'already exists' from the API server while the first one's Job is there: one patch run
// per machine at a time, held by the API server and not by a read before the create.
func PatchJobName(machine string) string {
	sum := sha256.Sum256([]byte(machine))
	return "mp-" + hex.EncodeToString(sum[:8])
}

// RingOf is the first ring whose labels the machine carries; "" when it is in no ring.
func RingOf(rings []v1alpha1.Ring, set map[string]string) string {
	for _, r := range rings {
		if labels.SelectorFromSet(r.MatchLabels).Matches(labels.Set(set)) {
			return r.Name
		}
	}
	return ""
}

// Approved reports whether a run may start: no approval is required, or spec.approvals
// holds an entry by one of the approvers who is not the one who asked for the run. Names
// compare without case, as e-mail addresses do.
func Approved(run *v1alpha1.MachineRun, rule *v1alpha1.ApprovalRule) bool {
	if rule == nil || !rule.Required {
		return true
	}
	for _, a := range run.Spec.Approvals {
		by := strings.TrimSpace(a.By)
		if by == "" || strings.EqualFold(by, strings.TrimSpace(run.Spec.RequestedBy)) {
			continue
		}
		for _, who := range rule.Approvers {
			if strings.EqualFold(by, strings.TrimSpace(who)) {
				return true
			}
		}
	}
	return false
}

// RingPassed reports whether at least percent of a ring's counted targets succeeded. A target
// that never started, WindowClosed or Cancelled, counts against it; a target refused because
// its machine is under migration is not counted, neither for nor against; a ring without
// counted targets passes (step holds a ring whose every target is under migration).
func RingPassed(targets []v1alpha1.RunTarget, percent int32) bool {
	good, counted := 0, 0
	for _, t := range targets {
		switch {
		case underMigration(t):
		case succeeded(runresult.Outcome(t.Outcome)):
			good++
			counted++
		default:
			counted++
		}
	}
	return good*100 >= int(percent)*counted
}

// underMigration reports a target refused because its machine is under migration.
func underMigration(t v1alpha1.RunTarget) bool {
	return t.Outcome == string(runresult.Refused) && t.Message == MessageMigrationInProgress
}

// heldTargets counts the targets refused because their machine is under migration.
func heldTargets(targets []v1alpha1.RunTarget) int {
	n := 0
	for _, t := range targets {
		if underMigration(t) {
			n++
		}
	}
	return n
}

// NextBatch picks the waiting targets to start now: no more than maxParallel run at once
// and, with serialBy, no two machines with the same value of that label (machines without
// it share one value).
func NextBatch(waiting, running []string, serialBy string, labelsOf map[string]map[string]string, maxParallel int) []string {
	busy := map[string]bool{}
	if serialBy != "" {
		for _, m := range running {
			busy[labelsOf[m][serialBy]] = true
		}
	}
	var out []string
	for _, m := range waiting {
		if len(running)+len(out) >= maxParallel {
			break
		}
		if serialBy != "" {
			g := labelsOf[m][serialBy]
			if busy[g] {
				continue
			}
			busy[g] = true
		}
		out = append(out, m)
	}
	return out
}

// CheckPatchPolicy refuses what the definition refuses and what it cannot see: a ring
// without a name or with a soak that is no duration, a namespace list that names another
// namespace on a policy outside the platform's namespace, and an empty machine selector.
func CheckPatchPolicy(p *v1alpha1.PatchPolicy) error {
	if len(p.Spec.Rings) == 0 {
		return fmt.Errorf("spec.rings is empty")
	}
	seen := map[string]bool{}
	for _, r := range p.Spec.Rings {
		if r.Name == "" || seen[r.Name] {
			return fmt.Errorf("spec.rings: the name %q is empty or repeated", r.Name)
		}
		seen[r.Name] = true
		if _, err := soakOf(r); err != nil {
			return err
		}
		if pc := percentOf(r); pc < 0 || pc > 100 {
			return fmt.Errorf("spec.rings[%s].successPercent must be 0 to 100", r.Name)
		}
	}
	if _, err := patchNamespaces(p); err != nil {
		return err
	}
	if len(p.Spec.MachineSelector.MatchLabels) == 0 && len(p.Spec.MachineSelector.MatchExpressions) == 0 {
		return fmt.Errorf("spec.machineSelector is empty: a policy states what it selects and never selects every machine by saying nothing")
	}
	if p.Spec.MaxParallel != nil && *p.Spec.MaxParallel < 1 {
		return fmt.Errorf("spec.maxParallel must be at least 1")
	}
	if p.Spec.Approval != nil && p.Spec.Approval.Required && len(p.Spec.Approval.Approvers) == 0 {
		return fmt.Errorf("spec.approval.approvers is empty while approval is required")
	}
	if _, err := metav1.LabelSelectorAsSelector(&p.Spec.MachineSelector); err != nil {
		return fmt.Errorf("spec.machineSelector: %w", err)
	}
	return nil
}

func soakOf(r v1alpha1.Ring) (time.Duration, error) {
	s := r.Soak
	if s == "" {
		s = v1alpha1.DefaultSoak
	}
	d, err := time.ParseDuration(s)
	if err != nil || d < 0 {
		return 0, fmt.Errorf("spec.rings[%s].soak %q is not a duration", r.Name, r.Soak)
	}
	return d, nil
}

func percentOf(r v1alpha1.Ring) int32 {
	if r.SuccessPercent == nil {
		return v1alpha1.DefaultSuccessPercent
	}
	return *r.SuccessPercent
}

func patchFinal(phase string) bool { return final(phase) || phase == v1alpha1.RunCancelled }

// patchNamespaces are the namespaces whose machines a PatchPolicy reaches. A policy in the
// platform's namespace reaches the namespaces of spec.namespaces (its own when the list is
// empty); a policy anywhere else reaches its own namespace only, and a list that names
// another namespace is refused, never narrowed: every reader of the list goes through here.
func patchNamespaces(p *v1alpha1.PatchPolicy) ([]string, error) {
	if p.Namespace == PlatformNamespace && len(p.Spec.Namespaces) > 0 {
		return p.Spec.Namespaces, nil
	}
	for _, namespace := range p.Spec.Namespaces {
		if namespace != p.Namespace {
			return nil, fmt.Errorf("spec.namespaces names the namespace %s; a policy outside the namespace %s reaches only its own namespace", namespace, PlatformNamespace)
		}
	}
	return []string{p.Namespace}, nil
}

// listOf lists the objects of a kind in one namespace.
func listOf(ctx context.Context, c client.Reader, gvk schema.GroupVersionKind, namespace string, opts ...client.ListOption) ([]unstructured.Unstructured, error) {
	list := &unstructured.UnstructuredList{}
	list.SetGroupVersionKind(gvk.GroupVersion().WithKind(gvk.Kind + "List"))
	if err := c.List(ctx, list, append(opts, client.InNamespace(namespace))...); err != nil {
		return nil, err
	}
	return list.Items, nil
}

// patchPolicyOf reads a PatchPolicy; nil when it does not exist.
func patchPolicyOf(ctx context.Context, c client.Reader, namespace, name string) (*v1alpha1.PatchPolicy, error) {
	u := newObject(v1alpha1.PatchPolicyKind)
	if err := c.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, u); err != nil {
		return nil, client.IgnoreNotFound(err)
	}
	return v1alpha1.PatchPolicyFromUnstructured(u)
}

// selected are the machines a PatchPolicy selects that a patch over SSH can reach, keyed
// <namespace>/<name>, with the ring each is in ("" for none).
func selected(ctx context.Context, c client.Reader, p *v1alpha1.PatchPolicy) (map[string]string, map[string]map[string]string, error) {
	sel, err := metav1.LabelSelectorAsSelector(&p.Spec.MachineSelector)
	if err != nil {
		return nil, nil, err
	}
	namespaces, err := patchNamespaces(p)
	if err != nil {
		return nil, nil, err
	}
	rings, labelsOf := map[string]string{}, map[string]map[string]string{}
	for _, namespace := range namespaces {
		items, err := listOf(ctx, c, v1alpha1.MachineKind, namespace, client.MatchingLabelsSelector{Selector: sel})
		if err != nil {
			return nil, nil, err
		}
		for i := range items {
			m, err := v1alpha1.MachineFromUnstructured(&items[i])
			if err != nil || !SSHEligible(&items[i], m, false) {
				continue
			}
			k := m.Namespace + "/" + m.Name
			rings[k], labelsOf[k] = RingOf(p.Spec.Rings, m.Labels), m.Labels
		}
	}
	return rings, labelsOf, nil
}

// PatchRunReconciler carries the MachineRuns of kind patch: it freezes their targets,
// holds them at AwaitingApproval until approved, starts targets only while the window is
// open, maxParallel at once and one per serialBy value, marks the targets not started when
// the window closes WindowClosed, honours cancellation and, when the run ends, starts the
// scan runs of the ScanPolicies with the trigger patch-finished.
type PatchRunReconciler struct {
	*RunReconciler
}

// SetupWithManager registers the reconciler: runs, their Jobs and the windows of their
// policies.
func (r *PatchRunReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).Named("machine-patch-run").
		For(newObject(v1alpha1.MachineRunKind), builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		Watches(&batchv1.Job{}, handler.EnqueueRequestsFromMapFunc(JobRun)).
		Watches(newObject(v1alpha1.MaintenanceWindowKind), handler.EnqueueRequestsFromMapFunc(r.windowRuns)).
		Complete(r)
}

// windowRuns are the unfinished patch runs of the policies that use a window.
func (r *PatchRunReconciler) windowRuns(ctx context.Context, o client.Object) []reconcile.Request {
	policies := map[string]bool{}
	for _, p := range windowPolicies(ctx, r.Client, o) {
		policies[p.Name] = true
	}
	items, err := listOf(ctx, r.Client, v1alpha1.MachineRunKind, o.GetNamespace())
	if err != nil {
		return nil
	}
	var out []reconcile.Request
	for i := range items {
		run, err := v1alpha1.MachineRunFromUnstructured(&items[i])
		if err == nil && run.Spec.Kind == v1alpha1.RunKindPatch && policies[run.Spec.PolicyRef.Name] && !patchFinal(run.Status.Phase) {
			out = append(out, reconcile.Request{NamespacedName: types.NamespacedName{Namespace: run.Namespace, Name: run.Name}})
		}
	}
	return out
}

// windowPolicies are the PatchPolicies in the window's namespace that name it.
func windowPolicies(ctx context.Context, c client.Reader, o client.Object) []reconcile.Request {
	items, err := listOf(ctx, c, v1alpha1.PatchPolicyKind, o.GetNamespace())
	if err != nil {
		return nil
	}
	var out []reconcile.Request
	for i := range items {
		p, err := v1alpha1.PatchPolicyFromUnstructured(&items[i])
		if err == nil && p.Spec.WindowRef.Name == o.GetName() {
			out = append(out, reconcile.Request{NamespacedName: types.NamespacedName{Namespace: p.Namespace, Name: p.Name}})
		}
	}
	return out
}

// policyAndWindow reads the run's policy and window; why names what makes the run unable
// to start targets, empty when nothing does.
func (r *PatchRunReconciler) policyAndWindow(ctx context.Context, run *v1alpha1.MachineRun) (p *v1alpha1.PatchPolicy, w *v1alpha1.MaintenanceWindow, why string, err error) {
	if p, err = patchPolicyOf(ctx, r.Client, run.Namespace, run.Spec.PolicyRef.Name); err != nil || p == nil {
		return nil, nil, MessagePatchPolicyMissing, err
	}
	if p.Spec.Suspended {
		return p, nil, MessagePatchPolicySuspended, nil
	}
	if CheckPatchPolicy(p) != nil {
		return p, nil, MessagePatchPolicyInvalid, nil
	}
	if w, err = windowOf(ctx, r.Client, p.Namespace, p.Spec.WindowRef.Name); err != nil || w == nil {
		return p, nil, MessagePatchWindowMissing, err
	}
	if _, rerr := readWindow(w); rerr != nil {
		return p, w, MessagePatchWindowInvalid, nil
	}
	return p, w, "", nil
}

// freezePatch fixes the targets of a run once: the machines of its ring the policy selects
// when spec.targets is empty, else each named machine, refused when the policy does not
// select it for this ring.
func (r *PatchRunReconciler) freezePatch(ctx context.Context, run *v1alpha1.MachineRun, p *v1alpha1.PatchPolicy, at metav1.Time) ([]v1alpha1.RunTarget, error) {
	rings, _, err := selected(ctx, r.Client, p)
	if err != nil {
		return nil, err
	}
	in := func(k string) bool { return rings[k] != "" && (run.Spec.Ring == "" || rings[k] == run.Spec.Ring) }
	targets := []v1alpha1.RunTarget{}
	if len(run.Spec.Targets) == 0 {
		var keys []string
		for k := range rings {
			if in(k) {
				keys = append(keys, k)
			}
		}
		sort.Strings(keys)
		for _, k := range keys {
			targets = append(targets, v1alpha1.RunTarget{Machine: k})
		}
		return targets, nil
	}
	for _, k := range run.Spec.Targets {
		t := v1alpha1.RunTarget{Machine: k}
		ring, ok := rings[k]
		switch {
		case ok && ring == "":
			t.Outcome, t.Message, t.FinishedAt = string(runresult.Refused), MessageNoRing, &at
		case !in(k):
			t.Outcome, t.Message, t.FinishedAt = string(runresult.Refused), MessageOutsidePolicy, &at
		}
		targets = append(targets, t)
	}
	return targets, nil
}

// Reconcile moves one patch run on.
func (r *PatchRunReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	u := newObject(v1alpha1.MachineRunKind)
	if err := r.Client.Get(ctx, req.NamespacedName, u); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	run, err := v1alpha1.MachineRunFromUnstructured(u)
	if err != nil || run.Spec.Kind != v1alpha1.RunKindPatch {
		return ctrl.Result{}, err
	}
	now := r.now()
	if patchFinal(run.Status.Phase) {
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
	// The machines whose target may hold a pre-patch snapshot: one that ends here without a
	// patch Job has its snapshot deleted (dropMovedOn).
	held := map[string]bool{}
	for _, t := range run.Status.Targets {
		if t.Outcome == "" && t.JobName == "" && holdsSnapshot(t.Message) {
			held[t.Machine] = true
		}
	}
	p, w, why, err := r.policyAndWindow(ctx, run)
	if err != nil {
		return ctrl.Result{}, err
	}
	if why != "" && run.Status.StartedAt == nil && (!run.Spec.CancelRequested || p == nil) {
		// Refused before it patched anything (new, or frozen and waiting for its window):
		// Failed with the reason, never Succeeded with no targets, so the policy does not
		// take it for a passed ring and runs the same ring again. A run whose policy is
		// gone is refused even when cancelled: it has no policy to freeze its targets from.
		if run.Status.Phase == "" {
			run.Status.Targets = []v1alpha1.RunTarget{}
			for _, k := range run.Spec.Targets {
				run.Status.Targets = append(run.Status.Targets, v1alpha1.RunTarget{Machine: k})
			}
		}
		for i := range run.Status.Targets {
			if t := &run.Status.Targets[i]; t.Outcome == "" {
				t.Outcome, t.Message, t.FinishedAt = string(runresult.Refused), why, &at
			}
		}
		_, run.Status.Counts = Summary(run.Status.Targets)
		run.Status.Phase, run.Status.Message, run.Status.FinishedAt = v1alpha1.RunFailed, why, &at
		if err := r.dropMovedOn(ctx, run, held); err != nil {
			return ctrl.Result{}, err
		}
		return r.writeStatus(ctx, run, before, nil, false, now)
	}
	if run.Status.Phase == "" {
		if run.Status.Targets, err = r.freezePatch(ctx, run, p, at); err != nil {
			return ctrl.Result{}, err
		}
		run.Status.Phase = v1alpha1.RunPending
	}
	approved := why == "" && Approved(run, p.Spec.Approval)
	open := why == "" && IsOpen(w, now)
	var waiting, running []string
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
			// The run began in a window that has closed: what has not started waits for no
			// later one; what runs finishes.
			t.Outcome, t.Message, t.FinishedAt = string(runresult.WindowClosed), MessagePatchWindowClosed, &at
		default:
			waiting = append(waiting, t.Machine)
		}
	}
	busy := false
	// holdErr: the machines under migration are not known, so nothing more starts; what the
	// pass collected is still written, and the reconcile then fails on it.
	var holdErr error
	if approved && open && len(waiting) > 0 {
		var started []string
		started, busy, err = r.startBatch(ctx, run, p, waiting, running, at)
		if err != nil && !errors.Is(err, ErrMigrationHoldNotSynced) {
			return ctrl.Result{}, err
		}
		holdErr = err
		running = append(running, started...)
		waiting = waiting[:0]
		for _, t := range run.Status.Targets {
			if t.Outcome == "" && t.JobName == "" {
				waiting = append(waiting, t.Machine)
			}
		}
	}
	switch {
	case len(running) == 0 && len(waiting) == 0:
		var phase string
		phase, run.Status.Counts = Summary(run.Status.Targets)
		if run.Spec.CancelRequested {
			phase = v1alpha1.RunCancelled
		}
		if err := r.patchFinished(ctx, run); err != nil {
			return ctrl.Result{}, err
		}
		run.Status.Phase, run.Status.FinishedAt = phase, &at
	case run.Status.StartedAt != nil:
		run.Status.Phase = v1alpha1.RunRunning
	case !approved:
		run.Status.Phase = v1alpha1.RunAwaitingApproval
	default:
		run.Status.Phase = v1alpha1.RunPending
	}
	if err := r.dropMovedOn(ctx, run, held); err != nil {
		return ctrl.Result{}, err
	}
	res, err := r.writeStatus(ctx, run, before, w, busy && len(waiting) > 0, now)
	if err != nil || holdErr == nil {
		return res, err
	}
	return ctrl.Result{}, holdErr
}

// writeStatus writes the run's status when it differs from before and says when to look
// again: after the retention once final, at the window's next change while it waits, and
// within PatchBusyRetry when busy, a target waiting for a machine or a slot another run of
// the policy holds (the end of that run's Job wakes that run, not this one).
func (r *PatchRunReconciler) writeStatus(ctx context.Context, run *v1alpha1.MachineRun, before []byte, w *v1alpha1.MaintenanceWindow, busy bool, now time.Time) (ctrl.Result, error) {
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
	if patchFinal(run.Status.Phase) {
		return ctrl.Result{RequeueAfter: max(r.Settings.Retention, time.Second)}, nil
	}
	if w == nil {
		return ctrl.Result{}, nil
	}
	next := untilChange(w, now)
	if busy {
		next = min(next, PatchBusyRetry)
	}
	return ctrl.Result{RequeueAfter: next}, nil
}

// startBatch starts the targets NextBatch picks and returns those whose Job was made. The
// machines the policy's other runs patch now count as running, so maxParallel and serialBy
// hold across every run of the policy, read from the Jobs and not from memory. busy says
// another run holds a slot or a machine of this one, or a target waits for its snapshot.
func (r *PatchRunReconciler) startBatch(ctx context.Context, run *v1alpha1.MachineRun, p *v1alpha1.PatchPolicy, waiting, running []string, at metav1.Time) (started []string, busy bool, err error) {
	others, err := r.policyPatching(ctx, run, p)
	if err != nil {
		return nil, false, err
	}
	busy = len(others) > 0
	running = append(append([]string(nil), running...), others...)
	labelsOf := map[string]map[string]string{}
	if p.Spec.SerialBy != "" {
		for _, k := range append(append([]string(nil), waiting...), running...) {
			m, _, err := r.machine(ctx, k)
			if err != nil {
				return nil, false, err
			}
			if m != nil {
				labelsOf[k] = m.Labels
			}
		}
	}
	maxParallel := v1alpha1.DefaultMaxParallel
	if p.Spec.MaxParallel != nil {
		maxParallel = int(*p.Spec.MaxParallel)
	}
	// A picked target that ends without a Job, as one refused because its machine is under
	// migration, holds no slot: the batch is picked again in the same pass, until it is full
	// or nothing is left to pick. A target that waits, for its snapshot or a busy machine,
	// keeps its slot as one with a Job does.
	picked := map[string]bool{}
	var holding []string
	for {
		var left []string
		for _, k := range waiting {
			if !picked[k] {
				left = append(left, k)
			}
		}
		pick := map[string]bool{}
		for _, k := range NextBatch(left, append(append([]string(nil), running...), holding...), p.Spec.SerialBy, labelsOf, maxParallel) {
			pick[k], picked[k] = true, true
		}
		ended := false
		for i := range run.Status.Targets {
			t := &run.Status.Targets[i]
			if !pick[t.Machine] {
				continue
			}
			if t.Outcome == "" && t.JobName == "" {
				if err := r.startPatch(ctx, run, p, t, at); err != nil {
					// What started before the error stays counted: the caller still writes the
					// status when the error is ErrMigrationHoldNotSynced.
					return started, busy, err
				}
				switch {
				case t.JobName != "" && t.Outcome == "":
					started = append(started, t.Machine)
					if run.Status.StartedAt == nil {
						run.Status.StartedAt = &at
					}
				case t.Outcome == "" && strings.HasPrefix(t.Message, MessageSnapshotPending):
					// The snapshot is the run's first work on the machine: the run has begun, so a
					// window that closes before the patch ends the target WindowClosed.
					busy = true
					if run.Status.StartedAt == nil {
						run.Status.StartedAt = &at
					}
				case t.Outcome == "" && strings.HasPrefix(t.Message, MessageMachineBusy):
					busy = true
				}
			}
			if t.Outcome != "" {
				ended = true
			} else {
				holding = append(holding, t.Machine)
			}
		}
		if !ended {
			return started, busy, nil
		}
	}
}

// policyPatching are the machines whose patch Job another run of the policy made and that
// has not ended.
func (r *PatchRunReconciler) policyPatching(ctx context.Context, run *v1alpha1.MachineRun, p *v1alpha1.PatchPolicy) ([]string, error) {
	jobs := &batchv1.JobList{}
	if err := r.Reader.List(ctx, jobs, client.InNamespace(r.Settings.JobNamespace), client.MatchingLabels{LabelPatchPolicy: string(p.UID)}); err != nil {
		return nil, err
	}
	var out []string
	for i := range jobs.Items {
		job := &jobs.Items[i]
		if ended, _ := jobEnded(job); ended || job.Annotations[AnnotationRun] == run.Namespace+"/"+run.Name {
			continue
		}
		out = append(out, job.Annotations[AnnotationMachine])
	}
	sort.Strings(out)
	return out, nil
}

// release deletes the patch Job another run holds a machine with once it no longer
// patches: the Job has ended and its run collected it or is gone. A Job that runs is never
// deleted; the waiting target tries again after PatchBusyRetry.
func (r *PatchRunReconciler) release(ctx context.Context, holder *batchv1.Job) error {
	if ended, _ := jobEnded(holder); !ended {
		return nil
	}
	namespace, name, _ := strings.Cut(holder.Annotations[AnnotationRun], "/")
	u := newObject(v1alpha1.MachineRunKind)
	if err := r.Reader.Get(ctx, types.NamespacedName{Namespace: namespace, Name: name}, u); err == nil {
		run, err := v1alpha1.MachineRunFromUnstructured(u)
		if err != nil {
			return err
		}
		for _, t := range run.Status.Targets {
			if t.Machine == holder.Annotations[AnnotationMachine] && t.JobName == holder.Name && t.Outcome == "" {
				return nil // its run has still to collect it
			}
		}
	} else if !apierrors.IsNotFound(err) {
		return err
	}
	uid := holder.UID
	return r.remove(ctx, holder, client.Preconditions{UID: &uid}, client.PropagationPolicy(metav1.DeletePropagationBackground))
}

// startPatch makes the patch Job of one target, or refuses the target. A policy whose
// hardening baseline is in the mode enforce gets the harden task in the same Job, after
// the patch, inside the same window. A policy with preSnapshot has the machine's snapshot
// taken first (preSnapshot).
func (r *PatchRunReconciler) startPatch(ctx context.Context, run *v1alpha1.MachineRun, p *v1alpha1.PatchPolicy, t *v1alpha1.RunTarget, at metav1.Time) error {
	refuse := func(msg string) { t.Outcome, t.Message, t.FinishedAt = string(runresult.Refused), msg, &at }
	m, u, err := r.machine(ctx, t.Machine)
	switch {
	case err != nil:
		return err
	case m == nil || !SSHEligible(u, m, false):
		refuse(MessageNotEligible)
		return nil
	case r.Settings.OpenBaoAddress == "":
		refuse(MessageSSHNotConfigured)
		return nil
	case !OSKnown(m):
		refuse(MessagePatchOSUnknown)
		return nil
	}
	if stop, err := r.migrating(m, t, at); stop {
		return err
	}
	args, err := r.Settings.SSHTaskArgs(runner.TaskPatch, run, m, "", nil)
	if err != nil {
		refuse(err.Error())
		return nil
	}
	classes := p.Spec.Classifications
	if len(classes) == 0 {
		classes = []string{v1alpha1.ClassificationSecurity}
	}
	reboot := p.Spec.Reboot
	if reboot == "" {
		reboot = v1alpha1.RebootIfRequired
	}
	args = append(args, "--classifications="+strings.Join(classes, ","), "--reboot="+reboot)
	if len(p.Spec.HealthChecks) > 0 {
		data, err := json.Marshal(p.Spec.HealthChecks)
		if err != nil {
			return err
		}
		args = append(args, "--health-checks="+string(data))
	}
	tasks, why, err := r.hardenAfterPatch(ctx, run, p, m, Task{Name: runner.TaskPatch, Args: args})
	if err != nil {
		return err
	}
	if why != "" {
		refuse(why)
		return nil
	}
	// The holders first, then the snapshot: a snapshot taken while another run patches the
	// machine is not the machine before this run's patch, and a run whose snapshot of the
	// machine is pending holds it until its own Job is made.
	holder, err := r.patchHolder(ctx, run, t.Machine)
	if err != nil {
		return err
	}
	if holder == nil {
		other, err := r.snapshotHolder(ctx, run, m, t.Machine)
		if err != nil {
			return err
		}
		if other != "" {
			// Of two runs whose snapshots of the machine are both pending, the one that sees
			// the other's first gives its own up, so one of them goes on.
			if err := r.dropSnapshot(ctx, run, m, t.Machine); err != nil {
				return err
			}
			t.Message = MessageMachineBusy + ": the run " + other + " takes a pre-patch snapshot of the machine"
			return nil
		}
		if ok, err := r.preSnapshot(ctx, run, p, m, t, refuse); err != nil || !ok {
			return err
		}
		job := r.Settings.SSHJob(run, m, tasks)
		patchFirst(job)
		job.Name = PatchJobName(t.Machine)
		job.Labels[LabelPatchPolicy] = string(p.UID)
		if _, holder, err = r.startSSHJob(ctx, m, t, job, at); err != nil {
			return err
		}
	}
	if holder != nil {
		// Another run patches the machine: the target waits, saying for whom, and a snapshot
		// of its own the cloud did not take after that Job ended is taken again.
		t.Message = MessageMachineBusy + ": patched by the run " + holder.Annotations[AnnotationRun]
		if err := r.discardStale(ctx, run, m, t.Machine, holder); err != nil {
			return err
		}
		return r.release(ctx, holder)
	}
	if strings.HasPrefix(t.Message, MessageMachineBusy) {
		t.Message = ""
	}
	return nil
}

// patchHolder is the patch Job of the machine another run made, or nil when there is
// none or the Job is this run's.
func (r *PatchRunReconciler) patchHolder(ctx context.Context, run *v1alpha1.MachineRun, machine string) (*batchv1.Job, error) {
	job := &batchv1.Job{}
	err := r.Reader.Get(ctx, types.NamespacedName{Namespace: r.Settings.JobNamespace, Name: PatchJobName(machine)}, job)
	switch {
	case apierrors.IsNotFound(err):
		return nil, nil
	case err != nil:
		return nil, err
	case job.Annotations[AnnotationRun] == run.Namespace+"/"+run.Name:
		return nil, nil
	}
	return job, nil
}

// patchFinished starts, for each machine the run patched, one scan run of every ScanPolicy
// with the trigger patch-finished that selects the machine.
func (r *PatchRunReconciler) patchFinished(ctx context.Context, run *v1alpha1.MachineRun) error {
	for _, t := range run.Status.Targets {
		if t.Outcome != string(runresult.Succeeded) {
			continue
		}
		m, _, err := r.machine(ctx, t.Machine)
		if err != nil {
			return err
		}
		if m == nil {
			continue
		}
		namespaces := []string{m.Namespace}
		if m.Namespace != PlatformNamespace {
			namespaces = append(namespaces, PlatformNamespace)
		}
		for _, namespace := range namespaces {
			items, err := listOf(ctx, r.Client, v1alpha1.ScanPolicyKind, namespace)
			if err != nil {
				return err
			}
			for i := range items {
				sp, err := v1alpha1.ScanPolicyFromUnstructured(&items[i])
				if err != nil || !sp.Spec.HasTrigger(v1alpha1.TriggerPatchFinished) {
					continue
				}
				probe := *sp
				probe.Spec.Triggers = []string{v1alpha1.TriggerMachineCreated}
				if !Selects(&probe, m) {
					continue
				}
				scan := &v1alpha1.MachineRun{
					ObjectMeta: metav1.ObjectMeta{Namespace: sp.Namespace, Name: RunName(sp.Name, string(sp.UID)+"/"+ReasonPatchFinished+"/"+run.Name+"/"+string(m.UID), run.CreationTimestamp.Time)},
					Spec: v1alpha1.MachineRunSpec{
						Kind:        v1alpha1.RunKindScan,
						PolicyRef:   v1alpha1.PolicyRef{Kind: v1alpha1.ScanPolicyKind.Kind, Name: sp.Name},
						Targets:     []string{m.Namespace + "/" + m.Name},
						RequestedBy: v1alpha1.RequestedByController,
						Reason:      ReasonPatchFinished,
					},
				}
				if err := createPolicyRun(ctx, r.Client, scan); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// writePatch applies the result of a patch container: a success without a patch result,
// with updates still pending or with failed or absent health checks is a failure; the
// Machine's status.patch and its patch report are written.
func (r *RunReconciler) writePatch(ctx context.Context, run *v1alpha1.MachineRun, m *v1alpha1.Machine, t *v1alpha1.RunTarget, doc *runresult.Document, at metav1.Time) error {
	p, err := patchPolicyOf(ctx, r.Client, run.Namespace, run.Spec.PolicyRef.Name)
	if err != nil {
		return err
	}
	if succeeded(doc.Outcome) {
		switch {
		case doc.Patch == nil:
			*doc = runresult.Document{Outcome: runresult.Failed, Message: MessagePatchResultMissing}
		case doc.Patch.PendingAfter > 0:
			doc.Outcome, doc.Message = runresult.Failed, MessageUpdatesPending
		case doc.Patch.HealthChecksPassed != nil && !*doc.Patch.HealthChecksPassed:
			doc.Outcome, doc.Message = runresult.Failed, MessageHealthChecksFailed // whatever the policy asks
		case p != nil && len(p.Spec.HealthChecks) > 0 && doc.Patch.HealthChecksPassed == nil:
			doc.Outcome, doc.Message = runresult.Failed, MessageHealthChecksFailed
		}
	}
	if m == nil {
		return nil
	}
	status := v1alpha1.PatchStatus{LastRunName: run.Name}
	if m.Status.Patch != nil {
		status.LastSuccessAt, status.RebootPending = m.Status.Patch.LastSuccessAt, m.Status.Patch.RebootPending
	}
	if doc.Patch != nil {
		status.RebootPending = doc.Patch.RebootRequired && !doc.Patch.Rebooted
	}
	if succeeded(doc.Outcome) {
		status.LastSuccessAt = &at
	}
	data, err := json.Marshal(map[string]interface{}{"status": map[string]interface{}{"patch": status}})
	if err != nil {
		return err
	}
	mu := newObject(v1alpha1.MachineKind)
	mu.SetNamespace(m.Namespace)
	mu.SetName(m.Name)
	if err := r.Client.Status().Patch(ctx, mu, client.RawPatch(types.MergePatchType, data)); client.IgnoreNotFound(err) != nil {
		return err
	}
	maxAge := v1alpha1.DefaultMaxAgeDays
	if p != nil && p.Spec.MaxAgeDays != nil {
		maxAge = int(*p.Spec.MaxAgeDays)
	}
	var last *time.Time
	if status.LastSuccessAt != nil {
		l := status.LastSuccessAt.Time
		last = &l
	}
	outcome := PatchOutcome{Run: run.Name, Outcome: doc.Outcome, Message: doc.Message, RebootPending: status.RebootPending}
	if len(doc.Evidence) > 0 {
		outcome.EvidenceKey = doc.Evidence[0].Key
	}
	report := PatchReport(m, outcome, last, maxAge, at.Time)
	if err := r.putReport(ctx, report); err != nil {
		return err
	}
	t.ReportName = report.GetName()
	return nil
}

// PatchPolicyReconciler rolls a PatchPolicy out ring by ring. A cycle starts when the
// window opens and no earlier cycle is unfinished; each ring is one MachineRun; the next
// ring starts once the soak of the last has passed, in an open window, and only when the
// last reached its successPercent: below it, the cycle ends Stalled.
type PatchPolicyReconciler struct {
	Client client.Client
	Now    func() time.Time
}

// SetupWithManager registers the reconciler: policies, their windows and their runs.
func (r *PatchPolicyReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).Named("patch-policy").
		For(newObject(v1alpha1.PatchPolicyKind), builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		Watches(newObject(v1alpha1.MaintenanceWindowKind), handler.EnqueueRequestsFromMapFunc(func(ctx context.Context, o client.Object) []reconcile.Request {
			return windowPolicies(ctx, r.Client, o)
		})).
		Watches(newObject(v1alpha1.MachineRunKind), handler.EnqueueRequestsFromMapFunc(RunPolicy)).
		Complete(r)
}

// RunPolicy maps a patch run to its PatchPolicy.
func RunPolicy(_ context.Context, o client.Object) []reconcile.Request {
	u, ok := o.(*unstructured.Unstructured)
	if !ok {
		return nil
	}
	kind, _, _ := unstructured.NestedString(u.Object, "spec", "kind")
	name, _, _ := unstructured.NestedString(u.Object, "spec", "policyRef", "name")
	if kind != v1alpha1.RunKindPatch || name == "" {
		return nil
	}
	return []reconcile.Request{{NamespacedName: types.NamespacedName{Namespace: u.GetNamespace(), Name: name}}}
}

func (r *PatchPolicyReconciler) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

// Reconcile moves one policy's cycle on and writes its status.
func (r *PatchPolicyReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	u := newObject(v1alpha1.PatchPolicyKind)
	if err := r.Client.Get(ctx, req.NamespacedName, u); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	p, err := v1alpha1.PatchPolicyFromUnstructured(u)
	if err != nil {
		return ctrl.Result{}, err
	}
	before, err := json.Marshal(p.Status)
	if err != nil {
		return ctrl.Result{}, err
	}
	res, err := r.step(ctx, p, r.now())
	if err != nil {
		return ctrl.Result{}, err
	}
	after, err := json.Marshal(p.Status)
	if err != nil {
		return ctrl.Result{}, err
	}
	if string(after) != string(before) {
		out, err := v1alpha1.PatchPolicyToUnstructured(p)
		if err != nil {
			return ctrl.Result{}, err
		}
		if err := r.Client.Status().Update(ctx, out); err != nil {
			return ctrl.Result{}, err
		}
	}
	return res, nil
}

func (r *PatchPolicyReconciler) step(ctx context.Context, p *v1alpha1.PatchPolicy, now time.Time) (ctrl.Result, error) {
	at := metav1.NewTime(now.UTC().Truncate(time.Second))
	set := func(kind string, status metav1.ConditionStatus, reason, msg string) {
		meta.SetStatusCondition(&p.Status.Conditions, metav1.Condition{Type: kind, Status: status, Reason: reason, Message: msg, ObservedGeneration: p.Generation})
	}
	if err := CheckPatchPolicy(p); err != nil {
		set(ConditionReady, metav1.ConditionFalse, ReasonInvalidSpec, err.Error())
		return ctrl.Result{}, nil
	}
	w, err := windowOf(ctx, r.Client, p.Namespace, p.Spec.WindowRef.Name)
	if err != nil {
		return ctrl.Result{}, err
	}
	if w == nil {
		set(ConditionReady, metav1.ConditionFalse, ReasonInvalidSpec, "spec.windowRef: the MaintenanceWindow "+p.Spec.WindowRef.Name+" does not exist")
		return ctrl.Result{}, nil
	}
	if _, err := readWindow(w); err != nil {
		set(ConditionReady, metav1.ConditionFalse, ReasonInvalidSpec, "spec.windowRef: "+err.Error())
		return ctrl.Result{}, nil
	}
	if p.Spec.Suspended {
		set(ConditionReady, metav1.ConditionFalse, ReasonSuspended, "the policy is suspended")
		return ctrl.Result{}, nil
	}
	rings, _, err := selected(ctx, r.Client, p)
	if err != nil {
		return ctrl.Result{}, err
	}
	none := 0
	for _, ring := range rings {
		if ring == "" {
			none++
		}
	}
	set(ConditionReady, metav1.ConditionTrue, ReasonValid, fmt.Sprintf("%d machines selected, %d of them in no ring (%s): no run patches them", len(rings), none, MessageNoRing))
	index := -1
	for i, ring := range p.Spec.Rings {
		if ring.Name == p.Status.CurrentRing {
			index = i
		}
	}
	if p.Status.CurrentRing != "" && index < 0 {
		p.Status.CurrentRing, p.Status.RingFinishedAt = "", &at // the ring was removed: the cycle ends
	}
	empty := false
	opened := OpenedAt(w, now)
	wait := ctrl.Result{RequeueAfter: untilChange(w, now)}
	if p.Status.CurrentRing != "" && p.Status.RingFinishedAt == nil {
		run, err := r.run(ctx, p.Namespace, p.Status.LastRunName)
		if err != nil {
			return ctrl.Result{}, err
		}
		if run != nil && !patchFinal(run.Status.Phase) {
			return ctrl.Result{}, nil // the run's changes wake the policy
		}
		if run != nil && RunRefusedBeforeStart(run) {
			// A refused run patched nothing: the ring is not done, no soak starts and the
			// next ring waits. The policy is valid again here, so the same ring runs again.
			set(ConditionStalled, metav1.ConditionTrue, ReasonRunRefused, "the run "+run.Name+" of ring "+p.Status.CurrentRing+" was refused ("+run.Status.Message+"); the ring runs again")
			if opened.IsZero() {
				return wait, nil
			}
			return r.startRing(ctx, p, p.Status.CurrentRing, run.Name, opened, wait)
		}
		held := 0
		if run != nil {
			held = heldTargets(run.Status.Targets)
		}
		if held > 0 && held == len(run.Status.Targets) && run.Status.Phase != v1alpha1.RunCancelled {
			// Every machine of the ring is under migration: the ring neither passes nor
			// fails, no soak starts and the next ring waits; the same ring runs again at the
			// window's next opening. A cancelled run still ends the cycle.
			set(ConditionStalled, metav1.ConditionTrue, ReasonRingHeld, fmt.Sprintf("every machine of ring %s is under migration (%s): the ring runs again at the window's next opening", p.Status.CurrentRing, MessageMigrationInProgress))
			if opened.IsZero() || (run.Status.FinishedAt != nil && !run.Status.FinishedAt.Time.Before(opened)) {
				return wait, nil
			}
			return r.startRing(ctx, p, p.Status.CurrentRing, run.Name, opened, wait)
		}
		uncounted := ""
		if held > 0 {
			uncounted = fmt.Sprintf("; %d held under migration (%s), not counted", held, MessageMigrationInProgress)
		}
		p.Status.RingFinishedAt = &at
		switch {
		case run == nil || run.Status.Phase == v1alpha1.RunCancelled:
			set(ConditionStalled, metav1.ConditionTrue, ReasonRunCancelled, "the run of ring "+p.Status.CurrentRing+" was cancelled or removed")
			p.Status.CurrentRing = ""
		case !RingPassed(run.Status.Targets, percentOf(p.Spec.Rings[index])):
			set(ConditionStalled, metav1.ConditionTrue, ReasonBelowSuccessPercent, fmt.Sprintf("ring %s fell below %d%% succeeded%s", p.Status.CurrentRing, percentOf(p.Spec.Rings[index]), uncounted))
			p.Status.CurrentRing = ""
		default:
			set(ConditionStalled, metav1.ConditionFalse, ReasonRingPassed, "ring "+p.Status.CurrentRing+" passed"+uncounted)
			empty = len(run.Status.Targets) == 0
			if index == len(p.Spec.Rings)-1 {
				p.Status.CurrentRing = ""
			}
		}
	}
	if p.Status.CurrentRing == "" {
		// A new cycle starts at an opening after the last cycle ended.
		if opened.IsZero() || (p.Status.Cycle != "" && p.Status.RingFinishedAt != nil && !p.Status.RingFinishedAt.Time.Before(opened)) {
			return wait, nil
		}
		p.Status.Cycle = strings.TrimPrefix(RunName("", string(p.UID), opened), "-")
		return r.startRing(ctx, p, p.Spec.Rings[0].Name, "", opened, wait)
	}
	if p.Status.RingFinishedAt == nil {
		return ctrl.Result{}, nil
	}
	if !empty {
		soak, _ := soakOf(p.Spec.Rings[index])
		if end := p.Status.RingFinishedAt.Add(soak); now.Before(end) {
			return ctrl.Result{RequeueAfter: end.Sub(now)}, nil
		}
	}
	if opened.IsZero() {
		return wait, nil
	}
	return r.startRing(ctx, p, p.Spec.Rings[index+1].Name, "", opened, wait)
}

// RunRefusedBeforeStart reports a run that ended Failed before it started a target: its
// policy was suspended or invalid, or its window missing or invalid (status.message says
// which). It is never a passed ring.
func RunRefusedBeforeStart(run *v1alpha1.MachineRun) bool {
	return run.Status.Phase == v1alpha1.RunFailed && run.Status.Message != ""
}

func (r *PatchPolicyReconciler) run(ctx context.Context, namespace, name string) (*v1alpha1.MachineRun, error) {
	if name == "" {
		return nil, nil
	}
	u := newObject(v1alpha1.MachineRunKind)
	if err := r.Client.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, u); err != nil {
		return nil, client.IgnoreNotFound(err)
	}
	return v1alpha1.MachineRunFromUnstructured(u)
}

// startRing creates the run of one ring of the current cycle; after names the refused run
// this one replaces, so the replacement gets a name of its own.
func (r *PatchPolicyReconciler) startRing(ctx context.Context, p *v1alpha1.PatchPolicy, ring, after string, opened time.Time, res ctrl.Result) (ctrl.Result, error) {
	slot := string(p.UID) + "/" + p.Status.Cycle + "/" + ring
	if after != "" {
		slot += "/after/" + after
	}
	run := &v1alpha1.MachineRun{
		ObjectMeta: metav1.ObjectMeta{Namespace: p.Namespace, Name: RunName(p.Name, slot, opened)},
		Spec: v1alpha1.MachineRunSpec{
			Kind:        v1alpha1.RunKindPatch,
			PolicyRef:   v1alpha1.PolicyRef{Kind: v1alpha1.PatchPolicyKind.Kind, Name: p.Name},
			RequestedBy: v1alpha1.RequestedByController,
			Reason:      "cycle " + p.Status.Cycle + ", ring " + ring,
			Ring:        ring,
		},
	}
	if err := createPolicyRun(ctx, r.Client, run); err != nil {
		return ctrl.Result{}, err
	}
	p.Status.CurrentRing, p.Status.LastRunName, p.Status.RingFinishedAt = ring, run.Name, nil
	return res, nil
}
