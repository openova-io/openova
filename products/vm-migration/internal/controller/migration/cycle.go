package migration

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	migrationv1alpha1 "github.com/openova-io/openova/products/vm-migration/api/v1alpha1"
	"github.com/openova-io/openova/products/vm-migration/internal/jobs"
)

// ledgerAnnotation holds the copy ledger of a machine on its first claim.
const ledgerAnnotation = "migration.openova.io/ledger"

// ledger is what the cycles of one machine have done. The status of the
// machine is projected from it, so a status write that fails loses nothing.
type ledger struct {
	// Cycle is the number of the cycle in hand: its Job is c<Cycle>.
	Cycle int `json:"cycle"`
	// Started says the start of Cycle is recorded: it is written before
	// its Job is made, with the name of the Job.
	Started bool   `json:"started,omitempty"`
	Job     string `json:"job,omitempty"`
	// Seen says the Job of the started cycle was made or seen. A started
	// cycle whose Job was never seen is made again under the same name.
	Seen  bool  `json:"seen,omitempty"`
	Syncs int32 `json:"syncs,omitempty"`
	// Failures is the number of failed cycles in a row.
	Failures    int32        `json:"failures,omitempty"`
	LastSyncAt  *metav1.Time `json:"lastSyncAt,omitempty"`
	LastCycleAt *metav1.Time `json:"lastCycleAt,omitempty"`
	LastError   string       `json:"lastError,omitempty"`
	Disks       []ledgerDisk `json:"disks,omitempty"`
	// FinalFrom is the first cycle run with the source powered off: it is
	// set when the fence is recorded, and every cycle from it on is a final
	// one.
	FinalFrom *int `json:"finalFrom,omitempty"`
	// Convert is the name of the convert Job once it was made or seen. A
	// Job that is gone before its end was read is not made a second time.
	Convert string `json:"convert,omitempty"`
}

type ledgerDisk struct {
	Key         int32  `json:"key"`
	ChangeID    string `json:"changeId,omitempty"`
	CopiedBytes int64  `json:"copiedBytes,omitempty"`
	FullResyncs int32  `json:"fullResyncs,omitempty"`
}

func (l *ledger) disk(key int32) *ledgerDisk {
	for i := range l.Disks {
		if l.Disks[i].Key == key {
			return &l.Disks[i]
		}
	}
	l.Disks = append(l.Disks, ledgerDisk{Key: key})
	return &l.Disks[len(l.Disks)-1]
}

func readLedger(pvc *corev1.PersistentVolumeClaim) (*ledger, error) {
	l := &ledger{}
	raw, ok := pvc.Annotations[ledgerAnnotation]
	if !ok {
		return l, nil
	}
	if err := json.Unmarshal([]byte(raw), l); err != nil {
		return nil, fmt.Errorf("the ledger on the claim %q is not readable: %w", pvc.Name, err)
	}
	return l, nil
}

// save writes the ledger to the claim it was read from; a claim changed in
// between is a conflict and the pass is run again.
func (p *pass) save(ctx context.Context, pvc *corev1.PersistentVolumeClaim, l *ledger) error {
	raw, err := json.Marshal(l)
	if err != nil {
		return err
	}
	base := pvc.DeepCopy()
	if pvc.Annotations == nil {
		pvc.Annotations = map[string]string{}
	}
	pvc.Annotations[ledgerAnnotation] = string(raw)
	return p.r.Client.Patch(ctx, pvc, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{}))
}

// project copies the ledger into the status of the machine.
func project(m *migrationv1alpha1.MachineStatus, l *ledger) {
	m.SyncCount = l.Syncs
	m.LastSyncAt = l.LastSyncAt
	for i := range m.Disks {
		d := l.disk(m.Disks[i].Key)
		m.Disks[i].ChangeID, m.Disks[i].CopiedBytes, m.Disks[i].FullResyncs = d.ChangeID, d.CopiedBytes, d.FullResyncs
	}
	m.Error = nil
	if l.LastError != "" {
		m.Error = &migrationv1alpha1.MachineError{Phase: m.Phase, Message: cut(l.LastError)}
	}
}

func cycleStep(n int) string { return "c" + strconv.Itoa(n) }

// sync moves a machine in InitialCopy or Syncing: it reads the cycle in hand,
// records its result and starts the next one when it is due. The volumes of
// the claims are recorded first: a claim of a WaitForFirstConsumer class
// binds only once the first Job runs.
func (p *pass) sync(ctx context.Context, m *migrationv1alpha1.MachineStatus) error {
	t, problem := p.disks(m.ID)
	if problem != "" {
		p.fail(m, "", problem)
		return nil
	}
	claims, err := p.claims(ctx, m, t, false)
	if err != nil || claims == nil {
		return err
	}
	root := claims[t.disks[0].Key]
	l, err := readLedger(root)
	if err != nil {
		p.fail(m, "", err.Error())
		return nil
	}
	in := p.inputs(m.ID, t)
	job, res, err := p.outcome(ctx, in.HashKey, cycleStep(l.Cycle))
	switch {
	case err != nil:
		return err
	case job != nil && res == nil:
		project(m, l)
		if l.Seen {
			return nil
		}
		l.Started, l.Job, l.Seen = true, job.Name, true
		return p.save(ctx, root, l)
	case job == nil && l.Started && !l.Seen:
		// A pass cut between the record of the start and the Job: the
		// Job is made again under the same name, never as a new cycle.
		project(m, l)
		return p.begin(ctx, m.ID, t, l, in, root, true)
	case job == nil && l.Started:
		res = &jobResult{message: fmt.Sprintf("the Job %s is gone", l.Job)}
	case job == nil:
		// A pass that saved the ledger may have ended before the status:
		// the ledger moves the machine before the next cycle is scheduled.
		project(m, l)
		if p.advance(m, l) {
			return nil
		}
		return p.schedule(ctx, m, t, l, in, root)
	}
	if res.read && res.OK {
		if problem := partial(t, res); problem != "" {
			res = &jobResult{message: problem}
		}
	}
	if !res.read || (res.SnapshotRemoved != nil && !*res.SnapshotRemoved) {
		if err := p.cleanup(ctx, m.ID, in, l.Cycle); err != nil {
			return err
		}
	}
	p.record(l, res)
	if err := p.save(ctx, root, l); err != nil {
		return err
	}
	project(m, l)
	if p.advance(m, l) {
		return nil
	}
	return p.schedule(ctx, m, t, l, in, root)
}

// advance moves the machine by its ledger: to Syncing after the first good
// cycle, and to Failed once the failed cycles in a row pass the limit of its
// phase. A machine in FinalSync goes to Converting once a final cycle
// succeeded, and fails after maxCycleFailures retries with its source still
// fenced. It says whether the machine left its copy phase.
func (p *pass) advance(m *migrationv1alpha1.MachineStatus, l *ledger) bool {
	if m.Phase == migrationv1alpha1.MachinePhaseFinalSync {
		switch {
		case l.Failures > maxCycleFailures:
			p.fail(m, "", l.LastError+"; the source stays fenced")
			return true
		case l.FinalFrom != nil && l.Cycle > *l.FinalFrom && l.Failures == 0:
			p.setPhase(m, migrationv1alpha1.MachinePhaseConverting)
			p.after(time.Second)
			return true
		}
		return false
	}
	if m.Phase == migrationv1alpha1.MachinePhaseInitialCopy && l.Syncs > 0 {
		p.setPhase(m, migrationv1alpha1.MachinePhaseSyncing)
	}
	if m.Phase == migrationv1alpha1.MachinePhaseInitialCopy && l.Failures > maxCycleFailures ||
		m.Phase == migrationv1alpha1.MachinePhaseSyncing && l.Failures >= maxCycleFailures {
		p.fail(m, "", l.LastError)
		return true
	}
	return false
}

// partial says what a result that reports success misses: a copy that gives
// no change identifier for a disk of the machine did not copy it whole, and
// is not recorded as a good cycle.
func partial(t *target, res *jobResult) string {
	for _, d := range t.disks {
		whole := false
		for _, got := range res.Disks {
			if got.Key == d.Key && got.ChangeID != "" {
				whole = true
			}
		}
		if !whole {
			return fmt.Sprintf("the copy reported success without the change identifier of the disk %d", d.Key)
		}
	}
	return ""
}

// record adds the result of the cycle in hand to the ledger.
func (p *pass) record(l *ledger, res *jobResult) {
	now := p.now
	cycle := l.Cycle
	l.Cycle++
	l.Started, l.Job, l.Seen = false, "", false
	l.LastCycleAt = &now
	if !res.read || !res.OK {
		l.Failures++
		l.LastError = fmt.Sprintf("the copy cycle %d failed: %s", cycle, describe(res))
		return
	}
	l.Syncs++
	l.Failures = 0
	l.LastSyncAt = &now
	l.LastError = ""
	for _, d := range res.Disks {
		ld := l.disk(d.Key)
		if d.FullResync && ld.ChangeID != "" {
			ld.FullResyncs++
		}
		ld.ChangeID = d.ChangeID
		ld.CopiedBytes += d.BytesCopied
	}
}

// schedule starts the next cycle when it is due and the limits admit it. A
// synchronising machine whose cutover has passed awaits it instead, once its
// newest cycle succeeded: after a failed cycle it synchronises again first,
// until a good cycle or the limit of failed cycles in a row.
func (p *pass) schedule(ctx context.Context, m *migrationv1alpha1.MachineStatus, t *target, l *ledger, in jobs.Inputs, root *corev1.PersistentVolumeClaim) error {
	if m.Phase == migrationv1alpha1.MachinePhaseSyncing && p.mig.Spec.Rehearsal && l.Failures == 0 {
		// A rehearsal converts its first good copy at once: it awaits no
		// cutover, as it fences no source.
		p.rehearse(m)
		return nil
	}
	if c := p.mig.Spec.Cutover; m.Phase == migrationv1alpha1.MachinePhaseSyncing && c != nil && !p.mig.Spec.Rehearsal {
		switch {
		case p.now.Before(c):
			p.after(c.Sub(p.now.Time))
		case l.Failures == 0:
			p.setPhase(m, migrationv1alpha1.MachinePhaseAwaitingCutover)
			return nil
		}
	}
	due := p.now.Time
	if m.Phase == migrationv1alpha1.MachinePhaseSyncing && l.LastCycleAt != nil {
		due = l.LastCycleAt.Add(p.interval())
	}
	if p.now.Time.Before(due) {
		p.after(due.Sub(p.now.Time))
		return nil
	}
	return p.begin(ctx, m.ID, t, l, in, root, false)
}

// begin makes the Job of the cycle in hand when the limits admit it. The
// start is recorded in the ledger, with the name of the Job, before the Job
// is made, and the Job is marked seen after: a pass cut between the two
// makes the same Job again by name (again), which copies whole and never
// onto a fresh volume, as the first run may have written it.
func (p *pass) begin(ctx context.Context, id string, t *target, l *ledger, in jobs.Inputs, root *corev1.PersistentVolumeClaim, again bool) error {
	in.Args = p.syncArgs(id, t, l, again)
	ok, err := p.admit(ctx, len(t.disks))
	if err != nil {
		return err
	}
	if !ok {
		p.after(waitPoll)
		return nil
	}
	step := cycleStep(l.Cycle)
	if !l.Started {
		l.Started, l.Job, l.Seen = true, jobs.JobName(in.HashKey, step), false
		if err := p.save(ctx, root, l); err != nil {
			return err
		}
	}
	if _, err := p.r.startJob(ctx, p.mig, jobs.RoleCopy, step, in); err != nil {
		return err
	}
	l.Seen = true
	return p.save(ctx, root, l)
}

// sourceArgs reach the provider of the plan.
func (p *pass) sourceArgs() []string {
	return []string{"--provider-url", p.provider.Spec.URL, "--thumbprint", p.provider.Spec.Thumbprint}
}

// syncArgs copy every disk of the machine: from the change identifier of the
// last good cycle, onto a fresh volume at the first cycle unless its Job is
// made again, or whole.
func (p *pass) syncArgs(id string, t *target, l *ledger, again bool) []string {
	args := append([]string{"sync"}, p.sourceArgs()...)
	args = append(args, "--vm", id, "--cycle", strconv.Itoa(l.Cycle), "--migration", p.mig.Name)
	if l.FinalFrom != nil && l.Cycle >= *l.FinalFrom {
		args = append(args, "--powered-off")
	}
	for _, d := range t.disks {
		disk := fmt.Sprintf("%d=%s", d.Key, jobs.DevicePath(p.r.Config.VolumeMode, d.Key))
		switch since := l.disk(d.Key).ChangeID; {
		case since != "":
			disk += ",since=" + since
		case l.Cycle == 0 && !again:
			disk += ",fresh=true"
		}
		args = append(args, "--disk", disk)
	}
	return args
}

// cleanup starts the Job that removes the snapshots a cycle may have left at
// the source, and raises the SnapshotLeftBehind alert when it makes it.
func (p *pass) cleanup(ctx context.Context, id string, machine jobs.Inputs, cycle int) error {
	in := jobs.Inputs{HashKey: machine.HashKey, VM: id, Host: machine.Host, Provider: machine.Provider}
	in.Args = append([]string{"remove-stale-snapshots"}, p.sourceArgs()...)
	in.Args = append(in.Args, "--vm", id, "--migration", p.mig.Name,
		"--older-than-minutes", strconv.Itoa(p.r.Config.staleAfterMinutes()))
	step := "r" + strconv.Itoa(cycle)
	created, err := p.r.startJob(ctx, p.mig, jobs.RoleSource, step, in)
	if err != nil {
		return err
	}
	if created {
		p.r.Recorder.Eventf(p.mig, corev1.EventTypeWarning, EventSnapshotLeftBehind,
			"the copy cycle %d of the machine %s may have left its snapshot at the source; the Job %s removes it",
			cycle, id, jobs.JobName(in.HashKey, step))
	}
	return nil
}
