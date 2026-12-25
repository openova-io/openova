package migration

import (
	"errors"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	migrationv1alpha1 "github.com/openova-io/openova/products/vm-migration/api/v1alpha1"
	"github.com/openova-io/openova/products/vm-migration/internal/jobs"
	"github.com/openova-io/openova/products/vm-migration/internal/landing"
	"github.com/openova-io/openova/products/vm-migration/internal/landing/landingtest"
	"github.com/openova-io/openova/products/vm-migration/internal/probe"
	"github.com/openova-io/openova/products/vm-migration/internal/result"
)

// tracker drives the passes and remembers every Job it saw.
type tracker struct {
	h                 *harness
	p                 *landingtest.Provider
	name              string
	seen              map[string][]string
	uids              map[string]types.UID
	finished, fails   map[string]bool
	restart, answered bool
	// silent: a probe after a person's source-is-off got no answer.
	silent bool
	cuts   int
	each   func()
	lost   map[string]bool
	ended  map[types.UID]bool
}

func track(h *harness) *tracker {
	h.t.Helper()
	return &tracker{
		h: h, p: &landingtest.Provider{Client: h.c}, name: h.wsName(migName),
		seen: map[string][]string{}, uids: map[string]types.UID{}, finished: map[string]bool{}, lost: map[string]bool{},
		ended: map[types.UID]bool{},
	}
}

// look records the Jobs there are now.
func (k *tracker) look() {
	h := k.h
	h.t.Helper()
	for _, name := range h.jobNames() {
		j := h.jobByName(name)
		if uid, ok := k.uids[name]; ok && uid != j.UID && !k.ended[uid] {
			h.t.Fatalf("the Job %s was created again while the one before it had not ended", name)
		}
		k.uids[name] = j.UID
		k.seen[name] = workerArgs(h.t, j)
	}
}

// pass runs a reconciler once, after a cut one when the tracker restarts.
func (k *tracker) pass() {
	h := k.h
	h.t.Helper()
	if k.restart {
		k.cuts++
		if k.cuts%2 == 0 {
			h.failStatus = 1
		} else {
			h.failCreate = 1
		}
		if _, err := h.reconcileErr(migName); err != nil && !errors.Is(err, errCut) {
			h.t.Fatal(err)
		}
		h.failStatus, h.failCreate = 0, 0
		k.look()
	}
	h.reconcile(migName)
	k.look()
	if k.each != nil {
		k.each()
	}
}

// provide plays the provider of the landing module once.
func (k *tracker) provide() {
	k.h.t.Helper()
	if err := k.p.Reconcile(k.h.ctx, types.NamespacedName{Namespace: testNS, Name: k.name}); err != nil {
		k.h.t.Fatal(err)
	}
	k.look()
}

func (k *tracker) finish(step string, res *result.Result) {
	k.h.t.Helper()
	if j := k.h.job(migName, step); j != nil {
		k.ended[j.UID] = true
	}
	if rb := k.h.machine(migName, vmID).Rollback; step == sourceProbeStep && res != nil && res.Error != nil && probe.NoAnswer(res.Error.Reason) && probe.SourceOff(res.Data) && rb != nil && rb.Phase == rbCheckingSourceOff {
		k.silent = true
	}
	k.h.finish(migName, step, res, true)
	k.finished[step] = true
	if step == sourceProbeStep && res != nil && res.OK {
		k.answered = true
	}
}

// lose deletes the Jobs of the steps and their pods, as an ended lifetime does.
func (k *tracker) lose(steps ...string) {
	h := k.h
	h.t.Helper()
	for _, step := range steps {
		name := h.jobName(migName, step)
		if slices.Contains(h.jobNames(), name) {
			h.del(h.jobByName(name))
		}
		if err := h.c.DeleteAllOf(h.ctx, &corev1.Pod{}, client.InNamespace(testNS), client.MatchingLabels{jobNameLabel: name}); err != nil {
			h.t.Fatal(err)
		}
		delete(k.uids, name)
		delete(k.seen, name)
		k.finished[step], k.lost[step] = false, true
	}
}

func (k *tracker) destroying() bool {
	ws := k.h.workspace(k.name)
	return ws != nil && ws.GetDeletionTimestamp() != nil
}

// released says the decision to destroy the target is recorded.
func (k *tracker) released() bool {
	return slices.Contains([]migrationv1alpha1.RollbackPhase{rbDestroyDecided, rbDestroying, rbRolledBack}, k.rollbackPhase())
}

func (k *tracker) rollbackPhase() migrationv1alpha1.RollbackPhase {
	if rb := k.h.machine(migName, vmID).Rollback; rb != nil {
		return rb.Phase
	}
	return ""
}

func (k *tracker) until(want migrationv1alpha1.MachinePhase) {
	k.h.t.Helper()
	k.upTo(func() bool { return k.h.machine(migName, vmID).Phase == want }, string(want))
}

// upTo passes, ends the source Jobs and plays the provider until done holds.
func (k *tracker) upTo(done func() bool, what string) {
	h := k.h
	h.t.Helper()
	ends := []struct{ step, command string }{
		{unfenceStep, "unfence"}, {sourceProbeStep, "probe"}, {refenceStep, "fence"}, {cancelStep, "remove-stale-snapshots"},
	}
	for range 20 {
		k.pass()
		if done() {
			return
		}
		// Time passes to the next try of a rollback that waits.
		if rb := h.machine(migName, vmID).Rollback; rb != nil && rb.NextAttemptAt != nil && rb.NextAttemptAt.After(h.now) {
			h.now = rb.NextAttemptAt.Time
		}
		for _, e := range ends {
			switch j := h.job(migName, e.step); {
			case j == nil || k.ended[j.UID]:
			case k.fails[e.step] && e.step == sourceProbeStep:
				k.finish(e.step, noAnswer(e.command))
			case k.fails[e.step]:
				k.finish(e.step, failed(e.command))
			default:
				k.finish(e.step, ok(e.command))
			}
		}
		k.provide()
	}
	m := h.machine(migName, vmID)
	h.t.Fatalf("the machine is %s with %+v and the Jobs are %q; want %s", m.Phase, m.Error, h.jobNames(), what)
}

func (k *tracker) ran(step string) bool {
	_, ok := k.seen[k.h.jobName(migName, step)]
	return ok
}

// touched says a Job fenced, unfenced or powered off the source.
func (k *tracker) touched() []string {
	var out []string
	for name, args := range k.seen {
		if len(args) > 0 && (args[0] == "fence" || args[0] == "unfence") || slices.Contains(args, "--powered-off") {
			out = append(out, name)
		}
	}
	return out
}

// settled passes three more times and wants nothing to change.
func (k *tracker) settled() {
	h := k.h
	h.t.Helper()
	before := h.get(migName).Status.DeepCopy()
	jobs := h.jobNames()
	for range 3 {
		k.pass()
	}
	if after := h.get(migName).Status; !reflect.DeepEqual(*before, after) {
		h.t.Fatalf("the status moved after the end:\n%+v\n%+v", *before, after)
	}
	if got := h.jobNames(); !slices.Equal(got, jobs) {
		h.t.Fatalf("the Jobs moved after the end: %q, then %q", jobs, got)
	}
}

// stopFirst wants the target stopped from the unfence until the source is fenced
// again, and destroyed only after the source answered and the decision was recorded.
func (k *tracker) stopFirst() {
	h := k.h
	h.t.Helper()
	// A person's source-is-off stands for the fence only with a probe of the
	// source's address that got no answer.
	var decided migrationv1alpha1.RollbackDecision
	if rb := h.machine(migName, vmID).Rollback; rb != nil && rb.Decision != nil {
		decided = rb.Decision.Choice
	}
	refenced := k.finished[refenceStep] && !k.fails[refenceStep] || decided == migrationv1alpha1.RollbackDecisionSourceIsOff && k.silent
	if ws := h.workspace(k.name); ws != nil && (k.ran(unfenceStep) || k.lost[unfenceStep]) && !refenced {
		_, out, _ := landing.Observe(ws)
		if set, seen := wsVar(ws, landing.VarPowerState), out[landing.VarPowerState]; set != landing.PowerStopped || seen != "" && seen != landing.PowerStopped {
			h.t.Fatalf("the source is unfenced and not fenced again while the target %s is set %q and reports %q", k.name, set, seen)
		}
	}
	// A person's source-is-on does not stand for the probe's answer.
	if (k.destroying() || slices.Contains(k.p.Destroyed, k.name)) && (!k.answered || !k.released()) {
		h.t.Fatalf("the target %s is destroyed before the source answered (%v) and the decision was recorded (%+v)",
			k.name, k.answered, h.machine(migName, vmID).Fence)
	}
}

// failedRollbackEnd wants the source fenced again, the target running, nothing destroyed.
func failedRollbackEnd(t *testing.T, h *harness, k *tracker) {
	t.Helper()
	m := h.machine(migName, vmID)
	if m.Error == nil || m.Error.Phase != migrationv1alpha1.MachinePhaseRollingBack || m.Error.Reason != "" ||
		!strings.Contains(m.Error.Message, "the source is fenced again, the target runs again and nothing was destroyed") {
		t.Fatalf("the error is %+v; want the failed rollback that started the target again", m.Error)
	}
	ws := h.workspace(k.name)
	if ws == nil || wsVar(ws, landing.VarPowerState) != landing.PowerRunning || len(k.p.Destroyed) > 0 || !k.ran(refenceStep) {
		t.Fatalf("the target %s runs %v, destroyed %q, fenced again %v", k.name, ws != nil, k.p.Destroyed, k.ran(refenceStep))
	}
	if m.Fence == nil || m.Fence.State != migrationv1alpha1.FenceStateFenced {
		t.Fatalf("the fence is %+v; want Fenced", m.Fence)
	}
	h.wantMigration(migrationv1alpha1.MigrationPhaseFailed)
	if c := h.condition(migName, migrationv1alpha1.ConditionRollbackOpen); c == nil || c.Status != metav1.ConditionFalse || c.Reason != ReasonRollbackFailed {
		t.Fatalf("the rollback window is %+v; want it closed as failed", c)
	}
}

func (h *harness) jobByName(name string) *batchv1.Job {
	h.t.Helper()
	j := &batchv1.Job{}
	if err := h.c.Get(h.ctx, client.ObjectKey{Namespace: testNS, Name: name}, j); err != nil {
		h.t.Fatal(err)
	}
	return j
}

func (h *harness) pv(name string) *corev1.PersistentVolume {
	h.t.Helper()
	pv := &corev1.PersistentVolume{}
	err := h.c.Get(h.ctx, client.ObjectKey{Name: name}, pv)
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		h.t.Fatal(err)
	}
	return pv
}

func (h *harness) ask(mutate func(*migrationv1alpha1.Migration)) {
	h.t.Helper()
	mig := h.get(migName)
	mutate(mig)
	h.update(mig)
}

func askRollback(m *migrationv1alpha1.Migration) {
	m.Spec.Rollback = &migrationv1alpha1.MigrationRollback{Requested: true, Reason: "the application does not start"}
}

func askAccept(m *migrationv1alpha1.Migration) {
	m.Spec.Accept = true
	if m.Annotations == nil {
		m.Annotations = map[string]string{}
	}
	m.Annotations[requestedByAnnotation] = "alice"
}

func unfenced(f *migrationv1alpha1.Fence) bool {
	return f == nil || f.State == migrationv1alpha1.FenceStateNone
}

func (h *harness) wantMigration(phase migrationv1alpha1.MigrationPhase) {
	h.t.Helper()
	if got := h.get(migName).Status.Phase; got != phase {
		h.t.Fatalf("the Migration is %s; want %s", got, phase)
	}
}

// landed brings the machine of a warm plan through its cutover to Landed.
func landed(t *testing.T) (*harness, *tracker) {
	t.Helper()
	return landedWith(t, nil)
}

// landedWith is landed in a world changed first, as by twoMachines.
func landedWith(t *testing.T, mutate func(*world)) (*harness, *tracker) {
	t.Helper()
	h := startCutover(t, mutate)
	h.fenced()
	h.converted()
	k := track(h)
	k.pass()
	k.provide()
	k.pass()
	h.want(migName, migrationv1alpha1.MachinePhaseValidating)
	k.pass()
	h.now = h.now.Add(5 * time.Minute)
	k.finish("probe", ok("probe"))
	k.pass()
	h.want(migName, migrationv1alpha1.MachinePhaseLanded)
	if c := h.condition(migName, migrationv1alpha1.ConditionRollbackOpen); c == nil || c.Status != metav1.ConditionTrue {
		t.Fatalf("the rollback window is %+v; want it open after the landing", c)
	}
	return h, k
}

// rollingBack lands the machine and asks its rollback, the steps named failing.
func rollingBack(t *testing.T, fails ...string) (*harness, *tracker) {
	t.Helper()
	h, k := landed(t)
	k.each, k.fails = k.stopFirst, map[string]bool{}
	for _, step := range fails {
		k.fails[step] = true
	}
	h.ask(askRollback)
	return h, k
}

func TestRehearsalNeverFences(t *testing.T) {
	t.Run("a warm plan", func(t *testing.T) { rehearsal(t, func(*world) {}) })
	// A cold machine's rehearsal copies the running source once.
	t.Run("a cold plan", func(t *testing.T) { rehearsal(t, cold) })
}

func rehearsal(t *testing.T, plan func(*world)) {
	h := newHarness(t)
	h.cfg.RehearsalSubnetID = "subnet-r"
	w := newWorld()
	cutoverFacts(w)
	plan(w)
	h.install(w)
	h.migration(migName, func(m *migrationv1alpha1.Migration) {
		c := metav1.NewTime(t0)
		m.Spec.Cutover = &c
		m.Spec.Rehearsal = true
	})
	k := track(h)
	k.p.ExtraOutputs = map[string]interface{}{"private_address": "10.8.0.7"}
	k.pass()
	k.provide()
	k.pass()
	h.want(migName, migrationv1alpha1.MachinePhaseInitialCopy)
	h.bind(migName)
	h.now = h.now.Add(time.Minute)
	k.finish("c0", copied(0, "cid-root-0", "cid-data-0"))
	k.pass()
	h.want(migName, migrationv1alpha1.MachinePhaseConverting)
	h.now = h.now.Add(interval)
	k.pass()
	if args := strings.Join(k.seen[h.jobName(migName, "convert")], " "); !strings.Contains(args, ",ip=10.8.0.7,") {
		t.Fatalf("the convert Job runs %q; want the rehearsal address in it", args)
	}
	k.finish("convert", ok("convert"))
	k.pass()
	k.pass()
	h.want(migName, migrationv1alpha1.MachinePhaseLanding)
	k.pass()
	k.provide()
	k.pass()
	h.want(migName, migrationv1alpha1.MachinePhaseValidating)
	k.pass()
	if args := strings.Join(k.seen[h.jobName(migName, "probe")], " "); args != "probe --address 10.8.0.7 --port 22" {
		t.Fatalf("the probe runs %q; want the rehearsal address", args)
	}
	k.finish("probe", ok("probe"))
	k.until(migrationv1alpha1.MachinePhaseRolledBack)
	h.wantMigration(migrationv1alpha1.MigrationPhaseRolledBack)
	m := h.machine(migName, vmID)
	if touched := k.touched(); len(touched) > 0 || k.ran(sourceProbeStep) || !unfenced(m.Fence) {
		t.Fatalf("the Jobs %q fenced, unfenced or powered off the source (fence %+v, source probed %v)", touched, m.Fence, k.ran(sourceProbeStep))
	}
	if h.workspace(k.name) != nil || !slices.Contains(k.p.Destroyed, k.name) {
		t.Fatalf("the rehearsal %s is not destroyed (destroyed %q)", k.name, k.p.Destroyed)
	}
}

func TestAcceptNeverDestroys(t *testing.T) {
	h, k := landed(t)
	// A volume the landing never got to retain is retained before its object goes.
	pv := h.pv("pv-2001")
	pv.Spec.PersistentVolumeReclaimPolicy = corev1.PersistentVolumeReclaimDelete
	if err := h.c.Update(h.ctx, pv); err != nil {
		t.Fatal(err)
	}
	last := map[string]corev1.PersistentVolumeReclaimPolicy{}
	k.each = func() {
		for _, name := range []string{"pv-2000", "pv-2001"} {
			if pv := h.pv(name); pv != nil {
				last[name] = pv.Spec.PersistentVolumeReclaimPolicy
			}
		}
	}
	h.ask(askAccept)
	k.until(migrationv1alpha1.MachinePhaseAccepted)
	h.wantMigration(migrationv1alpha1.MigrationPhaseAccepted)
	for _, name := range []string{"pv-2000", "pv-2001"} {
		if h.pv(name) != nil || last[name] != corev1.PersistentVolumeReclaimRetain {
			t.Fatalf("the volume %s is there or was not retained before it went (last policy %q)", name, last[name])
		}
	}
	if len(k.p.Destroyed) > 0 || !slices.Equal(k.p.Orphaned, []string{k.name}) || !slices.Equal(k.p.PoliciesAtDeletion[k.name], []string{"Observe"}) {
		t.Fatalf("destroyed %q, orphaned %q, policies at the deletion %q; want %s orphaned with Observe only",
			k.p.Destroyed, k.p.Orphaned, k.p.PoliciesAtDeletion[k.name], k.name)
	}
	if got := h.get(migName).Status.AcceptedBy; got != "alice (not attested)" {
		t.Fatalf("accepted by %q; want alice marked as not attested", got)
	}
	wantCondition(t, h.condition(migName, migrationv1alpha1.ConditionRollbackOpen), metav1.ConditionFalse, ReasonAccepted,
		"the Migration is accepted (asked by alice (not attested)): its machines stay where they landed and it cannot be rolled back")

	h.ask(askRollback)
	k.pass()
	k.pass()
	h.want(migName, migrationv1alpha1.MachinePhaseAccepted)
	h.wantMigration(migrationv1alpha1.MigrationPhaseAccepted)
	wantCondition(t, h.condition(migName, migrationv1alpha1.ConditionRollbackOpen), metav1.ConditionFalse, ReasonAlreadyAccepted,
		"a rollback was asked after the acceptance and is ignored (asked by alice (not attested)): the machines stay where they landed")
	if k.ran(unfenceStep) || len(k.p.Destroyed) > 0 {
		t.Fatalf("a rollback after the acceptance unfenced the source (%v) or destroyed %q", k.ran(unfenceStep), k.p.Destroyed)
	}
}

func TestARollbackStopsTheTargetBringsTheSourceBackThenDestroysIt(t *testing.T) {
	h, k := rollingBack(t)
	for i := 0; h.job(migName, unfenceStep) == nil; i++ {
		if i == 20 {
			t.Fatalf("no unfence Job among %q", h.jobNames())
		}
		k.pass()
		if h.job(migName, unfenceStep) == nil {
			k.provide()
		}
	}
	args := strings.Join(k.seen[h.jobName(migName, unfenceStep)], " ")
	if !strings.HasPrefix(args, "unfence --provider-url ") || !strings.Contains(args, "--vm vm-1 --migration mig --phase-generation 2 --rollback-generation ") {
		t.Fatalf("the unfence Job runs %q", args)
	}
	if ws := h.workspace(k.name); ws == nil || wsVar(ws, landing.VarPowerState) != landing.PowerStopped || len(k.p.Destroyed) > 0 {
		t.Fatalf("the source is unfenced before the target %s was stopped and kept (destroyed %q)", k.name, k.p.Destroyed)
	}
	k.pass()
	if k.ran(sourceProbeStep) {
		t.Fatalf("the source is probed before its unfence ended: %q", h.jobNames())
	}
	k.finish(unfenceStep, ok("unfence"))
	// One pass stores the unfence's outcome, the next deletes its Job and
	// enters the probe, the one after starts it.
	k.pass()
	if rb := h.machine(migName, vmID).Rollback; rb.Phase != rbUnfencingSource || rb.Job == nil ||
		rb.Job.Outcome != migrationv1alpha1.RollbackJobOutcomeSucceeded || h.job(migName, unfenceStep) == nil {
		t.Fatalf("the rollback is %+v with the Jobs %q; want the unfence's outcome stored before its Job goes", rb, h.jobNames())
	}
	k.pass()
	if got := k.rollbackPhase(); got != rbProbing || k.ran(sourceProbeStep) || h.job(migName, unfenceStep) != nil {
		t.Fatalf("the rollback is %q with the Jobs %q; want Probing and no probe yet", got, h.jobNames())
	}
	k.pass()
	// The probe reads from the source's provider that the address is the
	// source's own: it runs with the source's flags and role.
	if args := strings.Join(k.seen[h.jobName(migName, sourceProbeStep)], " "); !strings.HasPrefix(args, "probe --provider-url ") ||
		!strings.Contains(args, " --vm vm-1 --migration mig --address 10.0.0.5 --port ") || !strings.Contains(args, " --phase-generation ") {
		t.Fatalf("the source probe runs %q; want the source's own address tied to the source", args)
	}
	if role := h.job(migName, sourceProbeStep).Spec.Template.Labels[jobs.LabelRole]; role != jobs.RoleSource {
		t.Fatalf("the source probe runs as %q; want %q, the role holding the source's credentials", role, jobs.RoleSource)
	}
	k.pass()
	k.provide()
	if len(k.p.Destroyed) > 0 || h.workspace(k.name) == nil {
		t.Fatalf("the target %s is destroyed before the source answered (destroyed %q)", k.name, k.p.Destroyed)
	}
	k.finish(sourceProbeStep, ok("probe"))
	k.until(migrationv1alpha1.MachinePhaseRolledBack)
	rolledBackEnd(t, h, k)
	if rb := h.machine(migName, vmID).Rollback; rb.Message != "" || rb.Attempts != 0 {
		t.Fatalf("the rollback is %+v; want nothing to say", rb)
	}
	for _, name := range []string{"pv-2000", "pv-2001"} {
		if pv := h.pv(name); pv != nil && pv.Spec.PersistentVolumeReclaimPolicy != corev1.PersistentVolumeReclaimDelete {
			t.Fatalf("the volume %s keeps the policy %q; want Delete", name, pv.Spec.PersistentVolumeReclaimPolicy)
		}
	}
}

// copyingTracked starts the first copy of a warm plan and tracks it.
func copyingTracked(t *testing.T) (*harness, *tracker) {
	t.Helper()
	h := newHarness(t)
	h.install(newWorld())
	h.migration(migName, func(*migrationv1alpha1.Migration) {})
	h.copying(migName)
	k := track(h)
	k.look()
	return h, k
}

func TestACancelMidCopyLeavesTheSourceUntouched(t *testing.T) {
	h, k := copyingTracked(t)
	h.ask(func(m *migrationv1alpha1.Migration) { m.Spec.Cancel = []string{vmID} })
	k.pass()
	if h.job(migName, "c0") != nil {
		t.Fatalf("the copy still runs: %q", h.jobNames())
	}
	args := strings.Join(k.seen[h.jobName(migName, cancelStep)], " ")
	if !strings.HasPrefix(args, "remove-stale-snapshots --provider-url ") || !strings.HasSuffix(args, "--vm vm-1 --migration mig --older-than-minutes 0") {
		t.Fatalf("the cancel runs %q", args)
	}
	k.finish(cancelStep, ok("remove-stale-snapshots"))
	k.until(migrationv1alpha1.MachinePhaseCanceled)
	h.wantMigration(migrationv1alpha1.MigrationPhaseCanceled)
	m := h.machine(migName, vmID)
	if touched := k.touched(); len(touched) > 0 || !unfenced(m.Fence) || h.warnings() != 0 {
		t.Fatalf("the Jobs %q touched the source (fence %+v) or a snapshot was left", touched, m.Fence)
	}
	if h.claim(migName, rootKey) != nil || h.claim(migName, dataKey) != nil || h.workspace(k.name) != nil || !slices.Contains(k.p.Destroyed, k.name) {
		t.Fatalf("the claims or the Workspace %s are left (destroyed %q)", k.name, k.p.Destroyed)
	}
}

func TestEveryRequestIsSafeToRepeatAfterARestart(t *testing.T) {
	t.Run("a rollback", func(t *testing.T) {
		h, k := rollingBack(t)
		k.restart = true
		k.until(migrationv1alpha1.MachinePhaseRolledBack)
		if !k.ran(sourceProbeStep) {
			t.Fatalf("the source was not probed: %q", h.jobNames())
		}
		rolledBackEnd(t, h, k)
		k.settled()
	})
	t.Run("a failed rollback", func(t *testing.T) {
		h, k := rollingBack(t, unfenceStep)
		k.restart = true
		k.until(migrationv1alpha1.MachinePhaseFailed)
		failedRollbackEnd(t, h, k)
		k.settled()
	})
	t.Run("an acceptance", func(t *testing.T) {
		h, k := landed(t)
		k.restart = true
		h.ask(askAccept)
		k.until(migrationv1alpha1.MachinePhaseAccepted)
		if len(k.p.Destroyed) > 0 || !slices.Equal(k.p.Orphaned, []string{k.name}) || h.pv("pv-2000") != nil || h.pv("pv-2001") != nil {
			t.Fatalf("destroyed %q, orphaned %q; want %s kept and the volume objects gone", k.p.Destroyed, k.p.Orphaned, k.name)
		}
		k.settled()
	})
	t.Run("a cancel", func(t *testing.T) {
		h, k := copyingTracked(t)
		k.restart = true
		h.ask(func(m *migrationv1alpha1.Migration) { m.Spec.Cancel = []string{vmID} })
		k.until(migrationv1alpha1.MachinePhaseCanceled)
		if touched := k.touched(); len(touched) > 0 || !k.ran(cancelStep) || !slices.Contains(k.p.Destroyed, k.name) {
			t.Fatalf("the Jobs %q touched the source, or the snapshots or the Workspace were left", touched)
		}
		k.settled()
	})
}

func TestAcceptAndRollbackCannotBothWin(t *testing.T) {
	t.Run("asked together", func(t *testing.T) {
		h, k := landed(t)
		h.ask(func(m *migrationv1alpha1.Migration) { askAccept(m); askRollback(m) })
		k.until(migrationv1alpha1.MachinePhaseAccepted)
		h.wantMigration(migrationv1alpha1.MigrationPhaseAccepted)
		wantCondition(t, h.condition(migName, migrationv1alpha1.ConditionRollbackOpen), metav1.ConditionFalse, ReasonAlreadyAccepted,
			"a rollback was asked after the acceptance and is ignored (asked by alice (not attested)): the machines stay where they landed")
		if k.ran(unfenceStep) || len(k.p.Destroyed) > 0 {
			t.Fatalf("the rollback won too: unfenced %v, destroyed %q", k.ran(unfenceStep), k.p.Destroyed)
		}
	})
	t.Run("the acceptance first", func(t *testing.T) {
		h, k := landed(t)
		h.ask(askAccept)
		k.pass()
		h.ask(askRollback)
		k.until(migrationv1alpha1.MachinePhaseAccepted)
		h.wantMigration(migrationv1alpha1.MigrationPhaseAccepted)
		if k.ran(unfenceStep) || len(k.p.Destroyed) > 0 {
			t.Fatalf("the rollback won too: unfenced %v, destroyed %q", k.ran(unfenceStep), k.p.Destroyed)
		}
	})
	t.Run("the rollback first", func(t *testing.T) {
		h, k := landed(t)
		h.ask(askRollback)
		k.pass()
		h.want(migName, migrationv1alpha1.MachinePhaseRollingBack)
		h.ask(askAccept)
		k.until(migrationv1alpha1.MachinePhaseRolledBack)
		h.wantMigration(migrationv1alpha1.MigrationPhaseRolledBack)
		if len(k.p.Orphaned) > 0 || h.get(migName).Status.AcceptedBy != "" || !k.ran(unfenceStep) {
			t.Fatalf("the acceptance won too: orphaned %q, accepted by %q", k.p.Orphaned, h.get(migName).Status.AcceptedBy)
		}
	})
}

func TestAFailedUnfenceStartsTheTargetAgain(t *testing.T) {
	for _, step := range []string{unfenceStep, sourceProbeStep} {
		t.Run(step, func(t *testing.T) {
			h, k := rollingBack(t, step)
			k.until(migrationv1alpha1.MachinePhaseFailed)
			failedRollbackEnd(t, h, k)
			k.settled()
		})
	}
}

func TestACancelAwaitingTheCutoverIsNeverFenced(t *testing.T) {
	h := newHarness(t)
	w := newWorld()
	cutoverFacts(w)
	cold(w)
	h.install(w)
	h.migration(migName, func(m *migrationv1alpha1.Migration) {
		c := metav1.NewTime(t0.Add(time.Hour))
		m.Spec.Cutover = &c
	})
	k := track(h)
	k.pass()
	k.provide()
	k.pass()
	h.want(migName, migrationv1alpha1.MachinePhaseAwaitingCutover)
	h.ask(func(m *migrationv1alpha1.Migration) { m.Spec.Cancel = []string{vmID} })
	k.pass()
	if h.job(migName, cancelStep) == nil {
		t.Fatalf("no cancel Job among %q", h.jobNames())
	}
	// The cutover time comes while the cancel Job runs.
	h.now = h.now.Add(2 * time.Hour)
	for range 3 {
		k.pass()
		k.provide()
	}
	if touched := k.touched(); len(touched) > 0 || k.ran(fenceStep) {
		t.Fatalf("the Jobs %q fenced the source of a machine being canceled", touched)
	}
	k.finish(cancelStep, ok("remove-stale-snapshots"))
	k.until(migrationv1alpha1.MachinePhaseCanceled)
	h.wantMigration(migrationv1alpha1.MigrationPhaseCanceled)
	if m := h.machine(migName, vmID); len(k.touched()) > 0 || !unfenced(m.Fence) {
		t.Fatalf("the Jobs %q touched the source (fence %+v)", k.touched(), m.Fence)
	}
}

func TestTheUnfenceWaitsForARunningFence(t *testing.T) {
	h := startCutover(t, nil)
	k := track(h)
	k.pass()
	if h.job(migName, fenceStep) == nil {
		t.Fatalf("no fence Job among %q", h.jobNames())
	}
	h.ask(askRollback)
	for range 3 {
		k.pass()
		k.provide()
	}
	h.want(migName, migrationv1alpha1.MachinePhaseRollingBack)
	if k.ran(unfenceStep) {
		t.Fatalf("the source is unfenced while its fence runs: %q", h.jobNames())
	}
	k.finish(fenceStep, ok("fence"))
	k.until(migrationv1alpha1.MachinePhaseRolledBack)
	if m := h.machine(migName, vmID); !k.ran(unfenceStep) || !k.ran(sourceProbeStep) || m.Fence == nil || m.Fence.State != migrationv1alpha1.FenceStateReleased {
		t.Fatalf("the fence is %+v; want the source unfenced after its fence and probed", m.Fence)
	}
}

func TestAnAcceptOnceRecordedStaysAfterItIsWithdrawn(t *testing.T) {
	withdraw := func(m *migrationv1alpha1.Migration) {
		m.Spec.Accept = false
		askRollback(m)
	}
	t.Run("recorded", func(t *testing.T) {
		h, k := landed(t)
		h.ask(askAccept)
		k.pass()
		h.ask(withdraw)
		k.until(migrationv1alpha1.MachinePhaseAccepted)
		h.wantMigration(migrationv1alpha1.MigrationPhaseAccepted)
		if k.ran(unfenceStep) || len(k.p.Destroyed) > 0 {
			t.Fatalf("a rollback took over a recorded acceptance: unfenced %v, destroyed %q", k.ran(unfenceStep), k.p.Destroyed)
		}
	})
	t.Run("lost before it was recorded", func(t *testing.T) {
		h, k := landed(t)
		h.ask(askAccept)
		h.failStatus = 1
		if _, err := h.reconcileErr(migName); !errors.Is(err, errCut) {
			t.Fatalf("the pass ended with %v; want its status write cut", err)
		}
		h.failStatus = 0
		h.ask(withdraw)
		k.until(migrationv1alpha1.MachinePhaseRolledBack)
		h.wantMigration(migrationv1alpha1.MigrationPhaseRolledBack)
		if len(k.p.Orphaned) > 0 || !slices.Contains(k.p.Destroyed, k.name) {
			t.Fatalf("an acceptance that was never recorded acted: orphaned %q, destroyed %q", k.p.Orphaned, k.p.Destroyed)
		}
	})
}

func TestTheRequesterIsRecorded(t *testing.T) {
	older, newer := metav1.NewTime(t0.Add(-time.Hour)), metav1.NewTime(t0)
	entry := func(manager, subresource string, at *metav1.Time, raw string) metav1.ManagedFieldsEntry {
		return metav1.ManagedFieldsEntry{
			Manager: manager, Operation: metav1.ManagedFieldsOperationUpdate, Subresource: subresource, Time: at,
			FieldsType: "FieldsV1", FieldsV1: &metav1.FieldsV1{Raw: []byte(raw)},
		}
	}
	mig := &migrationv1alpha1.Migration{ObjectMeta: objMeta(migName)}
	mig.ManagedFields = []metav1.ManagedFieldsEntry{
		entry("kubectl-edit", "", &newer, `{"f:spec":{"f:rollback":{".":{},"f:requested":{}}}}`),
		entry("old-tool", "", &older, `{"f:spec":{"f:rollback":{}}}`),
		entry("kubectl-patch", "", &older, `{"f:spec":{"f:accept":{}}}`),
		entry("migration-controller", "status", &newer, `{"f:spec":{"f:cancel":{}}}`),
	}
	if got := asked(mig, "rollback"); got != "" {
		t.Fatalf("a rollback the spec does not ask names %q", got)
	}
	askRollback(mig)
	mig.Spec.Accept = true
	mig.Spec.Cancel = []string{vmID}
	for field, want := range map[string]string{
		"rollback": " (asked by kubectl-edit at 2026-12-01T09:00:00Z)",
		"accept":   " (asked by kubectl-patch at 2026-12-01T08:00:00Z)",
		"cancel":   "",
	} {
		if got := asked(mig, field); got != want {
			t.Fatalf("the %s is %q; want %q", field, got, want)
		}
	}
	// The name the client writes is kept beside the field manager, as not attested.
	mig.Annotations = map[string]string{requestedByAnnotation: "alice"}
	if got, want := asked(mig, "rollback"), " (asked by kubectl-edit, for alice (not attested) at 2026-12-01T09:00:00Z)"; got != want {
		t.Fatalf("the rollback is %q; want %q", got, want)
	}
	if who, at := requester(mig, "cancel"); who != "alice (not attested)" || at != nil {
		t.Fatalf("the cancel was asked by %q at %v; want alice marked as not attested and no time", who, at)
	}
}

func TestAFailedCutoverRollsItsGroupBack(t *testing.T) {
	plan := &migrationv1alpha1.MigrationPlan{}
	plan.Spec.VMs = []migrationv1alpha1.PlanVM{
		{ID: "vm-1", Group: "g"}, {ID: "vm-2", Group: "g"}, {ID: "vm-3", Group: "g"},
		{ID: "vm-4", Group: "h"}, {ID: "vm-5"}, {ID: "vm-6", Group: "g"},
	}
	for _, c := range []struct {
		name      string
		failedIn  migrationv1alpha1.MachinePhase
		landed    migrationv1alpha1.MachinePhase
		converted migrationv1alpha1.MachinePhase
	}{
		{"a machine failed in its final copy", migrationv1alpha1.MachinePhaseFinalSync, migrationv1alpha1.MachinePhaseRollingBack, migrationv1alpha1.MachinePhaseRollingBack},
		{"a machine failed before its fence", migrationv1alpha1.MachinePhaseSyncing, migrationv1alpha1.MachinePhaseLanded, migrationv1alpha1.MachinePhaseConverting},
	} {
		t.Run(c.name, func(t *testing.T) {
			mig := &migrationv1alpha1.Migration{ObjectMeta: objMeta(migName)}
			mig.Status.VMs = []migrationv1alpha1.MachineStatus{
				{ID: "vm-1", Phase: migrationv1alpha1.MachinePhaseFailed, Error: &migrationv1alpha1.MachineError{Phase: c.failedIn}},
				{ID: "vm-2", Phase: migrationv1alpha1.MachinePhaseLanded},
				{ID: "vm-3", Phase: migrationv1alpha1.MachinePhaseConverting},
				{ID: "vm-4", Phase: migrationv1alpha1.MachinePhaseLanded},
				{ID: "vm-5", Phase: migrationv1alpha1.MachinePhaseValidating},
				{ID: "vm-6", Phase: migrationv1alpha1.MachinePhaseSyncing},
			}
			p := &pass{now: metav1.NewTime(t0), ready: true, plan: plan, mig: mig}
			p.requests()
			var got []migrationv1alpha1.MachinePhase
			for _, m := range mig.Status.VMs {
				got = append(got, m.Phase)
			}
			want := []migrationv1alpha1.MachinePhase{
				migrationv1alpha1.MachinePhaseFailed, c.landed, c.converted, migrationv1alpha1.MachinePhaseLanded,
				migrationv1alpha1.MachinePhaseValidating, migrationv1alpha1.MachinePhaseSyncing,
			}
			if !slices.Equal(got, want) {
				t.Fatalf("the machines are %v; want %v", got, want)
			}
		})
	}
}

// rolledBackEnd wants the source running, never fenced again, the target destroyed.
func rolledBackEnd(t *testing.T, h *harness, k *tracker) {
	t.Helper()
	m := h.want(migName, migrationv1alpha1.MachinePhaseRolledBack)
	if m.Fence == nil || m.Fence.State != migrationv1alpha1.FenceStateReleased || m.Error != nil ||
		m.Rollback == nil || m.Rollback.Phase != rbRolledBack {
		t.Fatalf("the fence is %+v, the error %+v and the rollback %+v; want Released, no error and RolledBack", m.Fence, m.Error, m.Rollback)
	}
	if k.ran(refenceStep) || h.workspace(k.name) != nil || !slices.Contains(k.p.Destroyed, k.name) {
		t.Fatalf("fenced again %v, the target %s is there %v, destroyed %q", k.ran(refenceStep), k.name, h.workspace(k.name) != nil, k.p.Destroyed)
	}
	h.wantMigration(migrationv1alpha1.MigrationPhaseRolledBack)
	wantCondition(t, h.condition(migName, migrationv1alpha1.ConditionRollbackOpen), metav1.ConditionFalse, ReasonRolledBack,
		"the Migration was rolled back: the sources run again")
}

// Once the destroy began, no Job lost after it is asked again nor the source fenced.
func TestADestroyBegunNeverFencesTheSourceAgain(t *testing.T) {
	h, k := rollingBack(t)
	k.upTo(k.destroying, "the destroy begun")
	if !k.answered || !k.released() || len(k.p.Destroyed) > 0 {
		t.Fatalf("the destroy began with the source answered %v and the decision recorded %v (destroyed %q)", k.answered, k.released(), k.p.Destroyed)
	}
	k.lose(sourceProbeStep, unfenceStep)
	k.fails = map[string]bool{sourceProbeStep: true, unfenceStep: true}
	k.until(migrationv1alpha1.MachinePhaseRolledBack)
	if k.ran(sourceProbeStep) || k.ran(unfenceStep) {
		t.Fatalf("a Job was asked again after the record: %q", h.jobNames())
	}
	rolledBackEnd(t, h, k)
	k.settled()
}

// toTheRecord cuts the status write of the pass that first reads the probe's success.
func toTheRecord(t *testing.T) (*harness, *tracker) {
	t.Helper()
	h, k := rollingBack(t)
	k.upTo(func() bool { return h.job(migName, sourceProbeStep) != nil }, "the source probe")
	k.finish(sourceProbeStep, ok("probe"))
	h.failStatus = 1
	if _, err := h.reconcileErr(migName); !errors.Is(err, errCut) {
		t.Fatalf("the pass ended with %v; want its status write cut", err)
	}
	h.failStatus = 0
	k.look()
	k.stopFirst()
	if k.released() || k.destroying() {
		t.Fatalf("the decision is recorded %v or the destroy began %v by a pass whose status was lost", k.released(), k.destroying())
	}
	return h, k
}

func TestARestartBetweenTheRecordAndTheDestroy(t *testing.T) {
	t.Run("the record was written", func(t *testing.T) {
		h, k := rollingBack(t)
		k.upTo(k.released, "the decision recorded")
		if k.destroying() || h.workspace(k.name) == nil {
			t.Fatalf("the destroy began in the pass that recorded the decision")
		}
		// A restart, the Jobs gone, a probe that would fail: the record carries it.
		k.lose(sourceProbeStep, unfenceStep)
		k.fails = map[string]bool{sourceProbeStep: true, unfenceStep: true}
		k.restart = true
		k.until(migrationv1alpha1.MachinePhaseRolledBack)
		if k.ran(sourceProbeStep) || k.ran(unfenceStep) {
			t.Fatalf("a Job was asked again after the record: %q", h.jobNames())
		}
		rolledBackEnd(t, h, k)
		k.settled()
	})
	t.Run("the record was cut", func(t *testing.T) {
		h, k := toTheRecord(t)
		k.until(migrationv1alpha1.MachinePhaseRolledBack)
		rolledBackEnd(t, h, k)
	})
	// A probe Job gone before its outcome was read gave no answer: the probe
	// runs again after its delay, and the source's answer then decides.
	t.Run("the record was cut and the probe's Job lost", func(t *testing.T) {
		h, k := toTheRecord(t)
		k.lose(sourceProbeStep)
		k.pass()
		rb := h.machine(migName, vmID).Rollback
		if rb == nil || rb.Phase != rbProbing || rb.Job == nil || rb.Job.Outcome != migrationv1alpha1.RollbackJobOutcomeLost ||
			rb.Attempts != 1 || !strings.Contains(rb.LastError, "was gone before its outcome was read") || rb.FailingSince == nil {
			t.Fatalf("the rollback is %+v; want Probing with the lost Job counted as one try", rb)
		}
		k.pass()
		if h.job(migName, sourceProbeStep) != nil {
			t.Fatalf("the probe ran again before its delay")
		}
		h.now = h.now.Add(rbFirstDelay)
		k.until(migrationv1alpha1.MachinePhaseRolledBack)
		rolledBackEnd(t, h, k)
		k.settled()
	})
}

func TestTheTargetStaysStoppedUntilTheSourceIsFencedAgain(t *testing.T) {
	h, k := rollingBack(t, sourceProbeStep)
	k.upTo(func() bool { return h.job(migName, refenceStep) != nil }, "the fence again")
	for range 3 {
		k.pass()
		k.provide()
		ws := h.workspace(k.name)
		_, out, _ := landing.Observe(ws)
		if set := wsVar(ws, landing.VarPowerState); set != landing.PowerStopped || out[landing.VarPowerState] != landing.PowerStopped {
			t.Fatalf("the target is set %q and reports %q while the source is fenced again", set, out[landing.VarPowerState])
		}
		h.want(migName, migrationv1alpha1.MachinePhaseRollingBack)
	}
	k.finish(refenceStep, ok("fence"))
	k.until(migrationv1alpha1.MachinePhaseFailed)
	failedRollbackEnd(t, h, k)
	k.settled()
}

// A refence the provider refuses leaves the source's state not known: the
// machine waits for a person, still rolling back, with the target stopped.
func TestAFailedRefenceKeepsTheTargetStopped(t *testing.T) {
	for _, step := range []string{unfenceStep, sourceProbeStep} {
		t.Run(step, func(t *testing.T) {
			h, k := rollingBack(t, step, refenceStep)
			k.upTo(func() bool { return k.rollbackPhase() == rbNeedsAPerson }, "NeedsAPerson")
			m := h.want(migName, migrationv1alpha1.MachinePhaseRollingBack)
			if m.Error == nil || m.Error.Phase != migrationv1alpha1.MachinePhaseRollingBack || m.Error.Reason != "" ||
				!strings.Contains(m.Error.Message, "the source could not be fenced again") ||
				m.Rollback == nil || m.Rollback.Ask == nil || !strings.HasSuffix(m.Error.Message, "the source's state is not known; the target stays stopped; a person answers question "+
				strconv.FormatInt(m.Rollback.Ask.ID, 10)+" (rollback.ask) with spec.resolve") {
				t.Fatalf("the error is %+v; want the source's state not known and the target stopped", m.Error)
			}
			if rb := m.Rollback; rb == nil || !strings.HasPrefix(m.Error.Message, short(rb.Message)) || rb.NextAttemptAt == nil ||
				!rb.NextAttemptAt.Time.Equal(h.now.Add(rbMostDelay)) {
				t.Fatalf("the rollback is %+v; want NeedsAPerson saying why, the refence tried again in %v", rb, rbMostDelay)
			}
			ws := h.workspace(k.name)
			if ws == nil || wsVar(ws, landing.VarPowerState) != landing.PowerStopped || len(k.p.Destroyed) > 0 || !k.ran(refenceStep) {
				t.Fatalf("the target %s is there %v and set to run, or destroyed %q, or the source was not fenced again", k.name, ws != nil, k.p.Destroyed)
			}
			h.wantMigration(migrationv1alpha1.MigrationPhaseRollingBack)
			if c := h.condition(migName, migrationv1alpha1.ConditionRollbackOpen); c == nil || c.Status != metav1.ConditionFalse ||
				c.Reason != ReasonRollingBack || !strings.HasSuffix(c.Message, "a person decides (spec.resolve) for: "+vmID) {
				t.Fatalf("the rollback window is %+v; want it rolling back and naming the machine a person decides", c)
			}
			k.settled()
			k.provide()
			if ws := h.workspace(k.name); ws == nil || wsVar(ws, landing.VarPowerState) != landing.PowerStopped {
				t.Fatalf("the target %s was started after the failed fence again", k.name)
			}
		})
	}
}

// A module that does not report the server's power is not seen running.
func TestAnUndoSaysTheTargetRunsOnlyWhenItIsSeen(t *testing.T) {
	h, k := rollingBack(t, unfenceStep)
	k.p.ExtraOutputs = map[string]interface{}{landing.VarPowerState: ""}
	k.until(migrationv1alpha1.MachinePhaseFailed)
	m := h.machine(migName, vmID)
	if m.Error == nil || strings.Contains(m.Error.Message, "runs again") ||
		!strings.HasSuffix(m.Error.Message, "the source is fenced again and nothing was destroyed; the target was not seen running") {
		t.Fatalf("the error is %+v; want the target not seen running", m.Error)
	}
	if len(k.p.Destroyed) > 0 || !k.ran(refenceStep) {
		t.Fatalf("destroyed %q, fenced again %v", k.p.Destroyed, k.ran(refenceStep))
	}
	k.settled()
}

func TestADestroyThatCannotCompleteSaysTheSourceRuns(t *testing.T) {
	h, k := rollingBack(t)
	k.upTo(k.released, "the decision recorded")
	// The Workspace is released as kept before the destroy begins.
	ws := h.workspace(k.name)
	if err := unstructured.SetNestedStringSlice(ws.Object, []string{landing.PolicyObserve}, "spec", "managementPolicies"); err != nil {
		t.Fatal(err)
	}
	h.update(ws)
	h.del(h.workspace(k.name))
	// One pass enters the destroy, the next finds the target kept.
	k.pass()
	if got := k.rollbackPhase(); got != rbDestroying {
		t.Fatalf("the rollback is %q; want Destroying", got)
	}
	k.pass()
	m := h.want(migName, migrationv1alpha1.MachinePhaseFailed)
	if m.Error == nil || m.Error.Phase != migrationv1alpha1.MachinePhaseRollingBack ||
		!strings.Contains(m.Error.Message, "the source runs; the target could not be removed") {
		t.Fatalf("the error is %+v; want the source running and the target not removed", m.Error)
	}
	if m.Rollback == nil || m.Rollback.Phase != rbRolledBack || m.Rollback.Message != m.Error.Message {
		t.Fatalf("the rollback is %+v; want RolledBack saying the target could not be removed", m.Rollback)
	}
	if k.ran(refenceStep) || len(k.p.Destroyed) > 0 || !k.released() {
		t.Fatalf("fenced again %v, destroyed %q, the decision %+v", k.ran(refenceStep), k.p.Destroyed, m.Fence)
	}
	h.wantMigration(migrationv1alpha1.MigrationPhaseFailed)
	k.settled()
}

// The failed unfence Job goes while the source is fenced again: nothing forward runs.
func TestALostFailedUnfenceNeverResumesTheForwardPath(t *testing.T) {
	h, k := rollingBack(t, unfenceStep)
	k.upTo(func() bool { return h.job(migName, refenceStep) != nil }, "the fence again")
	if k.finished[refenceStep] {
		t.Fatalf("setup: the fence again already ended")
	}
	k.lose(unfenceStep)
	k.fails = map[string]bool{}
	for range 20 {
		k.pass()
		for _, e := range []struct{ step, command string }{{unfenceStep, "unfence"}, {sourceProbeStep, "probe"}} {
			if h.job(migName, e.step) != nil && !k.finished[e.step] {
				k.finish(e.step, ok(e.command))
			}
		}
		k.provide()
	}
	if h.job(migName, unfenceStep) != nil || k.ran(sourceProbeStep) {
		t.Fatalf("the forward path ran beside the fence again: %q", h.jobNames())
	}
	if k.released() || k.destroying() || h.workspace(k.name) == nil || len(k.p.Destroyed) > 0 {
		t.Fatalf("the decision %v, the destroy %v, the target there %v, destroyed %q while the source is fenced again",
			k.released(), k.destroying(), h.workspace(k.name) != nil, k.p.Destroyed)
	}
	if h.job(migName, refenceStep) == nil || k.finished[refenceStep] || k.rollbackPhase() != rbUndoingRefencingSource {
		t.Fatalf("the rollback is %q with the Jobs %q; want the fence again still running", k.rollbackPhase(), h.jobNames())
	}
	h.want(migName, migrationv1alpha1.MachinePhaseRollingBack)
	k.until(migrationv1alpha1.MachinePhaseFailed)
	failedRollbackEnd(t, h, k)
	if m := h.machine(migName, vmID); m.Rollback == nil || m.Rollback.Phase != rbRollbackFailed {
		t.Fatalf("the rollback is %+v; want RollbackFailed", m.Rollback)
	}
	k.settled()
}

func TestADestroyTheProviderKeepsFailingShowsItsLastErrorAndCount(t *testing.T) {
	h, k := rollingBack(t)
	k.upTo(k.destroying, "the destroy begun")
	const why = "the volume is still attached"
	for try := int32(1); try <= 3; try++ {
		ws := h.workspace(k.name)
		if err := unstructured.SetNestedSlice(ws.Object, []interface{}{map[string]interface{}{
			"type": "Synced", "status": "False", "reason": "ReconcileError", "message": why, "observedGeneration": ws.GetGeneration(),
		}}, "status", "conditions"); err != nil {
			t.Fatal(err)
		}
		h.status(ws)
		h.now = h.now.Add(rbMostDelay)
		k.pass()
		m := h.machine(migName, vmID)
		if rb := m.Rollback; rb == nil || rb.Phase != rbDestroying || rb.Attempts != try ||
			rb.LastError != "the target is not destroyed yet: "+why {
			t.Fatalf("try %d: the rollback is %+v; want Destroying with the count and the provider's error", try, rb)
		}
		if m.Error == nil || m.Error.Message != "the target is not destroyed yet: "+why {
			t.Fatalf("try %d: the error is %+v; want the provider's error", try, m.Error)
		}
		if rb := m.Rollback; rb.NextAttemptAt == nil || !rb.NextAttemptAt.Time.Equal(h.now.Add(rbDelay(rbDestroying, try))) {
			t.Fatalf("try %d: the next try is at %v; want %v later", try, rb.NextAttemptAt, rbDelay(rbDestroying, try))
		}
	}
	h.now = h.now.Add(rbMostDelay)
	k.until(migrationv1alpha1.MachinePhaseRolledBack)
	if rb := h.machine(migName, vmID).Rollback; rb.Attempts != 0 || rb.LastError != "" {
		t.Fatalf("the rollback is %+v; want the count and the error cleared", rb)
	}
	rolledBackEnd(t, h, k)
	k.settled()
}

// A provider that does not answer, or a Job gone before its outcome is read, is
// no verdict: the phase stays and its action is tried again, later each time.
func TestAnUnreachableProviderIsTriedAgainNeverAVerdict(t *testing.T) {
	cases := []struct {
		name, step, command string
		fails               []string
		phase               migrationv1alpha1.RollbackPhase
		end                 migrationv1alpha1.MachinePhase
	}{
		{"the unfence", unfenceStep, "unfence", nil, rbUnfencingSource, migrationv1alpha1.MachinePhaseRolledBack},
		{"the fence again", refenceStep, "fence", []string{unfenceStep}, rbUndoingRefencingSource, migrationv1alpha1.MachinePhaseFailed},
	}
	delays := []time.Duration{30 * time.Second, time.Minute, 2 * time.Minute, 4 * time.Minute, 8 * time.Minute, rbMostDelay, rbMostDelay}
	for _, c := range cases {
		for _, lost := range []bool{false, true} {
			name, why := c.name+" cut off", "the provider did not answer in time"
			if lost {
				name, why = c.name+" lost", "was gone before its outcome was read"
			}
			t.Run(name, func(t *testing.T) {
				h, k := rollingBack(t, c.fails...)
				k.upTo(func() bool { return h.job(migName, c.step) != nil }, c.name)
				since, gen := h.now, h.machine(migName, vmID).Rollback.Generation
				try := int32(0)
				for _, d := range delays {
					try++
					if lost {
						k.lose(c.step)
					} else {
						k.finish(c.step, cutOff(c.command))
					}
					k.pass()
					m := h.want(migName, migrationv1alpha1.MachinePhaseRollingBack)
					rb := m.Rollback
					if rb.Phase != c.phase || rb.Generation != gen || rb.Attempts != try || !strings.Contains(rb.LastError, why) {
						t.Fatalf("try %d: the rollback is %+v; want %s kept with the count and the error", try, rb, c.phase)
					}
					if rb.FailingSince == nil || !rb.FailingSince.Time.Equal(since) || rb.NextAttemptAt == nil || !rb.NextAttemptAt.Time.Equal(h.now.Add(d)) {
						t.Fatalf("try %d: failing since %v, the next try at %v; want %v and %v later", try, rb.FailingSince, rb.NextAttemptAt, since, d)
					}
					if m.Error == nil || m.Error.Message != rb.LastError {
						t.Fatalf("try %d: the error is %+v; want the last error", try, m.Error)
					}
					stopped(t, h, k)
					// Nothing is tried again before its time.
					jobs := h.jobNames()
					k.pass()
					if got := h.machine(migName, vmID).Rollback; got.Attempts != try || got.Phase != c.phase || !slices.Equal(h.jobNames(), jobs) {
						t.Fatalf("try %d: tried again early: %+v, the Jobs %q, then %q", try, got, jobs, h.jobNames())
					}
					h.now = rb.NextAttemptAt.Time
					k.pass()
					if j := h.job(migName, c.step); j == nil || k.ended[j.UID] {
						t.Fatalf("try %d: the step %s was not started again: %q", try, c.step, h.jobNames())
					}
				}
				k.fails = map[string]bool{}
				k.until(c.end)
				if rb := h.machine(migName, vmID).Rollback; rb.Attempts != 0 || rb.LastError != "" || rb.FailingSince != nil || rb.NextAttemptAt != nil {
					t.Fatalf("the rollback is %+v; want the count, the error and the times cleared", rb)
				}
				if c.end == migrationv1alpha1.MachinePhaseFailed {
					failedRollbackEnd(t, h, k)
				} else {
					rolledBackEnd(t, h, k)
				}
				k.settled()
			})
		}
	}
}

// stopped wants the target set and seen stopped.
func stopped(t *testing.T, h *harness, k *tracker) {
	t.Helper()
	ws := h.workspace(k.name)
	if ws == nil {
		t.Fatalf("the target %s is gone", k.name)
	}
	if _, out, _ := landing.Observe(ws); wsVar(ws, landing.VarPowerState) != landing.PowerStopped || out[landing.VarPowerState] == landing.PowerRunning {
		t.Fatalf("the target %s is set %q and reports %q; want it stopped", k.name, wsVar(ws, landing.VarPowerState), out[landing.VarPowerState])
	}
}

// needsAPerson brings the machine to the phase where a person decides: the
// unfence and the fence again both answer that they failed.
func needsAPerson(t *testing.T) (*harness, *tracker) {
	t.Helper()
	h, k := rollingBack(t, unfenceStep, refenceStep)
	k.upTo(func() bool { return k.rollbackPhase() == rbNeedsAPerson }, "a person asked")
	if m := h.want(migName, migrationv1alpha1.MachinePhaseRollingBack); m.Error == nil ||
		!strings.Contains(m.Error.Message, "the source's state is not known; the target stays stopped; a person answers question") {
		t.Fatalf("the error is %+v; want a person asked", m.Error)
	}
	if rb := h.machine(migName, vmID).Rollback; rb.Ask == nil || rb.Ask.ID != int64(rb.Generation) || rb.Ask.Since == nil || rb.Ask.What == "" {
		t.Fatalf("the rollback is %+v with the question %+v; want a question published", rb, rb.Ask)
	}
	stopped(t, h, k)
	return h, k
}

// The source fenced again after a person was asked: the rollback goes on by itself.
func TestARefenceThatSucceedsAfterAPersonWasAskedGoesOn(t *testing.T) {
	h, k := needsAPerson(t)
	for try := int32(1); try <= 2; try++ {
		h.now = h.machine(migName, vmID).Rollback.NextAttemptAt.Time
		k.pass()
		if j := h.job(migName, refenceStep); j == nil || k.ended[j.UID] {
			t.Fatalf("try %d: the source is not fenced again: %q", try, h.jobNames())
		}
		k.finish(refenceStep, failed("fence"))
		k.pass()
		rb := h.want(migName, migrationv1alpha1.MachinePhaseRollingBack).Rollback
		if rb.Phase != rbNeedsAPerson || rb.Attempts != try || !strings.Contains(rb.LastError, "the host did not answer") ||
			rb.NextAttemptAt == nil || !rb.NextAttemptAt.Time.Equal(h.now.Add(rbMostDelay)) {
			t.Fatalf("try %d: the rollback is %+v; want a person asked and a try again in %v", try, rb, rbMostDelay)
		}
		stopped(t, h, k)
	}
	k.fails = map[string]bool{}
	k.until(migrationv1alpha1.MachinePhaseFailed)
	failedRollbackEnd(t, h, k)
	if rb := h.machine(migName, vmID).Rollback; rb.Phase != rbRollbackFailed || rb.Decision != nil {
		t.Fatalf("the rollback is %+v; want RollbackFailed without a person's decision", rb)
	}
	k.settled()
}

// resolve writes a person's answer for the first machine.
func resolve(choice migrationv1alpha1.RollbackDecision, ask int64, by string, at time.Time) func(*migrationv1alpha1.Migration) {
	return resolveFor(vmID, choice, ask, by, at)
}

// resolveFor writes a person's entry of spec.resolve for a machine as the API
// server records it: a new generation and the writer's managed field. The
// entries of the other machines stay.
func resolveFor(id string, choice migrationv1alpha1.RollbackDecision, ask int64, by string, at time.Time) func(*migrationv1alpha1.Migration) {
	return func(m *migrationv1alpha1.Migration) {
		if m.Spec.Resolve == nil {
			m.Spec.Resolve = map[string]migrationv1alpha1.RollbackResolve{}
		}
		m.Spec.Resolve[id] = migrationv1alpha1.RollbackResolve{Choice: choice, Ask: ask}
		m.Generation++
		m.ManagedFields = append(m.ManagedFields, metav1.ManagedFieldsEntry{
			Manager: by, Operation: metav1.ManagedFieldsOperationUpdate, Time: &metav1.Time{Time: at}, FieldsType: "FieldsV1",
			FieldsV1: &metav1.FieldsV1{Raw: []byte(`{"f:spec":{"f:resolve":{"f:` + id + `":{}}}}`)},
		})
	}
}

// question is the id of the machine's open question; none is open at zero.
func (h *harness) question() int64 {
	if rb := h.machine(migName, vmID).Rollback; rb != nil && rb.Ask != nil {
		return rb.Ask.ID
	}
	return 0
}

// refusals drains the events and returns the refused entries of spec.resolve.
func (h *harness) refusals() []string {
	var out []string
	for {
		select {
		case e := <-h.rec.Events:
			if r, ok := strings.CutPrefix(e, corev1.EventTypeWarning+" "+EventResolveRefused+" "); ok {
				out = append(out, r)
			}
		default:
			return out
		}
	}
}

// refused wants the entry refused once and recorded with its writer.
func refused(t *testing.T, h *harness, choice migrationv1alpha1.RollbackDecision, why string) {
	t.Helper()
	rb := h.machine(migName, vmID).Rollback
	if rb.Refused == nil || rb.Refused.Choice != choice || rb.Refused.By != "kubectl-edit" {
		t.Fatalf("the rollback is %+v with the refusal %+v; want %q refused", rb, rb.Refused, choice)
	}
	if got := h.refusals(); len(got) != 1 || got[0] != "machine "+vmID+": "+why {
		t.Fatalf("the refusals are %q; want one saying %q", got, why)
	}
}

// decided wants the person's choice recorded with its writer and time.
func decided(t *testing.T, h *harness, phase migrationv1alpha1.RollbackPhase, choice migrationv1alpha1.RollbackDecision, at time.Time) {
	t.Helper()
	rb := h.machine(migName, vmID).Rollback
	if rb.Phase != phase || rb.Decision == nil || rb.Decision.Choice != choice || rb.Decision.By != "kubectl-edit" ||
		rb.Decision.At == nil || !rb.Decision.At.Time.Equal(at) || rb.Decision.Ask != h.get(migName).Spec.Resolve[vmID].Ask || rb.Refused != nil {
		t.Fatalf("the rollback is %+v with the decision %+v; want %s decided as %q by kubectl-edit at %v", rb, rb.Decision, phase, choice, at)
	}
}

// noAnswer is the probe tool's verdict that nothing answered on the address,
// with the provider's reading that the source is powered off.
func noAnswer(command string) *result.Result {
	return probed(command, probe.TimedOut, `{"port":22,"poweredOn":false}`)
}

// probed is a probe that ended for reason with the data.
func probed(command string, reason result.Reason, data string) *result.Result {
	res := &result.Result{Command: command, VM: vmID, Error: result.Fail(reason, "nothing answered on the source's address")}
	if data != "" {
		res.Data = []byte(data)
	}
	return res
}

// Only the probe tool's own no-answer with the provider's reading that the
// source is powered off is the verdict a source-is-off needs: a probe that
// could not try, resolve or route from its own network, could not read the
// provider, found the address on no card of the source, or was cut off, is
// tried again; so is a silent address of a source powered on or of unknown
// power.
func TestOnlyTheProbesOwnNoAnswerStartsTheTarget(t *testing.T) {
	cases := []*result.Result{failed("probe"), cutOff("probe"),
		probed("probe", probe.TimedOut, `{"port":22,"poweredOn":true}`),
		probed("probe", probe.Refused, `{"port":22}`),
		probed("probe", probe.NoRoute, ""),
	}
	for _, reason := range probe.Reasons() {
		if !probe.NoAnswer(reason) && reason != probe.Answered {
			cases = append(cases, probed("probe", reason, `{"poweredOn":false}`))
		}
	}
	for _, res := range cases {
		t.Run(string(res.Error.Reason)+string(res.Data), func(t *testing.T) {
			h, k := needsAPerson(t)
			h.ask(resolve(migrationv1alpha1.RollbackDecisionSourceIsOff, h.question(), "kubectl-edit", h.now))
			tries := 0
			for range 3 {
				k.pass()
				if j := h.job(migName, sourceProbeStep); j != nil && !k.ended[j.UID] {
					k.finish(sourceProbeStep, res)
					tries++
				}
				k.pass()
				if rb := h.machine(migName, vmID).Rollback; rb.NextAttemptAt != nil && rb.NextAttemptAt.After(h.now) {
					h.now = rb.NextAttemptAt.Time
				}
			}
			if k.rollbackPhase() != rbCheckingSourceOff || tries < 2 || k.silent {
				t.Fatalf("the rollback is %+v after %d probes; want CheckingSourceOff, the probe tried again", h.machine(migName, vmID).Rollback, tries)
			}
			stopped(t, h, k)
			k.fails[sourceProbeStep] = true
			k.until(migrationv1alpha1.MachinePhaseFailed)
			if ws := h.workspace(k.name); ws == nil || wsVar(ws, landing.VarPowerState) != landing.PowerRunning || !k.silent {
				t.Fatalf("the target runs %v after the probe's own no-answer %v; want it running", ws != nil, k.silent)
			}
		})
	}
}

func TestAPersonDecidesForAMachineThatNeedsOne(t *testing.T) {
	off, on := migrationv1alpha1.RollbackDecisionSourceIsOff, migrationv1alpha1.RollbackDecisionSourceIsOn
	t.Run("the source is off", func(t *testing.T) {
		h, k := needsAPerson(t)
		// The source's address does not answer.
		k.fails[sourceProbeStep] = true
		at, ask := h.now, h.question()
		h.ask(resolve(off, ask, "kubectl-edit", at))
		k.pass()
		// The person's word starts nothing by itself: one probe checks it.
		decided(t, h, rbCheckingSourceOff, off, at)
		if got := h.refusals(); len(got) > 0 || k.silent {
			t.Fatalf("refused %q, probed %v; want the decision taken and the probe still to come", got, k.silent)
		}
		stopped(t, h, k)
		// A second, other choice while the probe runs changes nothing.
		h.ask(resolve(on, ask, "kubectl-edit", h.now))
		k.pass()
		refused(t, h, on, "no question is open (the rollback phase is CheckingSourceOff); question "+strconv.FormatInt(ask, 10)+" changes nothing")
		k.until(migrationv1alpha1.MachinePhaseFailed)
		rb := h.machine(migName, vmID).Rollback
		if rb.Phase != rbRollbackFailed || rb.Decision == nil || rb.Decision.Choice != off || !rb.Decision.At.Time.Equal(at) ||
			rb.Refused == nil || rb.Refused.Choice != on || !k.silent {
			t.Fatalf("the rollback is %+v; want RollbackFailed after a probe with no answer, the first decision kept and the second refused", rb)
		}
		m := h.machine(migName, vmID)
		if m.Error == nil || !strings.Contains(m.Error.Message, "a person said the source is powered off and its address did not answer, the target runs again and nothing was destroyed") {
			t.Fatalf("the error is %+v; want the person's word, the probe and the target running", m.Error)
		}
		if ws := h.workspace(k.name); ws == nil || wsVar(ws, landing.VarPowerState) != landing.PowerRunning || len(k.p.Destroyed) > 0 {
			t.Fatalf("the target %s runs %v, destroyed %q", k.name, ws != nil, k.p.Destroyed)
		}
		h.wantMigration(migrationv1alpha1.MigrationPhaseFailed)
		if got := h.refusals(); len(got) > 0 {
			t.Fatalf("refused again %q", got)
		}
		k.settled()
	})
	t.Run("the source is on", func(t *testing.T) {
		h, k := needsAPerson(t)
		at, before := h.now, h.machine(migName, vmID).Fence
		if before == nil || before.State != migrationv1alpha1.FenceStateFenced {
			t.Fatalf("the fence is %+v while a person is asked; want Fenced, as the fence's own tries recorded", before)
		}
		h.ask(resolve(on, h.question(), "kubectl-edit", at))
		k.pass()
		// The person's word destroys nothing by itself: a probe checks it.
		if got := k.rollbackPhase(); got != rbProbing || k.answered {
			t.Fatalf("the rollback is %q; want Probing before the destroy is decided", got)
		}
		stopped(t, h, k)
		k.until(migrationv1alpha1.MachinePhaseRolledBack)
		if !k.answered {
			t.Fatal("the target was destroyed with no probe of the source's address")
		}
		decided(t, h, rbRolledBack, on, at)
		if m := h.machine(migName, vmID); m.Error != nil || !slices.Contains(k.p.Destroyed, k.name) || h.workspace(k.name) != nil {
			t.Fatalf("the error is %+v, destroyed %q; want the target destroyed", m.Error, k.p.Destroyed)
		}
		// The person's word and the probe release nothing: the fence state is
		// the one its own Jobs recorded, unchanged since the person was asked.
		if f := h.machine(migName, vmID).Fence; f == nil || f.State != before.State || !f.At.Equal(before.At) {
			t.Fatalf("the fence is %+v; want %+v, as it was when the person was asked", f, before)
		}
		h.wantMigration(migrationv1alpha1.MigrationPhaseRolledBack)
		k.settled()
	})
	t.Run("an entry outside the need is refused", func(t *testing.T) {
		h, k := rollingBack(t, unfenceStep, refenceStep)
		k.upTo(func() bool { return h.job(migName, refenceStep) != nil }, "the fence again")
		h.ask(resolve(on, 1, "kubectl-edit", h.now))
		k.pass()
		refused(t, h, on, "no question is open (the rollback phase is Undoing-RefencingSource); question 1 changes nothing")
		if got := k.rollbackPhase(); got != rbUndoingRefencingSource {
			t.Fatalf("the rollback is %q; want the fence again kept", got)
		}
		k.upTo(func() bool { return k.rollbackPhase() == rbNeedsAPerson }, "a person asked")
		k.pass()
		// The entry names no open question: it stays refused, with no new event.
		if rb := h.machine(migName, vmID).Rollback; rb.Refused == nil || rb.Refused.Ask != 1 || rb.Decision != nil {
			t.Fatalf("the rollback is %+v; want the entry still refused", rb)
		}
		if got := h.refusals(); len(got) > 0 {
			t.Fatalf("refused again %q", got)
		}
		stopped(t, h, k)
		ask := h.question()
		open := strconv.FormatInt(ask, 10)
		h.ask(resolve(on, ask+1, "kubectl-edit", h.now))
		k.pass()
		refused(t, h, on, "question "+strconv.FormatInt(ask+1, 10)+" was not asked; the open question is "+open)
		h.ask(resolve(on, ask-1, "kubectl-edit", h.now))
		k.pass()
		refused(t, h, on, "question "+strconv.FormatInt(ask-1, 10)+" is closed; the open question is "+open)
		h.ask(func(m *migrationv1alpha1.Migration) { m.Spec.Resolve, m.Generation = nil, m.Generation+1 })
		k.pass()
		if rb := h.machine(migName, vmID).Rollback; rb.Refused != nil || rb.Decision != nil || rb.Phase != rbNeedsAPerson {
			t.Fatalf("the rollback is %+v; want the refusal gone and a person still asked", rb)
		}
		at := h.now
		h.ask(resolve(on, ask, "kubectl-edit", at))
		k.until(migrationv1alpha1.MachinePhaseRolledBack)
		decided(t, h, rbRolledBack, on, at)
		if got := h.refusals(); len(got) > 0 {
			t.Fatalf("refused %q", got)
		}
	})
	t.Run("an unknown value is refused", func(t *testing.T) {
		h, k := needsAPerson(t)
		h.ask(resolve("maybe", h.question(), "kubectl-edit", h.now))
		k.pass()
		refused(t, h, "maybe", "spec.resolve takes source-is-off or source-is-on; maybe changes nothing")
		if rb := h.machine(migName, vmID).Rollback; rb.Phase != rbNeedsAPerson || rb.Decision != nil {
			t.Fatalf("the rollback is %+v; want a person still asked and nothing decided", rb)
		}
		stopped(t, h, k)
	})
	t.Run("the source is off but its address answers", func(t *testing.T) {
		h, k := needsAPerson(t)
		at, ask := h.now, h.question()
		h.ask(resolve(off, ask, "kubectl-edit", at))
		k.pass()
		decided(t, h, rbCheckingSourceOff, off, at)
		k.upTo(func() bool { return k.rollbackPhase() == rbNeedsAPerson }, "a person asked again")
		why := "the entry source-is-off by kubectl-edit was not followed: the probe of the source's address answered: the source may run"
		refused(t, h, off, why)
		rb := h.machine(migName, vmID).Rollback
		if rb.Decision != nil || rb.Refused.Ask != ask || rb.Refused.Reason != why || rb.Ask == nil || rb.Ask.ID <= ask || !k.answered {
			t.Fatalf("the rollback is %+v with the question %+v; want the entry refused and a new question", rb, rb.Ask)
		}
		stopped(t, h, k)
		// The refused entry stays refused; the answer to the new question is taken.
		k.pass()
		if got := h.refusals(); len(got) > 0 || k.rollbackPhase() != rbNeedsAPerson {
			t.Fatalf("refused %q, the rollback is %q; want the entry still refused and a person asked", got, k.rollbackPhase())
		}
		at = h.now
		h.ask(resolve(on, rb.Ask.ID, "kubectl-edit", at))
		k.until(migrationv1alpha1.MachinePhaseRolledBack)
		decided(t, h, rbRolledBack, on, at)
		k.settled()
	})
}

// The architect's decision of 19 December, the reviewer's case: an entry
// written before the machine needed a person, even with the id its question
// gets later, is refused; another machine's entry or another edit of the spec
// never makes it taken, and the target stays stopped while the source may run.
func TestAnEntryWrittenBeforeTheQuestionIsNeverTaken(t *testing.T) {
	off := migrationv1alpha1.RollbackDecisionSourceIsOff
	for _, v := range []struct {
		name string
		edit func(*migrationv1alpha1.Migration)
	}{
		{"an entry for another machine", resolveFor("vm-2", off, 4, "kubectl-edit", t0)},
		{"another field of the spec", func(m *migrationv1alpha1.Migration) {
			m.Spec.Cutover = &metav1.Time{Time: t0.Add(time.Hour)}
			m.Generation++
		}},
	} {
		t.Run(v.name, func(t *testing.T) {
			h, k := rollingBack(t, unfenceStep, refenceStep)
			k.pass()
			if got := k.rollbackPhase(); got != rbStoppingTarget {
				t.Fatalf("the rollback is %q; want StoppingTarget", got)
			}
			// Written while the target is stopped, with the id the question gets.
			h.ask(resolve(off, 4, "kubectl-edit", h.now))
			k.pass()
			refused(t, h, off, "no question is open (the rollback phase is StoppingTarget); question 4 changes nothing")
			// The unfence and the fence again fail: the source may run.
			k.upTo(func() bool { return k.rollbackPhase() == rbNeedsAPerson }, "a person asked")
			if got := h.question(); got != 4 {
				t.Fatalf("the question is %d; want 4, the id the entry names", got)
			}
			h.ask(v.edit)
			for range 3 {
				k.pass()
			}
			rb := h.machine(migName, vmID).Rollback
			if rb.Phase != rbNeedsAPerson || rb.Decision != nil || rb.Refused == nil || rb.Refused.Ask != 4 {
				t.Fatalf("the rollback is %+v; want the early entry still refused and a person asked", rb)
			}
			if got := h.refusals(); len(got) > 0 {
				t.Fatalf("refused again %q", got)
			}
			stopped(t, h, k)
		})
	}
}

// A phase is left only once no pod of its Job can act; its Job carries the generations.
func TestAPhaseIsLeftOnlyOnceNoPodOfItsJobExists(t *testing.T) {
	h, k := rollingBack(t)
	k.upTo(func() bool { return h.job(migName, unfenceStep) != nil }, "the unfence")
	j, rb := h.job(migName, unfenceStep), h.machine(migName, vmID).Rollback
	args := workerArgs(t, j)
	for _, f := range []struct {
		flag string
		want int64
	}{{"--phase-generation", int64(rb.Generation)}, {"--rollback-generation", rb.MigrationGeneration}} {
		if i := slices.Index(args, f.flag); i < 0 || i+1 >= len(args) || args[i+1] != strconv.FormatInt(f.want, 10) {
			t.Fatalf("the arguments %q do not carry %s %d", args, f.flag, f.want)
		}
	}
	late := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Namespace: testNS, Name: j.Name + "-late", Labels: map[string]string{jobNameLabel: j.Name}},
		Status:     corev1.PodStatus{Phase: corev1.PodRunning},
	}
	h.create(late)
	k.finish(unfenceStep, ok("unfence"))
	for range 5 {
		k.pass()
	}
	if got := k.rollbackPhase(); got != rbUnfencingSource || h.job(migName, unfenceStep) != nil || h.job(migName, sourceProbeStep) != nil {
		t.Fatalf("the rollback is %q with the Jobs %q while a pod of the unfence runs; want the unfence kept and its Job deleted", got, h.jobNames())
	}
	// Foreground: the API server deletes the Job only after its pods.
	if got := h.jobDeletes[j.Name]; len(got) == 0 || slices.ContainsFunc(got, func(p metav1.DeletionPropagation) bool { return p != metav1.DeletePropagationForeground }) {
		t.Fatalf("the Job %s was deleted with the policies %q; want Foreground", j.Name, got)
	}
	h.del(late)
	k.pass()
	if got := k.rollbackPhase(); got != rbProbing {
		t.Fatalf("the rollback is %q once the pod is gone; want Probing", got)
	}
	k.until(migrationv1alpha1.MachinePhaseRolledBack)
	rolledBackEnd(t, h, k)
}
