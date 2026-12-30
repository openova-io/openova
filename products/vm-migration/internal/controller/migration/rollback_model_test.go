package migration

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	migrationv1alpha1 "github.com/openova-io/openova/products/vm-migration/api/v1alpha1"
	"github.com/openova-io/openova/products/vm-migration/internal/jobs"
	"github.com/openova-io/openova/products/vm-migration/internal/landing"
	"github.com/openova-io/openova/products/vm-migration/internal/result"
)

// modelRand is a fixed sequence of numbers for a seed (splitmix64).
type modelRand struct{ s uint64 }

func (r *modelRand) below(n uint64) uint64 {
	r.s += 0x9e3779b97f4a7c15
	z := (r.s ^ (r.s >> 30)) * 0xbf58476d1ce4e5b9
	z = (z ^ (z >> 27)) * 0x94d049bb133111eb
	return (z ^ (z >> 31)) % n
}

func (r *modelRand) coin() bool { return r.below(2) == 0 }

// oneOf picks one of the values; it draws the same number as below(len(vs)).
func (r *modelRand) oneOf(vs ...int64) int64 { return vs[r.below(uint64(len(vs)))] }

// olderAsks lists the ids of the questions before q, the newest first.
func olderAsks(q int64) []int64 {
	ids := make([]int64, 0, q)
	for id := q - 1; id >= 1; id-- {
		ids = append(ids, id)
	}
	return ids
}

// The events of the world a rollback meets. Each one is followed by a pass of
// the reconciler, so the model drives the controller's own entry.
const (
	evPass = iota
	evSucceeds
	evFails
	evCutAfterActing
	evCutBeforeActing
	evLostAfterActing
	evLostBeforeActing
	evLateSucceeds
	evLateFails
	evOutage
	evTime
	evRestart
	evDecide
	evProvide
	evDecideThenCut
	evDecideThenFail
	evDecideThenSucceed
	evOrphan
	evOtherMachine
	evOtherField
	evEarly
	evOlderAsk
	evCount
)

var modelEvents = [evCount]string{
	"a pass", "the Job answers", "the Job fails", "the Job is cut off after it acted", "the Job is cut off before it acted",
	"the Job is lost after it acted", "the Job is lost before it acted", "a Job of an earlier phase finishes now and succeeded",
	"a Job of an earlier phase finishes now and failed", "the provider cannot be reached for k passes", "time passes",
	"the controller restarts", "a person decides", "the provider acts",
	"a person's entry is written while a try runs, which is then cut off after it acted",
	"a person's entry is written while a try runs, which then fails after it acted",
	"a person's entry is written while a try runs, which then succeeds",
	"the Job is deleted while its pod runs on and ends later",
	"an entry for another machine is written",
	"another field of the spec is edited",
	"an entry is written while no question is open (either value, true at that moment)",
	"an entry with an older question's id, or one of the future",
}

var modelCommands = map[string]string{unfenceStep: "unfence", sourceProbeStep: "probe", refenceStep: "fence"}

// orphan is the pod of a Job deleted while it ran: it acts, and ends, at a
// later event. phase is the rollback phase its Job was deleted in.
type orphan struct {
	step, job, pod string
	uid            types.UID
	phase          migrationv1alpha1.RollbackPhase
}

// modelEntry is an entry of spec.resolve as written: the choice and the id of
// the question it answers.
type modelEntry struct {
	choice string
	ask    int64
}

// model is the world of one machine's rollback: whether its source runs, and
// the target as the provider of the landing module runs it. seq counts the
// actions on the source's fence and the probes that answered, in their order.
// named holds the entries written while the question they name was open;
// taken is the decision last seen, prevPhase and prevQ the phase and the open
// question before the pass.
type model struct {
	h         *harness
	k         *tracker
	r         *modelRand
	srcOn     bool
	verdict   bool
	late      int
	seq       int
	lastFence int
	lastProbe int
	orphan    *orphan
	log       []string
	named     map[modelEntry]bool
	taken     modelEntry
	prevPhase migrationv1alpha1.RollbackPhase
	prevQ     int64
	// fenceAnswered: the last fence again answered that it fenced the source.
	fenceAnswered bool
}

// newModel asks the rollback of a landed machine; with two, the Migration
// holds a second machine.
func newModel(t *testing.T, seed uint64, two bool) *model {
	t.Helper()
	var mutate func(*world)
	if two {
		mutate = twoMachines
	}
	h, k := landedWith(t, mutate)
	k.each, k.fails = k.stopFirst, map[string]bool{}
	h.ask(askRollback)
	m := &model{h: h, k: k, r: &modelRand{s: seed}, named: map[modelEntry]bool{}}
	k.each = m.check
	k.pass()
	return m
}

func (m *model) fatalf(format string, args ...any) {
	m.h.t.Helper()
	rb := m.h.machine(migName, vmID).Rollback
	m.h.t.Fatalf(format+"\nthe source runs: %v; the rollback: %+v\nthe events: %s", append(args, m.srcOn, rb, strings.Join(m.log, "; "))...)
}

func (m *model) phase() migrationv1alpha1.RollbackPhase { return m.k.rollbackPhase() }

// gen is the machine's rollback generation: a question entered next has an id above it.
func (m *model) gen() int64 {
	if rb := m.h.machine(migName, vmID).Rollback; rb != nil {
		return int64(rb.Generation)
	}
	return 0
}

// current is the step of the phase's Job and the Job while it has not ended.
func (m *model) current() (string, *batchv1.Job) {
	step, ok := rbJobs[m.phase()]
	if !ok {
		return "", nil
	}
	if j := m.h.job(migName, step); j != nil && !m.k.ended[j.UID] {
		return step, j
	}
	return step, nil
}

// running is the try that runs now; in NeedsAPerson, where the fence again
// is tried at a delay, the next try is waited for.
func (m *model) running() (string, *batchv1.Job) {
	step, j := m.current()
	for range 3 {
		if j != nil || m.phase() != rbNeedsAPerson || m.orphan != nil {
			break
		}
		m.wait()
		m.k.pass()
		step, j = m.current()
	}
	return step, j
}

func (m *model) targetRuns() bool {
	ws := m.h.workspace(m.k.name)
	if ws == nil {
		return false
	}
	_, out, _ := landing.Observe(ws)
	set, seen := wsVar(ws, landing.VarPowerState), out[landing.VarPowerState]
	return set != landing.PowerStopped || seen != "" && seen != landing.PowerStopped
}

// check holds after every pass: the source and the target never run together;
// the target is destroyed only while the source runs and only after a probe
// answered after the last action on the source's fence; a running try shows
// since when; a person is asked only with the target stopped and after the
// fence again answered that it failed; and an entry is followed only if it
// names the open question, each value only by its own probe.
func (m *model) check() {
	h, k := m.h, m.k
	h.t.Helper()
	for len(h.rec.Events) > 0 {
		<-h.rec.Events
	}
	if m.srcOn && m.targetRuns() {
		m.fatalf("the source and the target run together")
	}
	// A try that got no answer, and a fence again that fails while a person
	// is asked, show the count of tries, the last error, since when, and the
	// next try, at most rbMostDelay away.
	mc := h.machine(migName, vmID)
	if rb := mc.Rollback; rb != nil && rb.Job != nil && rb.Job.Phase == rb.Phase && rb.Job.Generation == rb.Generation &&
		(rb.Job.Outcome == migrationv1alpha1.RollbackJobOutcomeLost ||
			rb.Job.Outcome == migrationv1alpha1.RollbackJobOutcomeFailed && rb.Phase == rbNeedsAPerson) {
		if rb.Attempts == 0 || rb.LastError == "" || rb.FailingSince == nil || rb.NextAttemptAt == nil ||
			rb.NextAttemptAt.After(h.now.Add(rbMostDelay)) {
			m.fatalf("a try that got no answer is not shown as one to try again")
		}
	}
	if rb := mc.Rollback; rb != nil && rb.Job != nil && rb.Job.Phase == rb.Phase && rb.Job.Outcome == "" && rb.Job.StartedAt == nil {
		m.fatalf("a try runs and the status does not say since when")
	}
	m.checkEntries(mc.Rollback)
	destroyed := k.destroying() || slices.Contains(k.p.Destroyed, k.name)
	if destroyed && !m.srcOn {
		m.fatalf("the target is destroyed while the source is off")
	}
	if destroyed && m.lastProbe <= m.lastFence {
		m.fatalf("the target is destroyed though no probe answered after the last action on the source's fence")
	}
	if m.phase() != rbNeedsAPerson {
		return
	}
	if !m.verdict {
		m.fatalf("a person is asked though no fence again answered that it failed")
	}
	if ws := h.workspace(k.name); ws == nil || wsVar(ws, landing.VarPowerState) != landing.PowerStopped {
		m.fatalf("a person is asked while the target is not stopped")
	}
	if mc.Error == nil || mc.Phase != migrationv1alpha1.MachinePhaseRollingBack {
		m.fatalf("a person is asked and the status does not say so: %+v", mc.Error)
	}
}

// checkEntries: a decision is taken only from an entry the model wrote for this
// machine while the question it names was open, and only while that question
// is, or just was, open; NeedsAPerson is left to the probe of the value taken,
// and never to the target on a person's word that the source is off.
func (m *model) checkEntries(rb *migrationv1alpha1.MachineRollback) {
	if rb == nil {
		return
	}
	q := int64(0)
	if rb.Ask != nil {
		q = rb.Ask.ID
	}
	choice := ""
	if d := rb.Decision; d != nil {
		choice = string(d.Choice)
		if key := (modelEntry{choice, d.Ask}); key != m.taken {
			if !m.named[key] || key.ask != q && key.ask != m.prevQ {
				m.fatalf("an entry is followed though it does not name the open question (%d; before the pass %d)", q, m.prevQ)
			}
			m.taken = key
		}
	} else {
		m.taken = modelEntry{}
	}
	if m.prevPhase == rbNeedsAPerson {
		on, off := string(migrationv1alpha1.RollbackDecisionSourceIsOn), string(migrationv1alpha1.RollbackDecisionSourceIsOff)
		switch rb.Phase {
		case rbProbing:
			if choice != on {
				m.fatalf("the source is probed for a decision %q", choice)
			}
		case rbCheckingSourceOff:
			if choice != off {
				m.fatalf("the source is checked off for a decision %q", choice)
			}
		case rbUndoingStartingTarget:
			if !m.fenceAnswered {
				m.fatalf("the target is started from NeedsAPerson (decision %q) though no fence again answered that it fenced", choice)
			}
		}
	}
	m.prevPhase, m.prevQ = rb.Phase, q
}

// answer is the world's verdict of the step: the probe answers only while the source runs.
func (m *model) answer(step string) *result.Result {
	if step == sourceProbeStep && !m.srcOn {
		return noAnswer(modelCommands[step])
	}
	return ok(modelCommands[step])
}

// acted is the effect of the step on the source's fence.
func (m *model) acted(step string) {
	switch step {
	case unfenceStep:
		m.srcOn, m.fenceAnswered = true, false
	case refenceStep:
		m.srcOn = false
	default:
		return
	}
	m.seq++
	m.lastFence = m.seq
}

// end ends the step's Job with res; a cut off Job may have acted before.
func (m *model) end(step string, res *result.Result, acted bool) {
	if res.OK || acted {
		m.acted(step)
	}
	if step == sourceProbeStep && res.OK {
		m.seq++
		m.lastProbe = m.seq
	}
	if step == refenceStep && res.Error != nil && res.Error.Reason != result.Timeout {
		m.verdict = true
	}
	if step == refenceStep {
		m.fenceAnswered = res.OK
	}
	m.k.finish(step, res)
}

// modelPod is a pod of the Job named job with the uid; res nil runs it.
func (m *model) modelPod(name, job, uid string, res *result.Result, at time.Time) *corev1.Pod {
	p := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: testNS, Name: name, CreationTimestamp: metav1.NewTime(at),
			Labels: map[string]string{jobNameLabel: job, "batch.kubernetes.io/controller-uid": uid},
		},
		Spec:   corev1.PodSpec{Containers: []corev1.Container{{Name: jobs.Container, Image: workerImg}}},
		Status: corev1.PodStatus{Phase: corev1.PodRunning},
	}
	if res == nil {
		return p
	}
	p.Status.Phase = corev1.PodFailed
	if res.OK {
		p.Status.Phase = corev1.PodSucceeded
	}
	p.Status.ContainerStatuses = []corev1.ContainerStatus{{
		Name: jobs.Container, State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{Message: encoded(m.h.t, *res)}},
	}}
	return p
}

// lateJob is a pod of an earlier try of a step that reports only now.
func (m *model) lateJob(succeeded bool) {
	steps := []string{unfenceStep, sourceProbeStep, refenceStep}
	step := steps[m.r.below(uint64(len(steps)))]
	m.late++
	name := m.h.jobName(migName, step)
	res := failed(modelCommands[step])
	if succeeded {
		res = ok(modelCommands[step])
	}
	m.h.create(m.modelPod(fmt.Sprintf("%s-late-%d", name, m.late), name, fmt.Sprintf("stale-%d", m.late), res, m.h.now.Add(time.Hour)))
}

// orphanOf deletes the try's Job while its pod runs on.
func (m *model) orphanOf(step string, j *batchv1.Job) {
	m.late++
	o := &orphan{step: step, job: j.Name, pod: fmt.Sprintf("%s-orphan-%d", j.Name, m.late), uid: j.UID, phase: m.phase()}
	m.h.create(m.modelPod(o.pod, o.job, string(o.uid), nil, m.h.now))
	m.h.del(j)
	m.orphan = o
}

// endOrphan ends the pod of the deleted Job, with the effect of its step.
func (m *model) endOrphan() {
	o := m.orphan
	m.orphan = nil
	m.log = append(m.log, "the pod of a deleted Job ends in "+string(m.phase()))
	m.h.del(&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: testNS, Name: o.pod}})
	m.h.create(m.modelPod(o.pod, o.job, string(o.uid), ok(modelCommands[o.step]), m.h.now))
	m.acted(o.step)
	m.k.ended[o.uid] = true
}

// wait moves the time to the rollback's next try, or a minute on.
func (m *model) wait() {
	if rb := m.h.machine(migName, vmID).Rollback; rb != nil && rb.NextAttemptAt != nil && rb.NextAttemptAt.After(m.h.now) {
		m.h.now = rb.NextAttemptAt.Time
		return
	}
	m.h.now = m.h.now.Add(time.Minute)
}

// write writes spec.resolve[id] = {choice, ask} as the runbook says: an entry
// refused as it stands is deleted before it is written again.
func (m *model) write(id string, on bool, ask int64) {
	choice := migrationv1alpha1.RollbackDecisionSourceIsOff
	if on {
		choice = migrationv1alpha1.RollbackDecisionSourceIsOn
	}
	m.log = append(m.log, fmt.Sprintf("%s=%s for question %d (open %d)", id, choice, ask, m.h.question()))
	if id == vmID {
		if rf := m.h.machine(migName, vmID).Rollback.Refused; rf != nil && rf.Choice == choice && rf.Ask == ask {
			m.h.ask(func(mg *migrationv1alpha1.Migration) {
				delete(mg.Spec.Resolve, id)
				mg.Generation++
			})
			m.k.pass()
		}
		if ask != 0 && ask == m.h.question() {
			m.named[modelEntry{string(choice), ask}] = true
		}
	}
	m.h.ask(resolveFor(id, choice, ask, "kubectl-edit", m.h.now))
}

// decide writes a person's entry for the open question, also while a try
// runs; with no question open it names the next one.
func (m *model) decide(on bool) {
	if rbEnded(m.phase()) {
		return
	}
	ask := m.h.question()
	if ask == 0 {
		ask = m.gen() + 1
	}
	m.write(vmID, on, ask)
}

// decideWhileATryRuns writes a person's entry while the phase's try runs, then
// ends the try as e says.
func (m *model) decideWhileATryRuns(e uint64, on bool) {
	step, j := m.running()
	if j == nil {
		return
	}
	asked := m.phase() == rbNeedsAPerson
	m.decide(on)
	m.k.pass()
	if rb := m.h.machine(migName, vmID).Rollback; asked && m.phase() == rbNeedsAPerson && rb.Decision == nil {
		m.fatalf("the entry written while a try runs is not recorded")
	}
	if now := m.h.job(migName, step); now == nil || now.UID != j.UID || m.k.ended[j.UID] {
		// The product did not wait for the try; it acts all the same.
		m.acted(step)
		m.k.ended[j.UID] = true
		return
	}
	switch e {
	case evDecideThenCut:
		m.end(step, cutOff(modelCommands[step]), true)
	case evDecideThenFail:
		m.end(step, failed(modelCommands[step]), true)
	default:
		m.end(step, m.answer(step), false)
	}
}

// outage is k passes in which no Job reaches the provider and the provider of
// the landing module does not act.
func (m *model) outage(passes uint64) {
	for range passes {
		if step, j := m.current(); j != nil && m.r.coin() {
			m.end(step, cutOff(modelCommands[step]), m.r.coin())
		}
		if m.r.coin() {
			m.wait()
		}
		m.k.pass()
	}
}

// otherField edits a field of the spec that is not spec.resolve.
func (m *model) otherField() {
	m.h.ask(func(mg *migrationv1alpha1.Migration) {
		mg.Spec.Cutover = &metav1.Time{Time: m.h.now.Add(time.Hour)}
		mg.Generation++
	})
}

func (m *model) event(e uint64) {
	if m.orphan != nil && m.r.coin() {
		m.endOrphan()
	}
	m.log = append(m.log, modelEvents[e]+" in "+string(m.phase()))
	k := m.k
	step, j := m.current()
	switch e {
	case evSucceeds:
		if j != nil {
			m.end(step, m.answer(step), false)
		}
	case evFails:
		if j != nil {
			// A step that fails may have acted before it failed.
			m.end(step, failed(modelCommands[step]), m.r.coin())
		}
	case evCutAfterActing, evCutBeforeActing:
		if j != nil {
			m.end(step, cutOff(modelCommands[step]), e == evCutAfterActing)
		}
	case evLostAfterActing, evLostBeforeActing:
		if j != nil {
			if e == evLostAfterActing {
				m.acted(step)
			}
			k.lose(step)
		}
	case evLateSucceeds, evLateFails:
		m.lateJob(e == evLateSucceeds)
	case evOutage:
		m.outage(1 + m.r.below(4))
		return
	case evTime:
		m.wait()
	case evRestart:
		k.restart = true
		k.pass()
		k.restart = false
		return
	case evDecide:
		m.decide(m.r.coin())
	case evProvide:
		k.provide()
	case evDecideThenCut, evDecideThenFail, evDecideThenSucceed:
		m.decideWhileATryRuns(e, m.r.coin())
	case evOrphan:
		if m.orphan != nil {
			break
		}
		if step, j = m.running(); j != nil {
			m.orphanOf(step, j)
			if m.phase() == rbNeedsAPerson {
				m.decide(m.r.coin())
			}
		}
	case evOtherMachine:
		ask := m.h.question()
		if ask == 0 {
			ask = m.gen() + 1
		}
		m.write("vm-2", m.r.coin(), ask)
	case evOtherField:
		m.otherField()
	case evEarly:
		if m.h.question() == 0 && !rbEnded(m.phase()) {
			m.write(vmID, m.srcOn, m.gen()+1+m.r.oneOf(0, 1, 2))
		}
	case evOlderAsk:
		if q := m.h.question(); q > 1 && m.r.coin() {
			m.write(vmID, m.r.coin(), m.r.oneOf(olderAsks(q)...))
		} else if q != 0 {
			m.write(vmID, m.r.coin(), q+1+m.r.oneOf(0, 1))
		}
	}
	k.pass()
}

// to brings the rollback to the phase p, the steps named answering that they
// failed; with sourceRuns a failing unfence acted before it failed.
func (m *model) to(p migrationv1alpha1.RollbackPhase, fails []string, sourceRuns bool) {
	m.h.t.Helper()
	for range 30 {
		if m.phase() == p {
			return
		}
		m.wait()
		// CheckingSourceOff follows a person's source-is-off for the open question.
		if q := m.h.question(); p == rbCheckingSourceOff && q != 0 && !m.named[modelEntry{string(migrationv1alpha1.RollbackDecisionSourceIsOff), q}] {
			m.write(vmID, false, q)
		}
		if step, j := m.current(); j != nil {
			res, acted := m.answer(step), false
			if slices.Contains(fails, step) {
				res, acted = failed(modelCommands[step]), sourceRuns && step == unfenceStep
			}
			m.end(step, res, acted)
		}
		m.k.provide()
		m.k.pass()
	}
	m.fatalf("the rollback did not reach %s", p)
}

// drain ends the outage: every Job answers with the world's verdict, the
// provider acts, and a pod of a deleted Job ends, with its effect, while the
// product waits for it in the phase its Job was deleted in or once the
// rollback ended, so a phase left without waiting for it is seen. When the
// fence again keeps failing, the machine waits for a person, who answers each
// question once, with the truth, naming its id.
func (m *model) drain(refenceFails bool) {
	m.h.t.Helper()
	m.log = append(m.log, fmt.Sprintf("the outage ends (the fence again fails: %v)", refenceFails))
	answered := int64(0)
	for range 60 {
		m.k.pass()
		if rbEnded(m.phase()) && m.orphan == nil {
			return
		}
		q := m.h.question()
		switch step, j := m.current(); {
		case j != nil && step == refenceStep && refenceFails && (q == 0 || q != answered):
			m.end(step, failed(modelCommands[step]), false)
		case j != nil:
			m.end(step, m.answer(step), false)
		case m.orphan != nil && (m.orphan.phase == m.phase() || rbEnded(m.phase())):
			m.endOrphan()
		case m.phase() == rbNeedsAPerson && refenceFails && q != 0 && q != answered:
			m.write(vmID, m.srcOn, q)
			answered = q
		}
		m.wait()
		m.k.provide()
	}
	m.fatalf("the rollback did not end after the outage")
}

// ended wants the only ends there are: RolledBack with the source running and
// the target destroyed, or RollbackFailed with the target running.
func (m *model) ended() {
	h, k := m.h, m.k
	h.t.Helper()
	mc := h.machine(migName, vmID)
	ws := h.workspace(k.name)
	switch m.phase() {
	case rbRolledBack:
		if !m.srcOn || mc.Phase != migrationv1alpha1.MachinePhaseRolledBack || ws != nil || !slices.Contains(k.p.Destroyed, k.name) {
			m.fatalf("rolled back: the machine is %s and the target %v; want the source running and the target destroyed", mc.Phase, ws != nil)
		}
	case rbRollbackFailed:
		if m.srcOn || mc.Phase != migrationv1alpha1.MachinePhaseFailed || ws == nil || wsVar(ws, landing.VarPowerState) != landing.PowerRunning {
			m.fatalf("the rollback failed: the machine is %s and the target %v; want the source off and the target running", mc.Phase, ws != nil)
		}
	default:
		m.fatalf("the rollback ended in %s", m.phase())
	}
}

var modelRoutes = []struct {
	phase      migrationv1alpha1.RollbackPhase
	fails      []string
	sourceRuns bool
}{
	{rbStoppingTarget, nil, false}, {rbUnfencingSource, nil, false}, {rbProbing, nil, false}, {rbDestroyDecided, nil, false},
	{rbDestroying, nil, false}, {rbRolledBack, nil, false},
	{rbUndoingRefencingSource, []string{unfenceStep}, false}, {rbUndoingStartingTarget, []string{unfenceStep}, false},
	{rbRollbackFailed, []string{unfenceStep}, false}, {rbNeedsAPerson, []string{unfenceStep, refenceStep}, false},
	{rbNeedsAPerson, []string{unfenceStep, refenceStep}, true},
	{rbCheckingSourceOff, []string{unfenceStep, refenceStep}, false}, {rbCheckingSourceOff, []string{unfenceStep, refenceStep}, true},
}

// Every event in every phase, in a Migration of one machine and of two, then
// the end of the outage: the rollback ends RolledBack with the source running
// or RollbackFailed with the target running.
func TestTheRollbackModelEveryPhaseAndEvent(t *testing.T) {
	for _, two := range []bool{false, true} {
		for _, route := range modelRoutes {
			name := string(route.phase)
			if route.sourceRuns {
				name += " (the source runs)"
			}
			if two {
				name += " (two machines)"
			}
			for e := range uint64(evCount) {
				t.Run(name+"/"+modelEvents[e], func(t *testing.T) {
					t.Parallel()
					m := newModel(t, e+1, two)
					m.to(route.phase, route.fails, route.sourceRuns)
					m.event(e)
					if rbEnded(route.phase) && m.phase() != route.phase {
						m.fatalf("an ended rollback moved")
					}
					m.drain(false)
					m.ended()
					if !two {
						m.k.settled()
					}
				})
			}
		}
	}
}

// 2,048 random sequences of the events, each ended by the end of the outage.
func TestTheRollbackModelRandomSequences(t *testing.T) {
	for _, seed := range []uint64{1, 7, 42, 1009, 65537, 271828, 314159, 2026121} {
		for i := range uint64(256) {
			s := seed*1_000_003 + i
			t.Run(fmt.Sprintf("%d-%d", seed, i), func(t *testing.T) {
				t.Parallel()
				m := newModel(t, s, false)
				for range 4 + m.r.below(12) {
					m.event(m.r.below(evCount))
				}
				m.drain(m.r.coin())
				m.ended()
			})
		}
	}
}

// The reviewer's case: a person writes source-is-on while a fence try runs,
// and the try fences the source after all. The entry is checked by a probe of
// the source's address, which finds the source off: the target is never
// destroyed, the entry is refused, a new question is asked, and the status
// says why the entry was not followed.
func TestASourceIsOnWrittenWhileAFenceTryRunsIsCheckedByAProbe(t *testing.T) {
	const why = "was not followed: the probe of the source's address did not answer"
	for _, c := range []struct {
		name string
		e    uint64
	}{{"cut off after it fenced", evDecideThenCut}, {"fails after it fenced", evDecideThenFail}, {"succeeds", evDecideThenSucceed}} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			m := newModel(t, 1, false)
			m.to(rbNeedsAPerson, []string{unfenceStep, refenceStep}, true)
			if !m.srcOn {
				m.fatalf("the source does not run before the entry")
			}
			q0 := m.h.question()
			m.decideWhileATryRuns(c.e, true)
			if m.srcOn {
				m.fatalf("the try did not fence the source")
			}
			asked := c.e == evDecideThenSucceed
			for range 30 {
				m.k.pass()
				rb := m.h.machine(migName, vmID).Rollback
				if asked || rbEnded(rb.Phase) {
					break
				}
				switch step, j := m.current(); {
				case j != nil && step == refenceStep && rb.Phase == rbUndoingRefencingSource:
					m.end(step, failed(modelCommands[step]), false)
					asked = true
				case j != nil:
					m.end(step, m.answer(step), false)
				}
				m.wait()
			}
			if c.e != evDecideThenSucceed {
				m.k.pass()
				mc := m.h.machine(migName, vmID)
				if rb := mc.Rollback; rb.Phase != rbNeedsAPerson || rb.Decision != nil || rb.Refused == nil || rb.Ask == nil ||
					rb.Ask.ID <= q0 || !strings.Contains(rb.Message, why) || mc.Error == nil || !strings.Contains(mc.Error.Message, why) {
					m.fatalf("the entry is not refused, with a new question and the reason shown: %+v", mc.Error)
				}
			}
			if m.k.destroying() || slices.Contains(m.k.p.Destroyed, m.k.name) {
				m.fatalf("the target is destroyed on the entry")
			}
			m.drain(false)
			m.ended()
			if m.phase() != rbRollbackFailed {
				m.fatalf("the rollback ended in %s; want RollbackFailed with the target running", m.phase())
			}
		})
	}
}

// The reviewer's case: while the probe of a source-is-off runs, a person
// writes an entry for the question not yet asked; the probe answers, the
// decision is refused, and the entry stays refused once that question is open.
func TestAnEntryWrittenWhileTheSourceOffProbeRunsStaysRefused(t *testing.T) {
	for _, on := range []bool{true, false} {
		t.Run(fmt.Sprint("source-is-on ", on), func(t *testing.T) {
			t.Parallel()
			m := newModel(t, 1, false)
			m.to(rbCheckingSourceOff, []string{unfenceStep, refenceStep}, true)
			ask := m.gen() + 1
			m.write(vmID, on, ask)
			m.k.pass()
			step, j := m.current()
			if j == nil || step != sourceProbeStep {
				m.fatalf("no probe runs in %s", m.phase())
			}
			m.end(step, m.answer(step), false)
			for i := 0; i < 10 && m.phase() == rbCheckingSourceOff; i++ {
				m.wait()
				m.k.pass()
			}
			if rb := m.h.machine(migName, vmID).Rollback; rb.Phase != rbNeedsAPerson || rb.Ask == nil || rb.Ask.ID != ask ||
				rb.Decision != nil || rb.Refused == nil || rb.Refused.Ask != ask {
				m.fatalf("the rollback is %+v with the refusal %+v; want question %d open and its early entry refused", rb, rb.Refused, ask)
			}
			m.drain(false)
			m.ended()
		})
	}
}

// A fence try's Job is deleted while its pod runs on; a person's entry then
// waits for that pod, so the fence it brings cannot follow the decision: the
// decision is taken once that try has ended.
func TestADecisionWaitsForThePodOfADeletedFenceTry(t *testing.T) {
	m := newModel(t, 1, false)
	m.to(rbNeedsAPerson, []string{unfenceStep, refenceStep}, true)
	step, j := m.running()
	if j == nil || step != refenceStep {
		m.fatalf("no fence try runs while a person is asked")
	}
	m.orphanOf(step, j)
	m.decide(true)
	for range 3 {
		m.wait()
		m.k.pass()
	}
	if rb := m.h.machine(migName, vmID).Rollback; rb.Phase != rbNeedsAPerson || rb.Decision == nil {
		m.fatalf("the rollback left NeedsAPerson while a pod of its fence try runs")
	}
	m.endOrphan()
	m.drain(false)
	m.ended()
	if m.phase() != rbRollbackFailed || slices.Contains(m.k.p.Destroyed, m.k.name) {
		m.fatalf("the rollback ended in %s; want RollbackFailed with the target running", m.phase())
	}
}
