package migration

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	migrationv1alpha1 "github.com/openova-io/openova/products/vm-migration/api/v1alpha1"
	"github.com/openova-io/openova/products/vm-migration/internal/jobs"
	"github.com/openova-io/openova/products/vm-migration/internal/landing"
	"github.com/openova-io/openova/products/vm-migration/internal/probe"
	"github.com/openova-io/openova/products/vm-migration/internal/result"
)

// The steps of a rollback and a cancel, and the requester annotation.
const (
	unfenceStep           = "unfence"
	sourceProbeStep       = "source-probe"
	refenceStep           = "refence"
	cancelStep            = "r-cancel"
	requestedByAnnotation = "catalyst.openova.io/requested-by"
)

// The reasons of the conditions once a Migration is accepted, rolled back or canceled.
const (
	ReasonAccepted        = "Accepted"
	ReasonRollingBack     = "RollingBack"
	ReasonRolledBack      = "RolledBack"
	ReasonRollbackFailed  = "RollbackFailed"
	ReasonCanceled        = "Canceled"
	ReasonAlreadyAccepted = "AlreadyAccepted"
)

// failedRollback says the rollback of the machine failed; that is final.
func failedRollback(m *migrationv1alpha1.MachineStatus) bool {
	return m.Phase == migrationv1alpha1.MachinePhaseFailed && m.Error != nil && m.Error.Phase == migrationv1alpha1.MachinePhaseRollingBack
}

func rollbackFailed(mig *migrationv1alpha1.Migration) bool {
	return slices.ContainsFunc(mig.Status.VMs, func(m migrationv1alpha1.MachineStatus) bool { return failedRollback(&m) })
}

// requester names who last set a field of the spec (or the key of a map field)
// and when, from the managed fields; the annotation's name only stands beside
// it, marked not attested.
func requester(mig *migrationv1alpha1.Migration, field string, key ...string) (string, *metav1.Time) {
	var who string
	var at *metav1.Time
	for _, e := range mig.ManagedFields {
		if e.Subresource != "" || e.FieldsV1 == nil || e.Time == nil {
			continue
		}
		var fields map[string]json.RawMessage
		if json.Unmarshal(e.FieldsV1.Raw, &fields) != nil {
			continue
		}
		var spec map[string]json.RawMessage
		if json.Unmarshal(fields["f:spec"], &spec) != nil {
			continue
		}
		if _, ok := spec["f:"+field]; !ok {
			continue
		}
		if len(key) > 0 {
			var keys map[string]json.RawMessage
			if json.Unmarshal(spec["f:"+field], &keys) != nil {
				continue
			}
			if _, ok := keys["f:"+key[0]]; !ok {
				continue
			}
		}
		if at == nil || e.Time.After(at.Time) {
			who, at = e.Manager, e.Time
		}
	}
	switch name := mig.Annotations[requestedByAnnotation]; {
	case name == "":
	case who == "":
		who = name + " (not attested)"
	default:
		who += ", for " + name + " (not attested)"
	}
	return who, at
}

// asked says who asked for the spec field's request, and when, or nothing.
func asked(mig *migrationv1alpha1.Migration, field string) string {
	on := map[string]bool{"accept": mig.Spec.Accept, "rollback": rollbackRequested(mig), "cancel": len(mig.Spec.Cancel) > 0, "resolve": len(mig.Spec.Resolve) > 0}
	who, at := requester(mig, field)
	switch {
	case !on[field], who == "":
		return ""
	case at == nil:
		return " (asked by " + who + ")"
	}
	return " (asked by " + who + " at " + at.UTC().Format(time.RFC3339) + ")"
}

// sourceInputs runs a copy tool command against the machine's source.
func (p *pass) sourceInputs(m *migrationv1alpha1.MachineStatus, command string, extra ...string) jobs.Inputs {
	args := append([]string{command}, p.sourceArgs()...)
	args = append(append(args, "--vm", m.ID, "--migration", p.mig.Name), extra...)
	return jobs.Inputs{HashKey: p.hashKey(m.ID), VM: m.ID, Host: p.provider.Name, Provider: p.provider.Name, Args: args}
}

// direct reads through the uncached reader and writes through the client.
type direct struct {
	client.Client
	reader client.Reader
}

func (d direct) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	return d.reader.Get(ctx, key, obj, opts...)
}

func (d direct) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	return d.reader.List(ctx, list, opts...)
}

// beforeFence says the source of a machine in this phase was never fenced.
func beforeFence(phase migrationv1alpha1.MachinePhase) bool {
	switch phase {
	case "", migrationv1alpha1.MachinePhasePending, migrationv1alpha1.MachinePhaseInitialCopy,
		migrationv1alpha1.MachinePhaseSyncing, migrationv1alpha1.MachinePhaseAwaitingCutover:
		return true
	}
	return false
}

// toCancel says the machine takes a cancel: the spec lists it, or asks for a
// rollback, and its source was never fenced.
func toCancel(mig *migrationv1alpha1.Migration, m *migrationv1alpha1.MachineStatus) bool {
	if !slices.Contains(mig.Spec.Cancel, m.ID) && !rollbackRequested(mig) {
		return false
	}
	if beforeFence(m.Phase) {
		return true
	}
	return m.Phase == migrationv1alpha1.MachinePhaseFailed && m.Error != nil && beforeFence(m.Error.Phase)
}

func rollbackRequested(mig *migrationv1alpha1.Migration) bool {
	return mig.Spec.Rollback != nil && mig.Spec.Rollback.Requested
}

func anyAccepted(mig *migrationv1alpha1.Migration) bool {
	return slices.ContainsFunc(mig.Status.VMs, func(m migrationv1alpha1.MachineStatus) bool { return m.Phase == migrationv1alpha1.MachinePhaseAccepted })
}

// stillActive says the reconciler still moves a Migration in this state.
func stillActive(mig *migrationv1alpha1.Migration) bool {
	switch mig.Status.Phase {
	case "", migrationv1alpha1.MigrationPhasePending, migrationv1alpha1.MigrationPhaseRunning, migrationv1alpha1.MigrationPhaseAwaitingCutover,
		migrationv1alpha1.MigrationPhaseCuttingOver, migrationv1alpha1.MigrationPhaseLanded, migrationv1alpha1.MigrationPhaseRollingBack:
		return true
	case migrationv1alpha1.MigrationPhaseAccepted:
		// A rollback asked after the acceptance is answered once.
		c := meta.FindStatusCondition(mig.Status.Conditions, migrationv1alpha1.ConditionRollbackOpen)
		return rollbackRequested(mig) && (c == nil || c.Reason != ReasonAlreadyAccepted)
	case migrationv1alpha1.MigrationPhaseFailed:
	default:
		return false
	}
	if rollbackRequested(mig) && !anyAccepted(mig) && !rollbackFailed(mig) {
		return true
	}
	cutting, failedInCutover := false, false
	for i := range mig.Status.VMs {
		m := &mig.Status.VMs[i]
		switch {
		case m.Phase == migrationv1alpha1.MachinePhaseRollingBack, toCancel(mig, m):
			return true
		case m.Phase == migrationv1alpha1.MachinePhaseLanded, cuttingOver(m.Phase):
			cutting = true
		case m.Phase == migrationv1alpha1.MachinePhaseFailed && m.Error != nil && cuttingOver(m.Error.Phase):
			failedInCutover = true
		}
	}
	return failedInCutover && (cutting || mig.Spec.Rehearsal)
}

// acceptBegun says the acceptance has begun; it then runs to its end.
func acceptBegun(mig *migrationv1alpha1.Migration) bool {
	if anyAccepted(mig) {
		return true
	}
	c := meta.FindStatusCondition(mig.Status.Conditions, migrationv1alpha1.ConditionRollbackOpen)
	return c != nil && c.Status == metav1.ConditionFalse && (c.Reason == ReasonAccepted || c.Reason == ReasonAlreadyAccepted)
}

// accepting says the acceptance runs in this pass: it is asked or begun, and
// every machine not canceled has landed (none is being rolled back).
func (p *pass) accepting() bool {
	if p.mig.Spec.Rehearsal || (!p.mig.Spec.Accept && !acceptBegun(p.mig)) {
		return false
	}
	done := 0
	for i := range p.mig.Status.VMs {
		switch p.mig.Status.VMs[i].Phase {
		case migrationv1alpha1.MachinePhaseLanded, migrationv1alpha1.MachinePhaseAccepted:
			done++
		case migrationv1alpha1.MachinePhaseCanceled:
		default:
			return false
		}
	}
	return done > 0
}

// accepted says the Migration is accepted or being accepted.
func (p *pass) accepted() bool {
	return anyAccepted(p.mig) || p.accepting()
}

// rollBack starts the rollback of a machine, never again after it failed.
func (p *pass) rollBack(m *migrationv1alpha1.MachineStatus) {
	switch m.Phase {
	case migrationv1alpha1.MachinePhaseAccepted, migrationv1alpha1.MachinePhaseRolledBack,
		migrationv1alpha1.MachinePhaseCanceled, migrationv1alpha1.MachinePhaseRollingBack:
		return
	}
	if failedRollback(m) {
		return
	}
	origin := m.Phase
	if m.Phase == migrationv1alpha1.MachinePhaseFailed && m.Error != nil {
		origin = m.Error.Phase
	}
	if m.Fence == nil && beforeFence(origin) {
		m.Fence = &migrationv1alpha1.Fence{State: migrationv1alpha1.FenceStateNone}
	}
	p.setPhase(m, migrationv1alpha1.MachinePhaseRollingBack)
	p.after(time.Second)
}

// requests turns the spec, a cutover failure of a group member and a landed
// rehearsal into rollbacks.
func (p *pass) requests() {
	vms := p.mig.Status.VMs
	if rollbackRequested(p.mig) {
		if !p.accepted() {
			for i := range vms {
				if !toCancel(p.mig, &vms[i]) {
					p.rollBack(&vms[i])
				}
			}
		}
		return
	}
	if p.plan != nil {
		for i := range vms {
			m := &vms[i]
			if m.Phase != migrationv1alpha1.MachinePhaseFailed || m.Error == nil || !cuttingOver(m.Error.Phase) {
				continue
			}
			group := p.group(m.ID)
			for j := range vms {
				if p.group(vms[j].ID) == group && (cuttingOver(vms[j].Phase) || vms[j].Phase == migrationv1alpha1.MachinePhaseLanded) {
					p.rollBack(&vms[j])
				}
			}
		}
	}
	if p.mig.Spec.Rehearsal {
		for i := range vms {
			m := &vms[i]
			if m.Phase == migrationv1alpha1.MachinePhaseLanded ||
				m.Phase == migrationv1alpha1.MachinePhaseFailed && m.Error != nil && cuttingOver(m.Error.Phase) {
				p.rollBack(m)
			}
		}
	}
}

// rehearse converts a rehearsal machine without fencing the source.
func (p *pass) rehearse(m *migrationv1alpha1.MachineStatus) {
	started := p.now
	m.Downtime = &migrationv1alpha1.Downtime{StartedAt: &started}
	p.setPhase(m, migrationv1alpha1.MachinePhaseConverting)
	p.after(time.Second)
}

// handle moves a canceled, rolled back, accepted or rehearsed machine.
func (p *pass) handle(ctx context.Context, m *migrationv1alpha1.MachineStatus, accepting bool) (bool, error) {
	if rb := m.Rollback; rb != nil && rbEnded(rb.Phase) && m.Phase != migrationv1alpha1.MachinePhaseRollingBack {
		// A decision written after the rollback ended is refused too.
		p.decide(m, rb)
	}
	asked := toCancel(p.mig, m) || m.Phase == migrationv1alpha1.MachinePhaseRollingBack ||
		(m.Phase == migrationv1alpha1.MachinePhaseLanded && accepting)
	if asked && p.landingOff() && strings.TrimSpace(p.r.Config.ModuleSource) == "" {
		// The landing rule admits a change of a landed Workspace only while
		// the module source names the module that landed it.
		p.moduleless = append(p.moduleless, m.ID)
		return true, nil
	}
	switch {
	case toCancel(p.mig, m):
		return true, p.cancel(ctx, m)
	case m.Phase == migrationv1alpha1.MachinePhaseRollingBack:
		return true, p.rollback(ctx, m)
	case m.Phase == migrationv1alpha1.MachinePhaseLanded && accepting:
		return true, p.accept(ctx, m)
	case m.Phase == migrationv1alpha1.MachinePhaseAwaitingCutover && p.mig.Spec.Rehearsal && !p.landingOff():
		// With landing off the rehearsal waits, held by gather.
		p.rehearse(m)
		return true, nil
	case m.Phase == migrationv1alpha1.MachinePhaseAccepted, m.Phase == migrationv1alpha1.MachinePhaseRolledBack,
		m.Phase == migrationv1alpha1.MachinePhaseCanceled:
		return true, nil
	}
	return false, nil
}

// complete stamps the end of the Migration once.
func (p *pass) complete() {
	if p.mig.Status.CompletedAt == nil {
		done := p.now
		p.mig.Status.CompletedAt = &done
	}
}

// window sets RollbackOpen: open from the first landing to the acceptance.
func (p *pass) window(landed int, rolling bool) {
	st := &p.mig.Status
	closed := func(reason, message string) {
		p.set(migrationv1alpha1.ConditionRollbackOpen, metav1.ConditionFalse, reason, message)
	}
	switch {
	case p.closing || st.Phase == migrationv1alpha1.MigrationPhaseAccepted:
		if rollbackRequested(p.mig) {
			closed(ReasonAlreadyAccepted, "a rollback was asked after the acceptance and is ignored"+asked(p.mig, "rollback")+": the machines stay where they landed")
			return
		}
		closed(ReasonAccepted, "the Migration is accepted"+asked(p.mig, "accept")+": its machines stay where they landed and it cannot be rolled back")
	case rollbackFailed(p.mig):
		var why []string
		for i := range st.VMs {
			if m := &st.VMs[i]; failedRollback(m) {
				why = append(why, m.ID+": "+m.Error.Message)
			}
		}
		closed(ReasonRollbackFailed, "the rollback failed"+asked(p.mig, "rollback")+": "+strings.Join(why, "; "))
	case rolling:
		var waiting []string
		for i := range st.VMs {
			if rb := st.VMs[i].Rollback; rb != nil && rb.Phase == rbNeedsAPerson {
				waiting = append(waiting, st.VMs[i].ID)
			}
		}
		message := "the Migration is being rolled back" + asked(p.mig, "rollback") +
			": the targets stop, the sources come back and are checked, then the targets are destroyed"
		if len(waiting) > 0 {
			message += "; a person decides (spec.resolve) for: " + strings.Join(waiting, ", ")
		}
		closed(ReasonRollingBack, message)
	case st.Phase == migrationv1alpha1.MigrationPhaseRolledBack:
		closed(ReasonRolledBack, "the Migration was rolled back"+asked(p.mig, "rollback")+": the sources run again")
	case landed > 0:
		p.set(migrationv1alpha1.ConditionRollbackOpen, metav1.ConditionTrue, ReasonLanded,
			"a machine landed: its source stays fenced and the Migration can be rolled back")
	}
}

// stuck records why a step cannot go on, keeping an earlier phase's error.
func (p *pass) stuck(m *migrationv1alpha1.MachineStatus, message string) {
	if m.Error == nil || m.Error.Phase == m.Phase {
		m.Error = &migrationv1alpha1.MachineError{Phase: m.Phase, Message: cut(message)}
	}
	p.after(waitPoll)
}

// step runs a Job of the machine and returns its result once it finished.
func (p *pass) step(ctx context.Context, role, step string, in jobs.Inputs) (*jobResult, error) {
	job, res, err := p.outcome(ctx, in.HashKey, step)
	switch {
	case err != nil:
		return nil, err
	case job == nil:
		p.after(waitPoll)
		_, err := p.r.startJob(ctx, p.mig, role, step, in)
		return nil, err
	case res == nil:
		p.after(waitPoll)
	}
	return res, nil
}

// dropJobs deletes the Jobs of a machine in these roles.
func (p *pass) dropJobs(ctx context.Context, hashKey string, roles ...string) error {
	prefix := "mig-" + jobs.Hash(hashKey) + "-"
	list := &batchv1.JobList{}
	if err := p.r.Reader.List(ctx, list, client.InNamespace(p.r.Config.Namespace), client.HasLabels{jobs.LabelMigration}); err != nil {
		return err
	}
	for i := range list.Items {
		job := &list.Items[i]
		role := job.Spec.Template.Labels[jobs.LabelRole]
		if !strings.HasPrefix(job.Name, prefix) || !slices.Contains(roles, role) || !p.owned(job) {
			continue
		}
		if err := p.r.Client.Delete(ctx, job, client.PropagationPolicy(metav1.DeletePropagationBackground)); client.IgnoreNotFound(err) != nil {
			return err
		}
	}
	return nil
}

// releaseWorkspace releases the landed machine, destroyed or kept, and says
// whether the Workspace is gone.
func (p *pass) releaseWorkspace(ctx context.Context, m *migrationv1alpha1.MachineStatus, destroy bool) (bool, error) {
	key := client.ObjectKey{Namespace: p.mig.Namespace, Name: landing.Name(p.mig.Name, m.ID, p.mig.Spec.Rehearsal)}
	ws := &unstructured.Unstructured{}
	ws.SetGroupVersionKind(landing.GVK)
	err := p.r.Reader.Get(ctx, key, ws)
	switch {
	case notFound(err):
		m.Workspace = ""
		return true, nil
	case err != nil:
		return false, err
	case !p.owned(ws):
		m.Workspace = ""
		return true, nil
	}
	err = landing.Release(ctx, direct{Client: p.r.Client, reader: p.r.Reader}, key, destroy)
	switch {
	case errors.Is(err, landing.ErrReleasePending):
		p.after(waitPoll)
		return false, nil
	case err != nil:
		return false, err
	}
	m.Workspace = ""
	return true, nil
}

// ours says the volume is free or bound to the claim of the machine.
func ours(pv *corev1.PersistentVolume, namespace, claim string) bool {
	ref := pv.Spec.ClaimRef
	return ref == nil || ref.Namespace == namespace && ref.Name == claim
}

// reclaim sets the reclaim policy of a volume of the machine.
func (p *pass) reclaim(ctx context.Context, name, claim string, policy corev1.PersistentVolumeReclaimPolicy) error {
	if name == "" {
		return nil
	}
	pv := &corev1.PersistentVolume{}
	err := p.r.Reader.Get(ctx, client.ObjectKey{Name: name}, pv)
	switch {
	case notFound(err):
		return nil
	case err != nil:
		return err
	case !ours(pv, p.r.Config.Namespace, claim), pv.Spec.PersistentVolumeReclaimPolicy == policy:
		return nil
	}
	base := pv.DeepCopy()
	pv.Spec.PersistentVolumeReclaimPolicy = policy
	return p.r.Client.Patch(ctx, pv, client.MergeFrom(base))
}

// giveBack deletes the claims and volumes of the machine with their disks.
func (p *pass) giveBack(ctx context.Context, m *migrationv1alpha1.MachineStatus) error {
	for i := range m.Disks {
		d := &m.Disks[i]
		claim := jobs.ClaimName(p.hashKey(m.ID), d.Key)
		pvc := &corev1.PersistentVolumeClaim{}
		err := p.r.Reader.Get(ctx, client.ObjectKey{Namespace: p.r.Config.Namespace, Name: claim}, pvc)
		switch {
		case notFound(err):
		case err != nil:
			return err
		default:
			if err := p.reclaim(ctx, pvc.Spec.VolumeName, claim, corev1.PersistentVolumeReclaimDelete); err != nil {
				return err
			}
			if err := p.r.Client.Delete(ctx, pvc); client.IgnoreNotFound(err) != nil {
				return err
			}
		}
		if err := p.reclaim(ctx, d.Volume, claim, corev1.PersistentVolumeReclaimDelete); err != nil {
			return err
		}
		d.Claim, d.Volume = "", ""
	}
	return nil
}

// The rollback of a machine is one state machine whose position is the field
// status.vms[].rollback.phase. A pass does the one action of the phase and
// moves it by a status write that carries the resource version. A Job is an
// effect of its phase, recorded with it and with the phase's generation. Only
// a verdict moves a phase: the provider answered and the action was done or
// refused. No answer (the source could not be reached, the Job could not run
// or was gone before its outcome was read) keeps the phase, and its action is
// tried again after a delay that grows up to rbMostDelay. A phase is left only
// once no pod of its Job can still act, so no try acts after the phase was
// left, also not after a person's answer. Each entry into NeedsAPerson asks a
// new question (rollback.ask, its id the phase's generation); NeedsAPerson
// tries the refence again at rbMostDelay and is left when one succeeds or by
// an answer that names the open question. Neither answer acts on a person's
// word alone: source-is-on goes to Probing, and only a probe of the source's
// address that answers leads to DestroyDecided, one with no answer fences the
// source again; source-is-off goes to CheckingSourceOff, and only a probe with
// no answer starts the target again, one that answers refuses the entry and
// asks a new question. Those loops are the only way a phase is entered twice,
// each time after no pod of the phase acts.
const (
	rbStoppingTarget         = migrationv1alpha1.RollbackPhaseStoppingTarget
	rbUnfencingSource        = migrationv1alpha1.RollbackPhaseUnfencingSource
	rbProbing                = migrationv1alpha1.RollbackPhaseProbing
	rbDestroyDecided         = migrationv1alpha1.RollbackPhaseDestroyDecided
	rbDestroying             = migrationv1alpha1.RollbackPhaseDestroying
	rbRolledBack             = migrationv1alpha1.RollbackPhaseRolledBack
	rbUndoingRefencingSource = migrationv1alpha1.RollbackPhaseUndoingRefencingSource
	rbUndoingStartingTarget  = migrationv1alpha1.RollbackPhaseUndoingStartingTarget
	rbRollbackFailed         = migrationv1alpha1.RollbackPhaseRollbackFailed
	rbNeedsAPerson           = migrationv1alpha1.RollbackPhaseNeedsAPerson
	rbCheckingSourceOff      = migrationv1alpha1.RollbackPhaseCheckingSourceOff
)

// rbEvent ends the action of a phase: it is done, it failed, or a person
// decided on a machine that needs one.
type rbEvent int

const (
	rbDone rbEvent = iota
	rbFail
	rbSourceOff
	rbSourceOn
)

// The delays before the action of a phase is tried again after no answer.
const (
	rbFirstDelay = 30 * time.Second
	rbMostDelay  = 10 * time.Minute
)

// rbDelay is the delay before attempt n+1 of the phase; NeedsAPerson tries
// again at the most delay.
func rbDelay(phase migrationv1alpha1.RollbackPhase, n int32) time.Duration {
	d := rbFirstDelay
	for i := int32(1); i < n && d < rbMostDelay; i++ {
		d *= 2
	}
	if phase == rbNeedsAPerson || d > rbMostDelay {
		d = rbMostDelay
	}
	return d
}

type rbEdge struct {
	from migrationv1alpha1.RollbackPhase
	on   rbEvent
}

// rbNext is every move of the rollback; a terminal phase has none.
var rbNext = map[rbEdge]migrationv1alpha1.RollbackPhase{
	{rbStoppingTarget, rbDone}:         rbUnfencingSource,
	{rbUnfencingSource, rbDone}:        rbProbing,
	{rbUnfencingSource, rbFail}:        rbUndoingRefencingSource,
	{rbProbing, rbDone}:                rbDestroyDecided,
	{rbProbing, rbFail}:                rbUndoingRefencingSource,
	{rbDestroyDecided, rbDone}:         rbDestroying,
	{rbDestroying, rbDone}:             rbRolledBack,
	{rbUndoingRefencingSource, rbDone}: rbUndoingStartingTarget,
	{rbUndoingRefencingSource, rbFail}: rbNeedsAPerson,
	{rbUndoingStartingTarget, rbDone}:  rbRollbackFailed,
	{rbNeedsAPerson, rbDone}:           rbUndoingStartingTarget,
	{rbNeedsAPerson, rbSourceOff}:      rbCheckingSourceOff,
	{rbNeedsAPerson, rbSourceOn}:       rbProbing,
	{rbCheckingSourceOff, rbDone}:      rbNeedsAPerson,
	{rbCheckingSourceOff, rbFail}:      rbUndoingStartingTarget,
}

// rbJobs is the step of the Job a phase runs; the others act through the API.
var rbJobs = map[migrationv1alpha1.RollbackPhase]string{
	rbUnfencingSource:        unfenceStep,
	rbProbing:                sourceProbeStep,
	rbUndoingRefencingSource: refenceStep,
	rbNeedsAPerson:           refenceStep,
	rbCheckingSourceOff:      sourceProbeStep,
}

// rbProbes are the phases whose Job probes the source's address: only a
// reason of the probe package's no-answer class is a verdict; every other
// end is a probe that could not try. In CheckingSourceOff the verdict also
// needs the provider's reading that the source is powered off.
var rbProbes = map[migrationv1alpha1.RollbackPhase]bool{rbProbing: true, rbCheckingSourceOff: true}

// rbQuestion is what NeedsAPerson asks.
const rbQuestion = "is the source machine powered off (source-is-off) or running (source-is-on)? " +
	"Write spec.resolve[<machine>] = {choice, ask: <this id>}"

// rbDecided is the event of a person's decision.
var rbDecided = map[migrationv1alpha1.RollbackDecision]rbEvent{
	migrationv1alpha1.RollbackDecisionSourceIsOff: rbSourceOff,
	migrationv1alpha1.RollbackDecisionSourceIsOn:  rbSourceOn,
}

// rbFailWhy says what a failure of a forward phase means.
var rbFailWhy = map[migrationv1alpha1.RollbackPhase]string{
	rbUnfencingSource: "the source could not be unfenced",
	rbProbing:         "the source does not answer on its own address",
}

// rbEnded says the rollback is in a terminal phase.
func rbEnded(phase migrationv1alpha1.RollbackPhase) bool {
	return phase == rbRolledBack || phase == rbRollbackFailed
}

// rbJobState is what reading the Job of a phase found: still running, no
// answer, or a verdict.
type rbJobState int

const (
	rbRunning rbJobState = iota
	rbUnreached
	rbSucceeded
	rbFailed
)

// rbAct is the result of a phase that runs no Job: done, not yet, or no
// answer, to try again later.
type rbAct struct {
	done  bool
	note  string
	retry string
}

// rbWorld is what the phases act on: the cluster, or a model in the tests.
type rbWorld interface {
	fresh(ctx context.Context) (bool, error)
	act(ctx context.Context, phase migrationv1alpha1.RollbackPhase) (rbAct, error)
	startJob(ctx context.Context, phase migrationv1alpha1.RollbackPhase) (string, error)
	readJob(ctx context.Context, phase migrationv1alpha1.RollbackPhase) (rbJobState, string, error)
	// clear deletes the Job of the phase, its pods first, and says whether
	// no pod of it can still act.
	clear(ctx context.Context, phase migrationv1alpha1.RollbackPhase) (bool, error)
	// wake asks for a pass after d.
	wake(d time.Duration)
	// refused says a person's entry was not followed, and why.
	refused(reason string)
}

// advance does the one action of rb's phase and says whether the phase moved.
func advance(ctx context.Context, w rbWorld, rb *migrationv1alpha1.MachineRollback, now metav1.Time) (bool, error) {
	if rbEnded(rb.Phase) {
		return false, nil
	}
	if ok, err := w.fresh(ctx); !ok || err != nil {
		return false, err
	}
	on, note := rbDone, ""
	if _, runs := rbJobs[rb.Phase]; runs {
		ours := rb.Job != nil && rb.Job.Phase == rb.Phase && rb.Job.Generation == rb.Generation
		if ours && rb.Job.Outcome == "" {
			// The outcome is stored before its Job is deleted, so a status
			// write that is cut loses no verdict.
			return false, readOutcome(ctx, w, rb, now)
		}
		switch {
		case ours && rb.Job.Outcome == migrationv1alpha1.RollbackJobOutcomeSucceeded:
		case rb.Phase == rbNeedsAPerson && rb.Decision != nil:
			// A decision written while a try runs waits for its outcome; a
			// refence that succeeds first wins over it. move clears the try
			// before the decision is followed.
			on = rbDecided[rb.Decision.Choice]
		case ours && rb.Job.Outcome == migrationv1alpha1.RollbackJobOutcomeFailed && rb.Phase != rbNeedsAPerson:
			on, note = rbFail, rb.Job.Message
		default:
			return false, restart(ctx, w, rb, now)
		}
	} else {
		if waiting(w, rb, now) {
			return false, nil
		}
		a, err := w.act(ctx, rb.Phase)
		switch {
		case err != nil:
			return false, err
		case a.retry != "":
			retryLater(w, rb, a.retry, now)
			return false, nil
		case !a.done:
			return false, nil
		}
		note = a.note
	}
	return move(ctx, w, rb, on, note, now)
}

// readOutcome records the outcome of the phase's Job once it ended; the next
// pass acts on it. No answer, and a failed refence in NeedsAPerson, are tried
// again later.
func readOutcome(ctx context.Context, w rbWorld, rb *migrationv1alpha1.MachineRollback, now metav1.Time) error {
	state, message, err := w.readJob(ctx, rb.Phase)
	if err != nil || state == rbRunning {
		return err
	}
	switch state {
	case rbSucceeded:
		rb.Job.Outcome = migrationv1alpha1.RollbackJobOutcomeSucceeded
	case rbUnreached:
		rb.Job.Outcome, rb.Job.Message = migrationv1alpha1.RollbackJobOutcomeLost, cut(message)
	default:
		rb.Job.Outcome, rb.Job.Message = migrationv1alpha1.RollbackJobOutcomeFailed, cut(message)
	}
	if state == rbUnreached || state == rbFailed && rb.Phase == rbNeedsAPerson {
		retryLater(w, rb, message, now)
		if rb.Phase == rbNeedsAPerson && rb.Decision != nil {
			// A decision that waited for this try is followed at once.
			w.wake(time.Second)
		}
		return nil
	}
	w.wake(time.Second)
	return nil
}

// restart starts the phase's Job once the delay of the last try passed; a
// try of this phase before is cleared first, so none of its pods still acts.
func restart(ctx context.Context, w rbWorld, rb *migrationv1alpha1.MachineRollback, now metav1.Time) error {
	if waiting(w, rb, now) {
		return nil
	}
	if rb.Job != nil && rb.Job.Phase == rb.Phase {
		if done, err := w.clear(ctx, rb.Phase); !done || err != nil {
			return err
		}
	}
	name, err := w.startJob(ctx, rb.Phase)
	if name != "" {
		started := now
		rb.Job = &migrationv1alpha1.RollbackJob{Phase: rb.Phase, Generation: rb.Generation, Name: name, StartedAt: &started}
	}
	return err
}

// waiting says the phase waits for its next try, and asks for a pass then.
func waiting(w rbWorld, rb *migrationv1alpha1.MachineRollback, now metav1.Time) bool {
	if rb.NextAttemptAt == nil || !now.Before(rb.NextAttemptAt) {
		return false
	}
	w.wake(rb.NextAttemptAt.Sub(now.Time))
	return true
}

// retryLater records a try of the phase that got no answer and sets the next.
func retryLater(w rbWorld, rb *migrationv1alpha1.MachineRollback, why string, now metav1.Time) {
	rb.Attempts++
	rb.LastError = cut(why)
	if rb.FailingSince == nil {
		since := now
		rb.FailingSince = &since
	}
	d := rbDelay(rb.Phase, rb.Attempts)
	next := metav1.NewTime(now.Add(d))
	rb.NextAttemptAt = &next
	w.wake(d)
}

// move takes the phase's edge on the event, once no pod of the phase's Job
// can still act.
func move(ctx context.Context, w rbWorld, rb *migrationv1alpha1.MachineRollback, on rbEvent, note string, now metav1.Time) (bool, error) {
	to, ok := rbNext[rbEdge{rb.Phase, on}]
	if !ok {
		return false, errors.New("the rollback has no move from " + string(rb.Phase))
	}
	if _, runs := rbJobs[rb.Phase]; runs {
		if done, err := w.clear(ctx, rb.Phase); !done || err != nil {
			return false, err
		}
	}
	switch {
	case on == rbFail && rb.Phase == rbUndoingRefencingSource:
		rb.Message = joinNote(short(rb.Message), "the source could not be fenced again ("+short(note)+")")
	case on == rbFail && rb.Phase == rbProbing && rb.Decision != nil:
		// The probe contradicted the person's entry: it is refused, and the
		// status says why.
		why := notFollowed(w, rb, "the probe of the source's address did not answer")
		rb.Message = joinNote(why, short(note), rbFailWhy[rb.Phase])
	case on == rbDone && rb.Phase == rbCheckingSourceOff:
		rb.Message = notFollowed(w, rb, "the probe of the source's address answered: the source may run")
	case on == rbFail && rb.Phase == rbCheckingSourceOff:
		// No answer is the verdict the entry needed: the target starts again.
		rb.Message = joinNote(short(rb.Message), "the probe of the source's address got no answer ("+short(note)+")")
	case on == rbFail:
		rb.Message = joinNote(short(note), rbFailWhy[rb.Phase])
	case on == rbSourceOn:
		// source-is-on is checked by a probe of the source's address before
		// the target is destroyed.
		rb.Message = ""
	default:
		rb.Message = joinNote(rb.Message, note)
	}
	rb.Message = cut(rb.Message)
	rb.Phase, rb.Since = to, &now
	rb.Generation++
	rb.Attempts, rb.LastError, rb.FailingSince, rb.NextAttemptAt = 0, "", nil, nil
	rb.Ask = nil
	if to == rbNeedsAPerson {
		// Each entry asks a new question; an answer to an earlier one does
		// not name it.
		since := now
		rb.Ask = &migrationv1alpha1.RollbackQuestion{ID: int64(rb.Generation), What: rbQuestion, Since: &since}
		next := metav1.NewTime(now.Add(rbMostDelay))
		rb.NextAttemptAt = &next
	}
	w.wake(time.Second)
	return true, nil
}

// notFollowed refuses the person's entry the probe contradicted and says why.
// A refusal recorded since the entry was taken is kept: its entry is the one
// in spec.resolve, and it would otherwise be followed once the question it
// named before it was asked is asked.
func notFollowed(w rbWorld, rb *migrationv1alpha1.MachineRollback, why string) string {
	refused := *rb.Decision
	refused.Reason = "the entry " + string(refused.Choice) + " by " + refused.By + " was not followed: " + why
	if rb.Refused == nil {
		rb.Refused = &refused
	}
	rb.Decision = nil
	w.refused(refused.Reason)
	return refused.Reason
}

// refenced says the source was fenced again by the rollback's own Job.
func refenced(rb *migrationv1alpha1.MachineRollback) bool {
	return rb.Job != nil && rb.Job.Outcome == migrationv1alpha1.RollbackJobOutcomeSucceeded &&
		(rb.Job.Phase == rbUndoingRefencingSource || rb.Job.Phase == rbNeedsAPerson)
}

// joinNote joins the parts of a message that are not empty.
func joinNote(parts ...string) string {
	return strings.Join(slices.DeleteFunc(parts, func(part string) bool { return part == "" }), "; ")
}

// short keeps the start of a message put inside another.
func short(message string) string {
	const most = 300
	if len(message) <= most {
		return message
	}
	n := most
	for n > 0 && !utf8.RuneStart(message[n]) {
		n--
	}
	return message[:n]
}

// rollback moves the rollback of a machine. The first pass records the first
// phase; a machine with no source to give back begins at DestroyDecided.
func (p *pass) rollback(ctx context.Context, m *migrationv1alpha1.MachineStatus) error {
	if err := p.dropJobs(ctx, p.hashKey(m.ID), jobs.RoleCopy, jobs.RoleConvert); err != nil {
		return err
	}
	image := p.provider != nil && p.provider.Spec.Type == migrationv1alpha1.SourceProviderTypeImage
	rb := m.Rollback
	if rb == nil {
		first := rbDestroyDecided
		if !p.mig.Spec.Rehearsal && (m.Fence == nil || m.Fence.State != migrationv1alpha1.FenceStateNone) {
			if p.provider == nil || p.plan == nil {
				p.after(waitPoll)
				return nil
			}
			if !image {
				first = rbStoppingTarget
			}
		}
		since := p.now
		m.Rollback = &migrationv1alpha1.MachineRollback{Phase: first, Since: &since, Generation: 1, MigrationGeneration: p.mig.Generation}
		p.after(time.Second)
		return nil
	}
	p.decide(m, rb)
	from := rb.Phase
	moved, err := advance(ctx, rbPass{p: p, m: m, rb: rb, image: image}, rb, p.now)
	if err != nil {
		return err
	}
	if moved {
		at := p.now
		switch rb.Phase {
		case rbProbing:
			if from == rbUnfencingSource {
				// Entered after the unfence; a person's answer leaves the fence as it is.
				m.Fence = &migrationv1alpha1.Fence{State: migrationv1alpha1.FenceStateReleased, At: &at}
			}
		case rbUndoingStartingTarget:
			if refenced(rb) && (m.Fence == nil || m.Fence.State != migrationv1alpha1.FenceStateFenced) {
				m.Fence = &migrationv1alpha1.Fence{State: migrationv1alpha1.FenceStateFenced, At: &at}
			}
		}
		if m.Error != nil && m.Error.Phase == migrationv1alpha1.MachinePhaseRollingBack {
			m.Error = nil
		}
	}
	ownError := m.Error == nil || m.Error.Phase == migrationv1alpha1.MachinePhaseRollingBack
	switch {
	case rb.Phase == rbNeedsAPerson && ownError:
		m.Error = &migrationv1alpha1.MachineError{Phase: migrationv1alpha1.MachinePhaseRollingBack, Message: cut(joinNote(short(rb.Message),
			"the source's state is not known; the target stays stopped; a person answers question "+
				strconv.FormatInt(rb.Ask.ID, 10)+" (rollback.ask) with spec.resolve"))}
	case rb.LastError != "" && ownError:
		m.Error = &migrationv1alpha1.MachineError{Phase: migrationv1alpha1.MachinePhaseRollingBack, Message: rb.LastError}
	case rb.Phase == rbRolledBack && rb.Message == "":
		p.setPhase(m, migrationv1alpha1.MachinePhaseRolledBack)
	case rbEnded(rb.Phase):
		p.fail(m, "", rb.Message)
	}
	return nil
}

// decide reads a person's answer to the open question of a machine, from
// spec.resolve. Only an entry that names the open question is taken; any
// other is refused with the reason, and an entry read once stays taken or
// refused whatever else changes in the spec. An entry on a machine that never
// rolled back is not read; should it roll back later, it names no question.
func (p *pass) decide(m *migrationv1alpha1.MachineStatus, rb *migrationv1alpha1.MachineRollback) {
	e, set := p.mig.Spec.Resolve[m.ID]
	if !set {
		// A refused entry stays refused until it is removed.
		rb.Refused = nil
		return
	}
	same := func(r *migrationv1alpha1.RollbackDecisionRecord) bool {
		return r != nil && r.Choice == e.Choice && r.Ask == e.Ask
	}
	if same(rb.Decision) || same(rb.Refused) {
		return
	}
	_, known := rbDecided[e.Choice]
	who, at := requester(p.mig, "resolve", m.ID)
	if at == nil {
		now := p.now
		at = &now
	}
	rec := &migrationv1alpha1.RollbackDecisionRecord{Choice: e.Choice, Ask: e.Ask, By: who, At: at}
	open := strconv.FormatInt(e.Ask, 10)
	switch {
	case !known:
		rec.Reason = "spec.resolve takes source-is-off or source-is-on; " + string(e.Choice) + " changes nothing"
	case rb.Ask == nil:
		rec.Reason = "no question is open (the rollback phase is " + string(rb.Phase) + "); question " + open + " changes nothing"
	case e.Ask < rb.Ask.ID:
		rec.Reason = "question " + open + " is closed; the open question is " + strconv.FormatInt(rb.Ask.ID, 10)
	case e.Ask > rb.Ask.ID:
		rec.Reason = "question " + open + " was not asked; the open question is " + strconv.FormatInt(rb.Ask.ID, 10)
	case rb.Decision != nil:
		rec.Reason = "question " + open + " is answered " + string(rb.Decision.Choice) + "; " + string(e.Choice) + " changes nothing"
	default:
		// The entry taken replaced the one refused before it in spec.resolve.
		rb.Decision, rb.Refused = rec, nil
		return
	}
	rb.Refused = rec
	p.r.Recorder.Eventf(p.mig, corev1.EventTypeWarning, EventResolveRefused, "machine %s: %s", m.ID, rec.Reason)
}

// rbPass is the world of a rollback in a pass of the controller.
type rbPass struct {
	p     *pass
	m     *migrationv1alpha1.MachineStatus
	rb    *migrationv1alpha1.MachineRollback
	image bool
}

func (w rbPass) fresh(ctx context.Context) (bool, error) {
	return w.p.latest(ctx)
}

func (w rbPass) wake(d time.Duration) {
	w.p.after(d)
}

func (w rbPass) refused(reason string) {
	w.p.r.Recorder.Eventf(w.p.mig, corev1.EventTypeWarning, EventResolveRefused, "machine %s: %s", w.m.ID, reason)
}

// retry says why the action of the phase got no answer; advance tries it
// again later.
func (w rbPass) retry(why string) rbAct {
	return rbAct{retry: why}
}

// clear deletes the Job of the phase, its pods first, and says whether no pod
// of it can still act; the watches on Jobs and pods bring the next pass.
func (w rbPass) clear(ctx context.Context, phase migrationv1alpha1.RollbackPhase) (bool, error) {
	p := w.p
	name := jobs.JobName(p.hashKey(w.m.ID), rbJobs[phase])
	job := &batchv1.Job{}
	err := p.r.Reader.Get(ctx, client.ObjectKey{Namespace: p.r.Config.Namespace, Name: name}, job)
	switch {
	case apierrors.IsNotFound(err):
		live, err := w.livePods(ctx, name)
		return !live, err
	case err != nil:
		return false, err
	case !p.owned(job):
		return false, errors.New("the Job " + name + " is not this Migration's: it is left as it is")
	case job.DeletionTimestamp == nil:
		if err := p.r.Client.Delete(ctx, job, client.PropagationPolicy(metav1.DeletePropagationForeground)); client.IgnoreNotFound(err) != nil {
			return false, err
		}
	}
	err = p.r.Reader.Get(ctx, client.ObjectKeyFromObject(job), job)
	if !apierrors.IsNotFound(err) {
		return false, client.IgnoreNotFound(err)
	}
	live, err := w.livePods(ctx, name)
	return !live, err
}

// livePods says whether a pod of the named Job has not ended.
func (w rbPass) livePods(ctx context.Context, name string) (bool, error) {
	p := w.p
	for _, label := range []string{jobNameLabel, legacyJobNameLabel} {
		list := &corev1.PodList{}
		if err := p.r.Reader.List(ctx, list, client.InNamespace(p.r.Config.Namespace), client.MatchingLabels{label: name}); err != nil {
			return false, err
		}
		for i := range list.Items {
			if ph := list.Items[i].Status.Phase; ph != corev1.PodSucceeded && ph != corev1.PodFailed {
				return true, nil
			}
		}
	}
	return false, nil
}

func (w rbPass) act(ctx context.Context, phase migrationv1alpha1.RollbackPhase) (rbAct, error) {
	p, m := w.p, w.m
	switch phase {
	case rbStoppingTarget:
		// The target stops only once the source can be probed.
		if p.provider == nil || p.plan == nil {
			p.after(waitPoll)
			return rbAct{}, nil
		}
		t, why := p.disks(m.ID)
		if t == nil {
			return w.retry(why), nil
		}
		if t.facts == nil || len(t.facts.NICs) == 0 || t.facts.NICs[0].IP == "" {
			return w.retry("the plan reports no address of the source to probe"), nil
		}
		done, _, why, err := p.power(ctx, m, landing.PowerStopped)
		switch {
		case err != nil:
			return rbAct{}, err
		case why != "":
			return w.retry(why), nil
		}
		return rbAct{done: done}, nil
	case rbDestroyDecided:
		// The decision is the stored write that entered this phase.
		return rbAct{done: true}, nil
	case rbDestroying:
		done, err := p.releaseWorkspace(ctx, m, true)
		switch {
		case errors.Is(err, landing.ErrKeptNotDestroyed):
			note := "the target could not be removed: its Workspace is being released as kept, and a kept machine is not destroyed"
			if !w.image {
				note = "the source runs; " + note
			}
			return rbAct{done: true, note: note}, nil
		case err != nil:
			return rbAct{}, err
		case !done:
			why, err := p.destroyError(ctx, m)
			if why == "" || err != nil {
				return rbAct{}, err
			}
			return w.retry("the target is not destroyed yet: " + why), nil
		}
		if err := p.giveBack(ctx, m); err != nil {
			return rbAct{}, err
		}
		return rbAct{done: true}, nil
	case rbUndoingStartingTarget:
		done, seen, why, err := p.power(ctx, m, landing.PowerRunning)
		switch {
		case err != nil:
			return rbAct{}, err
		case why != "":
			return w.retry(why), nil
		case !done:
			return rbAct{}, nil
		}
		source := "the source is fenced again"
		if !refenced(w.rb) && w.rb.Decision != nil && w.rb.Decision.Choice == migrationv1alpha1.RollbackDecisionSourceIsOff {
			source = "a person said the source is powered off and its address did not answer"
		}
		if !seen {
			return rbAct{done: true, note: source + " and nothing was destroyed; the target was not seen running"}, nil
		}
		return rbAct{done: true, note: source + ", the target runs again and nothing was destroyed"}, nil
	}
	return rbAct{}, errors.New("the rollback phase " + string(phase) + " has no action")
}

func (w rbPass) startJob(ctx context.Context, phase migrationv1alpha1.RollbackPhase) (string, error) {
	p, m := w.p, w.m
	if p.provider == nil || p.plan == nil {
		p.after(waitPoll)
		return "", nil
	}
	hashKey := p.hashKey(m.ID)
	role, step := jobs.RoleSource, rbJobs[phase]
	// The generations let the tool refuse a command that comes late.
	gens := []string{"--phase-generation", strconv.Itoa(int(w.rb.Generation)),
		"--rollback-generation", strconv.FormatInt(w.rb.MigrationGeneration, 10)}
	var in jobs.Inputs
	switch phase {
	case rbUnfencingSource:
		// A fence still running ends first: the unfence must come after it.
		fence, res, err := p.outcome(ctx, hashKey, fenceStep)
		if err != nil {
			return "", err
		}
		live, err := w.livePods(ctx, jobs.JobName(hashKey, fenceStep))
		switch {
		case err != nil:
			return "", err
		case fence != nil && res == nil, live:
			p.after(waitPoll)
			return "", nil
		}
		in = p.sourceInputs(m, "unfence", gens...)
	case rbProbing, rbCheckingSourceOff:
		t, why := p.disks(m.ID)
		if t == nil {
			p.stuck(m, why)
			return "", nil
		}
		if t.facts == nil || len(t.facts.NICs) == 0 || t.facts.NICs[0].IP == "" {
			p.stuck(m, "the plan reports no address of the source to probe")
			return "", nil
		}
		// The probe runs with the source's credentials: an answer counts only
		// when it reads from the provider that the source is powered on and
		// holds the address, and no answer carries the source's power.
		args := []string{"--address", t.facts.NICs[0].IP}
		for _, port := range probePorts(t) {
			args = append(args, "--port", strconv.Itoa(int(port)))
		}
		in = p.sourceInputs(m, "probe", append(args, gens...)...)
	case rbUndoingRefencingSource, rbNeedsAPerson:
		in = p.sourceInputs(m, "fence", gens...)
	default:
		return "", errors.New("the rollback phase " + string(phase) + " runs no Job")
	}
	p.after(waitPoll)
	if _, err := p.r.startJob(ctx, p.mig, role, step, in); err != nil {
		return "", err
	}
	return jobs.JobName(hashKey, step), nil
}

func (w rbPass) readJob(ctx context.Context, phase migrationv1alpha1.RollbackPhase) (rbJobState, string, error) {
	p := w.p
	name := jobs.JobName(p.hashKey(w.m.ID), rbJobs[phase])
	job, res, err := p.outcome(ctx, p.hashKey(w.m.ID), rbJobs[phase])
	switch {
	case err != nil:
		return rbRunning, "", err
	case job == nil:
		return rbUnreached, "the Job " + name + " was gone before its outcome was read", nil
	case res == nil:
		p.after(waitPoll)
		return rbRunning, "", nil
	case !res.read:
		// The Job could not run or gave no result: no answer.
		return rbUnreached, describe(res), nil
	case res.OK:
		return rbSucceeded, "", nil
	case unreached(phase, res):
		return rbUnreached, describe(res), nil
	}
	return rbFailed, describe(res), nil
}

// unreached says the Job's failure is no verdict and is tried again. A probe's
// failure is a verdict only when nothing answered on the source's address
// (probe.NoAnswer); a probe that could not try is not one. In CheckingSourceOff
// no answer is the verdict that the source is off only with the provider's
// reading that it is powered off, so no target starts on a silent address
// alone. A fence or an unfence is no verdict when its provider could not be
// read or did not end in time.
func unreached(phase migrationv1alpha1.RollbackPhase, res *jobResult) bool {
	if rbProbes[phase] {
		if res.Error == nil || !probe.NoAnswer(res.Error.Reason) {
			return true
		}
		return phase == rbCheckingSourceOff && !probe.SourceOff(res.Data)
	}
	return res.Error != nil && result.Unreached(res.Error.Reason)
}

// destroyError is the provider's error on the Workspace being destroyed.
func (p *pass) destroyError(ctx context.Context, m *migrationv1alpha1.MachineStatus) (string, error) {
	key := client.ObjectKey{Namespace: p.mig.Namespace, Name: landing.Name(p.mig.Name, m.ID, p.mig.Spec.Rehearsal)}
	ws := &unstructured.Unstructured{}
	ws.SetGroupVersionKind(landing.GVK)
	err := p.r.Reader.Get(ctx, key, ws)
	switch {
	case notFound(err):
		return "", nil
	case err != nil:
		return "", err
	case !p.owned(ws), ws.GetDeletionTimestamp() == nil:
		return "", nil
	}
	_, _, message := landing.Observe(ws)
	return message, nil
}

// power sets the power of the landed server and says once it holds, whether it
// was seen so, or why the provider cannot set it; no server means done unseen.
func (p *pass) power(ctx context.Context, m *migrationv1alpha1.MachineStatus, state string) (done, seen bool, why string, err error) {
	key := client.ObjectKey{Namespace: p.mig.Namespace, Name: landing.Name(p.mig.Name, m.ID, p.mig.Spec.Rehearsal)}
	ws := &unstructured.Unstructured{}
	ws.SetGroupVersionKind(landing.GVK)
	err = p.r.Reader.Get(ctx, key, ws)
	switch {
	case notFound(err):
		return true, false, "", nil
	case err != nil:
		return false, false, "", err
	case !p.owned(ws), ws.GetDeletionTimestamp() != nil, landing.Stage(ws) != landing.StageServer:
		return true, false, "", nil
	}
	vars, _, err := unstructured.NestedSlice(ws.Object, "spec", "forProvider", "vars")
	if err != nil {
		return false, false, "", err
	}
	set, changed := false, false
	for _, v := range vars {
		if v, ok := v.(map[string]interface{}); ok && v["key"] == landing.VarPowerState {
			set = true
			if v["value"] != state {
				v["value"], changed = state, true
			}
		}
	}
	if !set {
		vars, changed = append(vars, map[string]interface{}{"key": landing.VarPowerState, "value": state}), true
	}
	if changed {
		orig := ws.DeepCopy()
		if err := unstructured.SetNestedSlice(ws.Object, vars, "spec", "forProvider", "vars"); err != nil {
			return false, false, "", err
		}
		if err := p.r.Client.Patch(ctx, ws, client.MergeFromWithOptions(orig, client.MergeFromWithOptimisticLock{})); err != nil {
			return false, false, "", err
		}
		p.after(waitPoll)
		return false, false, "", nil
	}
	ready, outputs, message := landing.Observe(ws)
	switch {
	case ready && outputs[landing.VarPowerState] == state:
		return true, true, "", nil
	case ready && outputs[landing.VarPowerState] == "":
		// The module does not report the power of the server.
		return true, false, "", nil
	case ready || message == "":
		p.after(waitPoll)
		return false, false, "", nil
	case state == landing.PowerStopped && m.ServerID == "" && outputs[landing.OutputCloudID] == "":
		// The server stage failed before the cloud made the server.
		return true, false, "", nil
	case state == landing.PowerStopped:
		return false, false, "the target could not be stopped: " + message, nil
	}
	return false, false, "the target could not be started again: " + message, nil
}

// accept keeps what the machine landed, once the status records that the
// acceptance has begun: the server and the disks stay.
func (p *pass) accept(ctx context.Context, m *migrationv1alpha1.MachineStatus) error {
	if !p.recorded {
		p.after(time.Second)
		return nil
	}
	if done, err := p.releaseWorkspace(ctx, m, false); !done || err != nil {
		return err
	}
	for i := range m.Disks {
		d := &m.Disks[i]
		claim := jobs.ClaimName(p.hashKey(m.ID), d.Key)
		if d.Volume != "" {
			pv := &corev1.PersistentVolume{}
			err := p.r.Reader.Get(ctx, client.ObjectKey{Name: d.Volume}, pv)
			switch {
			case notFound(err):
			case err != nil:
				return err
			case !ours(pv, p.r.Config.Namespace, claim):
			case pv.Spec.PersistentVolumeReclaimPolicy != corev1.PersistentVolumeReclaimRetain:
				if err := p.reclaim(ctx, d.Volume, claim, corev1.PersistentVolumeReclaimRetain); err != nil {
					return err
				}
				p.after(time.Second)
				return nil
			default:
				if err := p.r.Client.Delete(ctx, pv); client.IgnoreNotFound(err) != nil {
					return err
				}
			}
		}
		d.Claim, d.Volume = "", ""
	}
	p.setPhase(m, migrationv1alpha1.MachinePhaseAccepted)
	return nil
}

// cancel stops a machine before its fence and removes what it left behind.
func (p *pass) cancel(ctx context.Context, m *migrationv1alpha1.MachineStatus) error {
	hashKey := p.hashKey(m.ID)
	if err := p.dropJobs(ctx, hashKey, jobs.RoleCopy, jobs.RoleConvert, jobs.RoleProbe); err != nil {
		return err
	}
	started := m.Phase != migrationv1alpha1.MachinePhasePending &&
		(m.Phase != migrationv1alpha1.MachinePhaseFailed || m.Error == nil || m.Error.Phase != migrationv1alpha1.MachinePhasePending)
	if started {
		if p.provider == nil {
			p.after(waitPoll)
			return nil
		}
		if p.provider.Spec.Type != migrationv1alpha1.SourceProviderTypeImage {
			in := p.sourceInputs(m, "remove-stale-snapshots", "--older-than-minutes", "0")
			res, err := p.step(ctx, jobs.RoleSource, cancelStep, in)
			if res == nil || err != nil {
				return err
			}
			if !res.read || !res.OK {
				p.r.Recorder.Eventf(p.mig, corev1.EventTypeWarning, EventSnapshotLeftBehind, "machine %s: %s", m.ID, describe(res))
			}
		}
	}
	done, err := p.releaseWorkspace(ctx, m, true)
	if errors.Is(err, landing.ErrKeptNotDestroyed) {
		p.stuck(m, "the landed machine was released as kept and cannot be destroyed")
		return nil
	}
	if !done || err != nil {
		return err
	}
	if err := p.giveBack(ctx, m); err != nil {
		return err
	}
	p.setPhase(m, migrationv1alpha1.MachinePhaseCanceled)
	return nil
}
