// Package migration reconciles Migration objects from Pending up to Landed: it
// lands the port of each machine, makes its target claims, copies its disks
// and keeps them in step with the source until the cutover. At the cutover
// time each group of machines is fenced, synchronised a last time with the
// source powered off, converted, landed through its landing Workspace and
// probed, in that order.
//
// The reconciler writes only the status of the migration kinds. What it must
// remember between passes and cannot write into a status field (the number of
// the cycle in hand and the failures in a row) it keeps in an annotation of
// the machine's first claim, an object it owns.
package migration

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"

	migrationv1alpha1 "github.com/openova-io/openova/products/vm-migration/api/v1alpha1"
	"github.com/openova-io/openova/products/vm-migration/internal/jobs"
	"github.com/openova-io/openova/products/vm-migration/internal/landing"
)

const (
	defaultIntervalMinutes    = 60
	defaultLagAlarmFactor     = 3
	defaultMachinesInFlight   = 4
	defaultConnectionsPerHost = 2
	// maxCycleFailures is the number of failed cycles in a row a machine
	// survives: the initial copy is tried once and retried this many times,
	// a synchronising machine fails at this many failures in a row.
	maxCycleFailures = 3
	// waitPoll is how soon a machine that waits on another Migration, which
	// sends this one no event, is looked at again.
	waitPoll = 30 * time.Second

	ReasonPlanNotFound    = "PlanNotFound"
	ReasonPlanNotReady    = "PlanNotReady"
	ReasonProgressing     = "Progressing"
	ReasonMachineFailed   = "MachineFailed"
	ReasonAwaitingCutover = "AwaitingCutover"
	ReasonCycleOverdue    = "CycleOverdue"
	ReasonInSync          = "InSync"
	ReasonCuttingOver     = "CuttingOver"
	ReasonLanded          = "Landed"
	// ReasonLandingOff: landing is switched off and a machine waits for a
	// step that lands it; a rollback still runs.
	ReasonLandingOff = "LandingOff"
	// ReasonLandingModuleUnknown: landing is switched off with no module
	// source, so the landing rule refuses every change of a landed Workspace
	// and a rollback, cancel or acceptance cannot run.
	ReasonLandingModuleUnknown = "LandingModuleUnknown"

	// EventSnapshotLeftBehind is the alert raised when a cycle may have left
	// its source snapshot behind and a clean-up Job is started.
	EventSnapshotLeftBehind = "SnapshotLeftBehind"
	// EventResolveRefused is the warning raised when an entry of spec.resolve
	// is not taken.
	EventResolveRefused = "ResolveRefused"
)

// MigrationReconciler moves the machines of a Migration from Pending to
// Landed.
type MigrationReconciler struct {
	// Client is the manager's client: cached reads and every write.
	Client client.Client
	// Reader reads the API server directly. Workspaces, Jobs, pods, claims
	// and volumes are read with it, so an object made in the last pass is
	// never taken for one that is gone.
	Reader client.Reader
	// Recorder publishes the SnapshotLeftBehind alert and the ResolveRefused
	// warning.
	Recorder record.EventRecorder
	Config   Config
	// Now is the clock; nil is time.Now.
	Now func() time.Time
	// WavesLater leaves the watch of MigrationWave out at setup, because the
	// API server does not serve the kind yet: a watch of a kind that is not
	// served fails the cache sync and stops the manager. WatchWaves adds the
	// watch once the kind is served.
	WavesLater bool

	controller controller.Controller
}

// SetupWithManager registers the reconciler with mgr.
func (r *MigrationReconciler) SetupWithManager(mgr ctrl.Manager) error {
	if r.Reader == nil || r.Recorder == nil {
		return errors.New("no API reader or event recorder")
	}
	if err := r.Config.validate(); err != nil {
		return err
	}
	workspace := &unstructured.Unstructured{}
	workspace.SetGroupVersionKind(landing.GVK)
	b := ctrl.NewControllerManagedBy(mgr).Named("migration").
		For(&migrationv1alpha1.Migration{}, builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		Owns(&batchv1.Job{}).
		Owns(&corev1.PersistentVolumeClaim{}).
		Owns(workspace).
		Watches(&migrationv1alpha1.MigrationPlan{}, handler.EnqueueRequestsFromMapFunc(r.migrationsOf))
	if !r.WavesLater {
		b = b.Watches(&migrationv1alpha1.MigrationWave{}, handler.EnqueueRequestsFromMapFunc(r.migrationsOfWave))
	}
	c, err := b.Watches(&corev1.Pod{}, handler.EnqueueRequestsFromMapFunc(migrationOfPod)).Build(r)
	if err != nil {
		return err
	}
	r.controller = c
	return nil
}

// WatchWaves adds the watch of MigrationWave to the controller set up with
// WavesLater, once the API server serves the kind; the controller may already
// run.
func (r *MigrationReconciler) WatchWaves(c cache.Cache) error {
	if r.controller == nil {
		return errors.New("the migration controller is not set up")
	}
	return r.controller.Watch(source.Kind[client.Object](c, &migrationv1alpha1.MigrationWave{},
		handler.EnqueueRequestsFromMapFunc(r.migrationsOfWave)))
}

// migrationOfPod maps a pod of a Job to its Migration: a phase of a rollback
// is left once no pod of its Job runs, and a pod that ends wakes that pass.
func migrationOfPod(_ context.Context, obj client.Object) []reconcile.Request {
	name := obj.GetLabels()[jobs.LabelMigration]
	if name == "" {
		return nil
	}
	return []reconcile.Request{{NamespacedName: types.NamespacedName{Namespace: obj.GetNamespace(), Name: name}}}
}

// migrationsOf maps a MigrationPlan to the Migrations that run it.
func (r *MigrationReconciler) migrationsOf(ctx context.Context, obj client.Object) []reconcile.Request {
	list := &migrationv1alpha1.MigrationList{}
	if err := r.Client.List(ctx, list, client.InNamespace(obj.GetNamespace())); err != nil {
		ctrl.LoggerFrom(ctx).Error(err, "listing the migrations of a plan", "plan", obj.GetName())
		return nil
	}
	var requests []reconcile.Request
	for _, m := range list.Items {
		if m.Spec.Plan == obj.GetName() {
			requests = append(requests, reconcile.Request{NamespacedName: types.NamespacedName{Namespace: m.Namespace, Name: m.Name}})
		}
	}
	return requests
}

func (r *MigrationReconciler) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

// Reconcile runs one pass over a Migration and writes its status when the
// pass changed it.
func (r *MigrationReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	if req.Namespace != r.Config.Namespace {
		return ctrl.Result{}, nil
	}
	mig := &migrationv1alpha1.Migration{}
	if err := r.Client.Get(ctx, req.NamespacedName, mig); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if mig.DeletionTimestamp != nil || !stillActive(mig) {
		return ctrl.Result{}, nil
	}
	before := mig.Status.DeepCopy()
	p := &pass{r: r, mig: mig, now: metav1.NewTime(r.now())}
	err := p.run(ctx)
	mig.Status.ObservedGeneration = mig.Generation
	if !equality.Semantic.DeepEqual(before, &mig.Status) {
		if uerr := r.Client.Status().Update(ctx, mig); uerr != nil {
			return ctrl.Result{}, errors.Join(err, uerr)
		}
	}
	if err != nil {
		return ctrl.Result{}, err
	}
	return ctrl.Result{RequeueAfter: p.wait}, nil
}

// pass is one reconcile of one Migration.
type pass struct {
	r   *MigrationReconciler
	mig *migrationv1alpha1.Migration
	now metav1.Time

	plan     *migrationv1alpha1.MigrationPlan
	provider *migrationv1alpha1.SourceProvider
	networks *migrationv1alpha1.NetworkMap
	storage  *migrationv1alpha1.StorageMap
	// ready says the plan, its provider and both maps were read, and the
	// plan is Ready for its current generation.
	ready bool

	// closing: the acceptance runs in this pass; recorded: it was in the status
	// before this pass, so it may touch what the machines landed.
	closing, recorded bool

	// checked: the stored Migration was read; fresh: this pass works on it.
	checked, fresh bool

	// wait is the soonest time the Migration must be looked at again.
	wait time.Duration

	// held are the machines a switched-off landing holds: each waits for a
	// step that lands it. moduleless are the machines whose rollback, cancel
	// or acceptance waits for the landing module source.
	held, moduleless []string
}

// landingOff says landing is switched off.
func (p *pass) landingOff() bool { return p.r.Config.LandingOff }

// hold keeps m where it is: landing is switched off.
func (p *pass) hold(m *migrationv1alpha1.MachineStatus) { p.held = append(p.held, m.ID) }

// latest says the pass read the stored Migration (once, past the cache); a stale
// pass acts on nothing and looks again soon.
func (p *pass) latest(ctx context.Context) (bool, error) {
	if !p.checked {
		cur := &migrationv1alpha1.Migration{}
		err := p.r.Reader.Get(ctx, client.ObjectKeyFromObject(p.mig), cur)
		switch {
		case notFound(err):
		case err != nil:
			return false, err
		default:
			p.fresh = cur.ResourceVersion == p.mig.ResourceVersion
		}
		p.checked = true
	}
	if !p.fresh {
		p.after(time.Second)
	}
	return p.fresh, nil
}

// after asks for the Migration to be looked at again within d.
func (p *pass) after(d time.Duration) {
	if d < time.Second {
		d = time.Second
	}
	if p.wait == 0 || d < p.wait {
		p.wait = d
	}
}

func (p *pass) run(ctx context.Context) error {
	st := &p.mig.Status
	if st.StartedAt == nil {
		started := p.now
		st.StartedAt = &started
	}
	if err := p.load(ctx); err != nil {
		return err
	}
	if p.plan != nil {
		p.ensureMachines()
	}
	p.recorded = acceptBegun(p.mig)
	p.requests()
	p.closing = p.accepting()
	var errs []error
	for i := range st.VMs {
		m := &st.VMs[i]
		handled, err := p.handle(ctx, m, p.closing)
		if handled {
			if err != nil {
				errs = append(errs, fmt.Errorf("machine %s: %w", m.ID, err))
			}
			continue
		}
		switch m.Phase {
		case migrationv1alpha1.MachinePhasePending:
			if p.landingOff() {
				p.hold(m)
				break
			}
			err = p.prepare(ctx, m)
		case migrationv1alpha1.MachinePhaseInitialCopy, migrationv1alpha1.MachinePhaseSyncing, migrationv1alpha1.MachinePhaseFinalSync,
			migrationv1alpha1.MachinePhaseFencing, migrationv1alpha1.MachinePhaseConverting,
			migrationv1alpha1.MachinePhaseLanding, migrationv1alpha1.MachinePhaseValidating:
			// A plan being validated again empties its machines: a moving
			// machine waits as it is until the plan is Ready, and fails only
			// when the plan, Ready again, no longer lists it or is gone.
			switch {
			case p.plan == nil:
				p.fail(m, "", fmt.Sprintf("the plan %q is gone", p.mig.Spec.Plan))
			case p.landingOff():
				p.hold(m)
			case p.ready:
				err = p.move(ctx, m)
			default:
				p.after(waitPoll)
			}
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("machine %s: %w", m.ID, err))
		}
	}
	if err := p.gather(ctx); err != nil {
		errs = append(errs, err)
	}
	p.conclude()
	p.wakeAtCutover()
	return errors.Join(errs...)
}

// load reads the plan and what it names. A missing object is not an error:
// the pass then moves no machine that needs it.
func (p *pass) load(ctx context.Context) error {
	ns := p.mig.Namespace
	plan := &migrationv1alpha1.MigrationPlan{}
	if err := p.r.Client.Get(ctx, client.ObjectKey{Namespace: ns, Name: p.mig.Spec.Plan}, plan); err != nil {
		return client.IgnoreNotFound(err)
	}
	p.plan = plan
	provider := &migrationv1alpha1.SourceProvider{}
	networks := &migrationv1alpha1.NetworkMap{}
	storage := &migrationv1alpha1.StorageMap{}
	for _, get := range []struct {
		name string
		obj  client.Object
	}{
		{plan.Spec.Provider, provider},
		{plan.Spec.Map.Network, networks},
		{plan.Spec.Map.Storage, storage},
	} {
		if err := p.r.Client.Get(ctx, client.ObjectKey{Namespace: ns, Name: get.name}, get.obj); err != nil {
			return client.IgnoreNotFound(err)
		}
	}
	p.provider, p.networks, p.storage = provider, networks, storage
	ready := meta.FindStatusCondition(plan.Status.Conditions, migrationv1alpha1.ConditionReady)
	p.ready = plan.DeletionTimestamp == nil && ready != nil &&
		ready.Status == metav1.ConditionTrue && ready.ObservedGeneration == plan.Generation
	return nil
}

// ensureMachines adds a Pending entry for every machine the Migration moves:
// those of spec.vms in their order, or every machine of the plan. An entry is
// never removed.
func (p *pass) ensureMachines() {
	ids := p.mig.Spec.VMs
	if len(ids) == 0 {
		for _, vm := range p.plan.Spec.VMs {
			ids = append(ids, vm.ID)
		}
	}
	st := &p.mig.Status
	for _, id := range ids {
		if machine(st, id) != nil {
			continue
		}
		since := p.now
		m := migrationv1alpha1.MachineStatus{ID: id, Phase: migrationv1alpha1.MachinePhasePending, PhaseSince: &since}
		if vm := planVM(p.plan, id); vm != nil {
			m.Name = vm.Name
		}
		st.VMs = append(st.VMs, m)
	}
}

func machine(st *migrationv1alpha1.MigrationStatus, id string) *migrationv1alpha1.MachineStatus {
	for i := range st.VMs {
		if st.VMs[i].ID == id {
			return &st.VMs[i]
		}
	}
	return nil
}

func planVM(plan *migrationv1alpha1.MigrationPlan, id string) *migrationv1alpha1.PlanVM {
	for i := range plan.Spec.VMs {
		if plan.Spec.VMs[i].ID == id {
			return &plan.Spec.VMs[i]
		}
	}
	return nil
}

func (p *pass) setPhase(m *migrationv1alpha1.MachineStatus, phase migrationv1alpha1.MachinePhase) {
	since := p.now
	m.Phase = phase
	m.PhaseSince = &since
}

// fail ends a machine in Failed with the error of the phase it was in.
func (p *pass) fail(m *migrationv1alpha1.MachineStatus, reason migrationv1alpha1.MachineErrorReason, message string) {
	m.Error = &migrationv1alpha1.MachineError{Phase: m.Phase, Reason: reason, Message: cut(message)}
	p.setPhase(m, migrationv1alpha1.MachinePhaseFailed)
}

func early(phase migrationv1alpha1.MachinePhase) bool {
	switch phase {
	case migrationv1alpha1.MachinePhasePending, migrationv1alpha1.MachinePhaseInitialCopy, migrationv1alpha1.MachinePhaseSyncing:
		return true
	}
	return false
}

// conclude sets the phase of the Migration and its conditions from its
// machines.
func (p *pass) conclude() {
	st := &p.mig.Status
	moving, cutting, failed, busy, rolling := false, false, false, false, false
	landed, accepted, rolledBack, canceled := 0, 0, 0, 0
	for _, m := range st.VMs {
		moving = moving || early(m.Phase)
		cutting = cutting || cuttingOver(m.Phase)
		failed = failed || m.Phase == migrationv1alpha1.MachinePhaseFailed
		busy = busy || (m.Error != nil && m.Error.Reason == migrationv1alpha1.ReasonMachineBusy)
		switch m.Phase {
		case migrationv1alpha1.MachinePhaseLanded:
			landed++
		case migrationv1alpha1.MachinePhaseAccepted:
			accepted++
		case migrationv1alpha1.MachinePhaseRolledBack:
			rolledBack++
		case migrationv1alpha1.MachinePhaseCanceled:
			canceled++
		case migrationv1alpha1.MachinePhaseRollingBack:
			rolling = true
		}
	}
	n := len(st.VMs)
	switch {
	case n == 0:
		st.Phase = migrationv1alpha1.MigrationPhasePending
	case rolling:
		// A rollback ends when the last machine's rollback ends.
		st.Phase = migrationv1alpha1.MigrationPhaseRollingBack
		st.CompletedAt = nil
	case cutting:
		// A group is cut over, whatever the other machines do: its sources
		// are being powered off.
		st.Phase = migrationv1alpha1.MigrationPhaseCuttingOver
	case moving:
		st.Phase = migrationv1alpha1.MigrationPhaseRunning
	case failed:
		st.Phase = migrationv1alpha1.MigrationPhaseFailed
		p.complete()
	case accepted > 0 && accepted+canceled == n:
		st.Phase = migrationv1alpha1.MigrationPhaseAccepted
		if st.AcceptedBy == "" {
			st.AcceptedBy, _ = requester(p.mig, "accept")
		}
		p.complete()
	case rolledBack+canceled == n && (rolledBack > 0 || rollbackRequested(p.mig)):
		st.Phase = migrationv1alpha1.MigrationPhaseRolledBack
		p.complete()
	case canceled == n:
		st.Phase = migrationv1alpha1.MigrationPhaseCanceled
		p.complete()
	case landed > 0 && landed+accepted+canceled == n:
		st.Phase = migrationv1alpha1.MigrationPhaseLanded
	case landed > 0:
		// A group landed and another waits for its turn: the cutover runs
		// from the first fence to the last probe.
		st.Phase = migrationv1alpha1.MigrationPhaseCuttingOver
	default:
		st.Phase = migrationv1alpha1.MigrationPhaseAwaitingCutover
	}
	p.window(landed, rolling)

	status, reason, message := metav1.ConditionFalse, ReasonProgressing, "the machines are being prepared and copied"
	switch {
	case p.plan == nil:
		reason, message = ReasonPlanNotFound, fmt.Sprintf("the plan %q is not found", p.mig.Spec.Plan)
	case busy:
		reason, message = string(migrationv1alpha1.ReasonMachineBusy), "another Migration holds a machine: "+strings.Join(p.ids(func(m migrationv1alpha1.MachineStatus) bool {
			return m.Error != nil && m.Error.Reason == migrationv1alpha1.ReasonMachineBusy
		}), ", ")
	case len(p.moduleless) > 0:
		reason, message = ReasonLandingModuleUnknown, "landing is switched off and landing.moduleSource is empty: the landing rule refuses every change of a landed Workspace, so the rollback, cancel or acceptance of "+strings.Join(p.moduleless, ", ")+" cannot run; set landing.moduleSource to the module that landed them"
	case rollbackFailed(p.mig):
		reason, message = ReasonRollbackFailed, "a rollback failed: "+strings.Join(p.ids(func(m migrationv1alpha1.MachineStatus) bool { return failedRollback(&m) }), ", ")+" (each machine's error says what it saw and where the machine runs)"
	case failed:
		reason, message = ReasonMachineFailed, "failed machines: "+strings.Join(p.ids(func(m migrationv1alpha1.MachineStatus) bool {
			return m.Phase == migrationv1alpha1.MachinePhaseFailed
		}), ", ")
	case st.Phase == migrationv1alpha1.MigrationPhaseRollingBack:
		reason, message = ReasonRollingBack, "the machines are being rolled back to their sources"
	case len(p.held) > 0:
		reason, message = ReasonLandingOff, "landing is switched off (landing.enabled is false): no machine is prepared, copied or cut over; waiting: "+strings.Join(p.held, ", ")+"; roll the Migration back (spec.rollback) or switch landing on"
	case st.Phase == migrationv1alpha1.MigrationPhaseAccepted:
		status, reason, message = metav1.ConditionTrue, ReasonAccepted, "every machine was accepted where it landed"
	case st.Phase == migrationv1alpha1.MigrationPhaseRolledBack:
		status, reason, message = metav1.ConditionTrue, ReasonRolledBack, "every machine was rolled back: the sources run again"
	case st.Phase == migrationv1alpha1.MigrationPhaseCanceled:
		status, reason, message = metav1.ConditionTrue, ReasonCanceled, "every machine was canceled before its cutover"+asked(p.mig, "cancel")
	case st.Phase == migrationv1alpha1.MigrationPhaseLanded:
		status, reason, message = metav1.ConditionTrue, ReasonLanded, "every machine landed"
	case st.Phase == migrationv1alpha1.MigrationPhaseAwaitingCutover:
		status, reason, message = metav1.ConditionTrue, ReasonAwaitingCutover, "every machine awaits the cutover"
	case st.Phase == migrationv1alpha1.MigrationPhaseCuttingOver:
		reason, message = ReasonCuttingOver, "the machines are being cut over"
	case !p.ready:
		reason, message = ReasonPlanNotReady, fmt.Sprintf("the plan %q is being validated, or it, its provider or a map is not ready: the machines wait", p.mig.Spec.Plan)
	}
	p.set(migrationv1alpha1.ConditionReady, status, reason, message)

	if p.plan != nil && p.plan.Spec.Type == migrationv1alpha1.MigrationTypeWarm {
		p.lag()
	}
}

// lag raises SyncLagging when the newest good cycle of a synchronising
// machine is older than lagAlarmFactor intervals.
func (p *pass) lag() {
	interval, factor := p.interval(), time.Duration(defaultLagAlarmFactor)
	if w := p.plan.Spec.Warm; w != nil && w.LagAlarmFactor > 0 {
		factor = time.Duration(w.LagAlarmFactor)
	}
	limit := factor * interval
	var late []string
	for _, m := range p.mig.Status.VMs {
		if m.Phase != migrationv1alpha1.MachinePhaseSyncing || m.LastSyncAt == nil {
			continue
		}
		age := p.now.Sub(m.LastSyncAt.Time)
		if age > limit {
			late = append(late, m.ID)
			continue
		}
		p.after(limit - age + time.Second)
	}
	if len(late) > 0 {
		p.set(migrationv1alpha1.ConditionSyncLagging, metav1.ConditionTrue, ReasonCycleOverdue,
			fmt.Sprintf("no good cycle for more than %s: %s", limit, strings.Join(late, ", ")))
		return
	}
	p.set(migrationv1alpha1.ConditionSyncLagging, metav1.ConditionFalse, ReasonInSync, "every synchronising machine had a good cycle in time")
}

// interval is the time between the end of one cycle and the start of the next.
func (p *pass) interval() time.Duration {
	minutes := defaultIntervalMinutes
	if w := p.plan.Spec.Warm; w != nil && w.PrecopyIntervalMinutes > 0 {
		minutes = int(w.PrecopyIntervalMinutes)
	}
	return time.Duration(minutes) * time.Minute
}

func (p *pass) ids(keep func(migrationv1alpha1.MachineStatus) bool) []string {
	var ids []string
	for _, m := range p.mig.Status.VMs {
		if keep(m) {
			ids = append(ids, m.ID)
		}
	}
	sort.Strings(ids)
	return ids
}

func (p *pass) set(conditionType string, status metav1.ConditionStatus, reason, message string) {
	meta.SetStatusCondition(&p.mig.Status.Conditions, metav1.Condition{
		Type:               conditionType,
		Status:             status,
		Reason:             reason,
		Message:            cut(message),
		ObservedGeneration: p.mig.Generation,
		LastTransitionTime: p.now,
	})
}

// owned says obj is controlled by the Migration.
func (p *pass) owned(obj metav1.Object) bool {
	ref := metav1.GetControllerOf(obj)
	return ref != nil && ref.UID == p.mig.UID
}

func notFound(err error) bool { return apierrors.IsNotFound(err) }
