package migration

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	migrationv1alpha1 "github.com/openova-io/openova/products/vm-migration/api/v1alpha1"
	"github.com/openova-io/openova/products/vm-migration/internal/jobs"
	"github.com/openova-io/openova/products/vm-migration/internal/landing"
	"github.com/openova-io/openova/products/vm-migration/internal/landing/landingtest"
	"github.com/openova-io/openova/products/vm-migration/internal/result"
)

// cutoverFacts gives the machine the guest facts a conversion and a server
// need.
func cutoverFacts(w *world) {
	for i := range w.plan.Status.VMs {
		f := &w.plan.Status.VMs[i]
		f.GuestFamily = migrationv1alpha1.GuestFamilyLinux
		f.Firmware = migrationv1alpha1.FirmwareBIOS
		for n := range f.NICs {
			f.NICs[n].Gateway = "10.0.0.1"
		}
	}
}

// bind binds both claims of the machine to volumes of the cloud.
func (h *harness) bind(mig string) {
	h.t.Helper()
	for _, key := range []int32{rootKey, dataKey} {
		pv := &corev1.PersistentVolume{
			ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("pv-%d", key)},
			Spec: corev1.PersistentVolumeSpec{PersistentVolumeSource: corev1.PersistentVolumeSource{
				CSI: &corev1.CSIPersistentVolumeSource{Driver: "disk.csi", VolumeHandle: fmt.Sprintf("vol-%d", key)},
			}},
		}
		h.create(pv)
		pvc := h.claim(mig, key)
		pvc.Spec.VolumeName = pv.Name
		h.update(pvc)
		pvc.Status.Phase = corev1.ClaimBound
		h.status(pvc)
	}
}

func (h *harness) want(mig string, phase migrationv1alpha1.MachinePhase) migrationv1alpha1.MachineStatus {
	h.t.Helper()
	m := h.machine(mig, vmID)
	if m.Phase != phase {
		h.t.Fatalf("the machine is %s with %+v and the Jobs are %q; want %s", m.Phase, m.Error, h.jobNames(), phase)
	}
	return m
}

func ok(command string) *result.Result {
	return &result.Result{Command: command, VM: vmID, OK: true}
}

func failed(command string) *result.Result {
	return &result.Result{Command: command, VM: vmID, Error: result.Fail("SourceUnreachable", "the host did not answer")}
}

// cutOff is the result of a command that could not reach the provider: no
// verdict on the source.
func cutOff(command string) *result.Result {
	return &result.Result{Command: command, VM: vmID, Error: result.Fail(result.Timeout, "the provider did not answer in time")}
}

func hookStepOf(name string) string { return "pre-" + jobs.Hash(name) }

// startCutover brings the machine of a plan whose cutover has passed to
// Fencing.
func startCutover(t *testing.T, mutate func(*world)) *harness {
	t.Helper()
	h := newHarness(t)
	w := newWorld()
	cutoverFacts(w)
	if mutate != nil {
		mutate(w)
	}
	h.install(w)
	h.migration(migName, func(m *migrationv1alpha1.Migration) {
		c := metav1.NewTime(t0)
		m.Spec.Cutover = &c
	})
	h.copying(migName)
	h.bind(migName)
	h.now = h.now.Add(time.Minute)
	h.finish(migName, "c0", copied(0, "cid-root-0", "cid-data-0"), true)
	h.reconcile(migName)
	h.want(migName, migrationv1alpha1.MachinePhaseFencing)
	return h
}

// fenced runs the fence to a good end.
func (h *harness) fenced() {
	h.t.Helper()
	h.reconcile(migName)
	if h.job(migName, "fence") == nil {
		h.t.Fatalf("no fence Job among %q", h.jobNames())
	}
	h.finish(migName, "fence", ok("fence"), true)
	h.reconcile(migName)
	m := h.want(migName, migrationv1alpha1.MachinePhaseFinalSync)
	if m.Fence == nil || m.Fence.State != migrationv1alpha1.FenceStateFenced || m.Downtime == nil || m.Downtime.StartedAt == nil {
		h.t.Fatalf("the fence is %+v and the downtime %+v; want Fenced with the downtime started", m.Fence, m.Downtime)
	}
}

// converted runs the final cycle and the conversion and detaches the disks.
func (h *harness) converted() {
	h.t.Helper()
	h.reconcile(migName)
	if h.job(migName, "c1") == nil {
		h.t.Fatalf("no final cycle among %q", h.jobNames())
	}
	h.finish(migName, "c1", copied(1, "cid-root-1", "cid-data-1"), true)
	h.reconcile(migName)
	h.want(migName, migrationv1alpha1.MachinePhaseConverting)
	h.reconcile(migName)
	j := h.job(migName, "convert")
	if j == nil {
		h.t.Fatalf("no convert Job among %q", h.jobNames())
	}
	m := h.machine(migName, vmID)
	args := strings.Join(workerArgs(h.t, j), " ")
	for _, want := range []string{"convert --disk ", "--guest-family linux --firmware bios", "--nic 00:50:56:00:00:01=" + m.Port.MAC + ",ip=10.0.0.5,prefix=24,gw=10.0.0.1"} {
		if !strings.Contains(args, want) {
			h.t.Fatalf("the convert Job runs %q; want %q in it", args, want)
		}
	}
	h.finish(migName, "convert", ok("convert"), true)
	h.reconcile(migName)
	h.reconcile(migName)
	m = h.want(migName, migrationv1alpha1.MachinePhaseLanding)
	if h.claim(migName, rootKey) != nil || h.claim(migName, dataKey) != nil || h.job(migName, "c0") != nil || h.job(migName, "convert") != nil {
		h.t.Fatalf("the Jobs %q or the claims are still there after the detach", h.jobNames())
	}
	for _, d := range m.Disks {
		if d.Claim != "" || d.VolumeID == "" {
			h.t.Fatalf("the disk %+v keeps its claim or has no volume", d)
		}
	}
}

func TestTheCutoverRunsInOrder(t *testing.T) {
	h := startCutover(t, nil)
	h.fenced()
	if l := h.ledger(migName); l.FinalFrom == nil {
		t.Fatalf("the ledger %+v records no start of the final cycle", l)
	}
	h.converted()
	h.reconcile(migName)
	h.apply(migName, "")
	h.reconcile(migName)
	m := h.want(migName, migrationv1alpha1.MachinePhaseValidating)
	if m.ServerID != "server-"+h.wsName(migName) {
		t.Fatalf("the server is %q; want server-%s", m.ServerID, h.wsName(migName))
	}
	h.reconcile(migName)
	j := h.job(migName, "probe")
	if j == nil {
		t.Fatalf("no probe Job among %q", h.jobNames())
	}
	if args := strings.Join(workerArgs(t, j), " "); args != "probe --address "+m.Port.IP+" --port 22" {
		t.Fatalf("the probe runs %q", args)
	}
	h.now = h.now.Add(5 * time.Minute)
	h.finish(migName, "probe", ok("probe"), true)
	h.reconcile(migName)
	m = h.want(migName, migrationv1alpha1.MachinePhaseLanded)
	if m.Downtime == nil || m.Downtime.EndedAt == nil || m.Downtime.Seconds != 300 {
		t.Fatalf("the downtime is %+v; want 300 seconds", m.Downtime)
	}
	if got := h.get(migName).Status.Phase; got != migrationv1alpha1.MigrationPhaseLanded {
		t.Fatalf("the Migration is %s; want Landed", got)
	}
}

func TestAGroupIsCutOverTogether(t *testing.T) {
	h := newHarness(t)
	w := newWorld()
	twoMachines(w)
	for i := range w.plan.Spec.VMs {
		w.plan.Spec.VMs[i].Group = "g"
	}
	h.install(w)
	h.migration(migName, func(m *migrationv1alpha1.Migration) {
		c := metav1.NewTime(t0)
		m.Spec.Cutover = &c
	})
	h.copying(migName)
	h.now = h.now.Add(time.Minute)
	h.finish(migName, "c0", copied(0, "cid-root-0", "cid-data-0"), true)
	h.reconcile(migName)
	h.want(migName, migrationv1alpha1.MachinePhaseAwaitingCutover)
	if other := h.machine(migName, "vm-2"); other.Phase == migrationv1alpha1.MachinePhaseAwaitingCutover {
		t.Fatalf("the second machine is %s; the test needs it still copying", other.Phase)
	}
}

func TestAnAbortingHookStopsTheGroupBeforeTheFence(t *testing.T) {
	h := startCutover(t, func(w *world) {
		w.plan.Spec.Hooks = []migrationv1alpha1.PlanHook{{Name: "quiesce", Phase: migrationv1alpha1.HookPhasePreCutover, Image: "hook:1"}}
	})
	h.reconcile(migName)
	if h.job(migName, hookStepOf("quiesce")) == nil || h.job(migName, "fence") != nil {
		t.Fatalf("the Jobs are %q; want the hook and no fence", h.jobNames())
	}
	h.finish(migName, hookStepOf("quiesce"), failed("hook"), false)
	h.reconcile(migName)
	m := h.want(migName, migrationv1alpha1.MachinePhaseFailed)
	if m.Error == nil || !strings.Contains(m.Error.Message, "stops before the fence and the source keeps running") || h.job(migName, "fence") != nil {
		t.Fatalf("the error is %+v and the Jobs %q; want the group stopped before the fence", m.Error, h.jobNames())
	}
}

func TestAContinuingHookIsRecorded(t *testing.T) {
	h := startCutover(t, func(w *world) {
		w.plan.Spec.Hooks = []migrationv1alpha1.PlanHook{{Name: "notify", Phase: migrationv1alpha1.HookPhasePreCutover, Image: "hook:1", OnFailure: migrationv1alpha1.HookFailureContinue}}
	})
	h.reconcile(migName)
	h.finish(migName, hookStepOf("notify"), failed("hook"), false)
	h.reconcile(migName)
	h.want(migName, migrationv1alpha1.MachinePhaseFencing)
	if h.job(migName, "fence") == nil {
		t.Fatalf("the Jobs are %q; want the fence after a hook that continues", h.jobNames())
	}
}

func TestAFailedFenceLeavesTheSourceRunning(t *testing.T) {
	h := startCutover(t, nil)
	h.reconcile(migName)
	h.finish(migName, "fence", failed("fence"), false)
	h.reconcile(migName)
	m := h.want(migName, migrationv1alpha1.MachinePhaseFailed)
	if m.Fence == nil || m.Fence.State != migrationv1alpha1.FenceStateNone || m.Error == nil || !strings.Contains(m.Error.Message, "the fence failed and the source keeps running") {
		t.Fatalf("the fence is %+v and the error %+v", m.Fence, m.Error)
	}
}

func TestALandingThatIsNeverReadyFails(t *testing.T) {
	h := startCutover(t, nil)
	h.fenced()
	h.converted()
	h.reconcile(migName)
	h.apply(migName, "the quota of servers is spent")
	h.reconcile(migName)
	h.want(migName, migrationv1alpha1.MachinePhaseLanding)
	h.now = h.now.Add(h.cfg.applyTimeout() + time.Second)
	h.reconcile(migName)
	m := h.want(migName, migrationv1alpha1.MachinePhaseFailed)
	if m.Error == nil || m.Error.Reason != migrationv1alpha1.ReasonLandingFailed || !strings.Contains(m.Error.Message, "the quota of servers is spent") {
		t.Fatalf("the error is %+v", m.Error)
	}
}

func TestAServerOnAnotherAddressFails(t *testing.T) {
	h := startCutover(t, nil)
	h.fenced()
	h.converted()
	h.reconcile(migName)
	p := &landingtest.Provider{Client: h.c, ExtraOutputs: map[string]interface{}{"private_address": "10.9.9.9"}}
	if err := p.Reconcile(h.ctx, types.NamespacedName{Namespace: testNS, Name: h.wsName(migName)}); err != nil {
		t.Fatal(err)
	}
	h.reconcile(migName)
	m := h.want(migName, migrationv1alpha1.MachinePhaseFailed)
	if m.Error == nil || m.Error.Reason != migrationv1alpha1.ReasonAddressNotPreserved {
		t.Fatalf("the error is %+v; want AddressNotPreserved", m.Error)
	}
}

func TestAFailedProbeFailsTheMachine(t *testing.T) {
	h := startCutover(t, nil)
	h.fenced()
	h.converted()
	h.reconcile(migName)
	h.apply(migName, "")
	h.reconcile(migName)
	h.reconcile(migName)
	h.finish(migName, "probe", failed("probe"), false)
	h.reconcile(migName)
	m := h.want(migName, migrationv1alpha1.MachinePhaseFailed)
	if m.Error == nil || !strings.Contains(m.Error.Message, "the source stays fenced") {
		t.Fatalf("the error is %+v", m.Error)
	}
}

func TestAMigrationWithAGroupCutOverAndAMachineCopyingIsCuttingOver(t *testing.T) {
	cut := []migrationv1alpha1.MachinePhase{
		migrationv1alpha1.MachinePhaseFencing, migrationv1alpha1.MachinePhaseFinalSync, migrationv1alpha1.MachinePhaseConverting,
		migrationv1alpha1.MachinePhaseLanding, migrationv1alpha1.MachinePhaseValidating,
	}
	copying := []migrationv1alpha1.MachinePhase{
		migrationv1alpha1.MachinePhasePending, migrationv1alpha1.MachinePhaseInitialCopy, migrationv1alpha1.MachinePhaseSyncing,
	}
	for _, c := range cut {
		for _, o := range copying {
			p := &pass{now: metav1.NewTime(t0), ready: true, plan: &migrationv1alpha1.MigrationPlan{}, mig: &migrationv1alpha1.Migration{
				ObjectMeta: objMeta(migName),
				Status: migrationv1alpha1.MigrationStatus{VMs: []migrationv1alpha1.MachineStatus{
					{ID: "vm-1", Phase: c}, {ID: "vm-2", Phase: o},
				}},
			}}
			p.conclude()
			if p.mig.Status.Phase != migrationv1alpha1.MigrationPhaseCuttingOver {
				t.Errorf("one machine %s and one %s: the Migration is %s; want CuttingOver", c, o, p.mig.Status.Phase)
			}
			wantCondition(t, meta.FindStatusCondition(p.mig.Status.Conditions, ready), metav1.ConditionFalse, ReasonCuttingOver, "the machines are being cut over")
		}
	}
}

func TestAConversionRecordedAsDoneIsNotStartedAgain(t *testing.T) {
	h := startCutover(t, nil)
	h.fenced()
	h.reconcile(migName)
	h.finish(migName, "c1", copied(1, "cid-root-1", "cid-data-1"), true)
	h.reconcile(migName)
	h.reconcile(migName)
	h.finish(migName, "convert", ok("convert"), true)
	h.reconcile(migName)
	for _, d := range h.machine(migName, vmID).Disks {
		if d.Claim != "" {
			t.Fatalf("the disk %+v keeps its claim; the status does not say the conversion is done", d)
		}
	}
	// The Job is gone an hour after its end; the status says it is done.
	h.del(h.job(migName, "convert"))
	h.reconcile(migName)
	h.want(migName, migrationv1alpha1.MachinePhaseLanding)
	if h.job(migName, "convert") != nil {
		t.Fatalf("the Jobs are %q; the conversion is started again", h.jobNames())
	}
}

func TestAConvertJobGoneBeforeItsEndWasReadFailsTheMachine(t *testing.T) {
	h := startCutover(t, nil)
	h.fenced()
	h.reconcile(migName)
	h.finish(migName, "c1", copied(1, "cid-root-1", "cid-data-1"), true)
	h.reconcile(migName)
	h.want(migName, migrationv1alpha1.MachinePhaseConverting)
	h.reconcile(migName)
	j := h.job(migName, "convert")
	if j == nil {
		t.Fatalf("no convert Job among %q", h.jobNames())
	}
	if got := h.ledger(migName).Convert; got != j.Name {
		t.Fatalf("the ledger records the convert Job %q; want %q", got, j.Name)
	}
	// A pass whose ledger write was lost: the Job is recorded when it is seen.
	l := h.ledger(migName)
	l.Convert = ""
	raw, err := json.Marshal(l)
	if err != nil {
		t.Fatal(err)
	}
	pvc := h.claim(migName, rootKey)
	pvc.Annotations[ledgerAnnotation] = string(raw)
	h.update(pvc)
	h.reconcile(migName)
	if got := h.ledger(migName).Convert; got != j.Name {
		t.Fatalf("the ledger records the convert Job %q once it is seen; want %q", got, j.Name)
	}
	h.del(j)
	h.reconcile(migName)
	m := h.want(migName, migrationv1alpha1.MachinePhaseFailed)
	if m.Error == nil || !strings.Contains(m.Error.Message, "is gone before its end was read") || h.job(migName, "convert") != nil {
		t.Fatalf("the error is %+v and the Jobs %q; want the machine failed and no second conversion", m.Error, h.jobNames())
	}
}

func TestAHookRecordedAsDoneIsNotRunAgain(t *testing.T) {
	h := startCutover(t, func(w *world) {
		w.plan.Spec.Hooks = []migrationv1alpha1.PlanHook{{Name: "quiesce", Phase: migrationv1alpha1.HookPhasePreCutover, Image: "hook:1"}}
	})
	h.reconcile(migName)
	h.finish(migName, hookStepOf("quiesce"), ok("hook"), true)
	h.reconcile(migName)
	h.del(h.job(migName, hookStepOf("quiesce")))
	h.reconcile(migName)
	h.want(migName, migrationv1alpha1.MachinePhaseFencing)
	if h.job(migName, hookStepOf("quiesce")) != nil || h.job(migName, "fence") == nil {
		t.Fatalf("the Jobs are %q; want the fence and no second hook", h.jobNames())
	}
}

func TestAHookGoneFromItsJobIsReadFromTheStatus(t *testing.T) {
	hook := migrationv1alpha1.PlanHook{Name: "quiesce", Phase: migrationv1alpha1.HookPhasePreCutover, Image: "hook:1", Scope: migrationv1alpha1.HookScopePerMigration}
	started := metav1.NewTime(t0)
	passed := migrationv1alpha1.HookRun{Name: hook.Name, Phase: hook.Phase, StartedAt: &started, Result: migrationv1alpha1.HookResultPassed}
	running := migrationv1alpha1.HookRun{Name: hook.Name, Phase: hook.Phase, StartedAt: &started}
	for _, c := range []struct {
		name   string
		others [][]migrationv1alpha1.HookRun
		own    []migrationv1alpha1.HookRun
		want   migrationv1alpha1.HookResult
	}{
		{"one machine started it and another recorded its end", [][]migrationv1alpha1.HookRun{{running}, {passed}}, nil, migrationv1alpha1.HookResultPassed},
		{"another machine started it", [][]migrationv1alpha1.HookRun{{running}}, nil, migrationv1alpha1.HookResultFailed},
		{"this machine started it", nil, []migrationv1alpha1.HookRun{running}, migrationv1alpha1.HookResultFailed},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := newHarness(t)
			var vms []migrationv1alpha1.MachineStatus
			for i, hooks := range c.others {
				vms = append(vms, migrationv1alpha1.MachineStatus{ID: fmt.Sprintf("vm-%d", i+2), Hooks: hooks})
			}
			vms = append(vms, migrationv1alpha1.MachineStatus{ID: vmID, Hooks: c.own})
			p := &pass{r: h.reconciler(), now: metav1.NewTime(t0.Add(2 * time.Hour)), mig: &migrationv1alpha1.Migration{
				ObjectMeta: objMeta(migName),
				Status:     migrationv1alpha1.MigrationStatus{VMs: vms},
			}}
			run, err := p.runHook(h.ctx, &p.mig.Status.VMs[len(vms)-1], hook)
			if err != nil {
				t.Fatal(err)
			}
			if run.Result != c.want || len(h.jobNames()) != 0 {
				t.Fatalf("the hook is %+v and the Jobs %q; want %s and no Job", run, h.jobNames(), c.want)
			}
		})
	}
}

func TestAFenceWithoutAResultStopsTheMachine(t *testing.T) {
	h := startCutover(t, nil)
	h.reconcile(migName)
	h.finish(migName, "fence", nil, true)
	h.reconcile(migName)
	m := h.want(migName, migrationv1alpha1.MachinePhaseFailed)
	if m.Fence != nil || m.Error == nil || !strings.Contains(m.Error.Message, "left no readable result") || h.job(migName, "c1") != nil {
		t.Fatalf("the fence is %+v, the error %+v and the Jobs %q; want no fence state and the cutover stopped", m.Fence, m.Error, h.jobNames())
	}
}

// localCutover brings the machine of a plan on the local pack, whose cutover
// has passed, to Landing: its port reported no address, its volumes are
// host-path ones, and converted holds the conversion to the asked address
// and a volume id on every disk.
func localCutover(t *testing.T) (*harness, *landingtest.Provider) {
	t.Helper()
	h := newHarness(t)
	p := h.localPack()
	w := newWorld()
	cutoverFacts(w)
	h.install(w)
	h.migration(migName, func(m *migrationv1alpha1.Migration) {
		c := metav1.NewTime(t0)
		m.Spec.Cutover = &c
	})
	h.reconcile(migName)
	h.applyWith(p, migName)
	h.reconcile(migName)
	h.want(migName, migrationv1alpha1.MachinePhaseInitialCopy)
	h.bindHostPath(migName)
	h.now = h.now.Add(time.Minute)
	h.finish(migName, "c0", copied(0, "cid-root-0", "cid-data-0"), true)
	h.reconcile(migName)
	h.want(migName, migrationv1alpha1.MachinePhaseFencing)
	h.fenced()
	h.converted()
	if ws := h.workspace(h.wsName(migName)); landing.Stage(ws) != landing.StagePort {
		t.Fatalf("the Workspace is at stage %q before the server stage", landing.Stage(ws))
	}
	return h, p
}

// TestALocalPackLandsTheMachine: on the local pack the server boots from the
// host-path volume by its name, reads the variable files as their writers
// left them at that time, and the machine is probed on the address the
// pack's network gave the server.
func TestALocalPackLandsTheMachine(t *testing.T) {
	h, p := localCutover(t)
	facts := h.configMap(InfraNamespace, "infrastructure-facts")
	facts.Data = map[string]string{"facts.auto.tfvars.json": `{"from":"a later write"}`}
	h.update(facts)
	h.reconcile(migName)
	ws := h.workspace(h.wsName(migName))
	if landing.Stage(ws) != landing.StageServer || wsVar(ws, landing.VarBootVolumeID) != fmt.Sprintf("pvc-local-%d", rootKey) {
		t.Fatalf("the Workspace is at stage %q booting %q; want stage server booting pvc-local-%d", landing.Stage(ws), wsVar(ws, landing.VarBootVolumeID), rootKey)
	}
	if copied := h.configMap(testNS, "infrastructure-facts"); copied == nil || !reflect.DeepEqual(copied.Data, facts.Data) {
		t.Fatalf("the server reads the copy %+v; want the data %v of the source as it is now", copied, facts.Data)
	}
	h.applyWith(p, migName)
	h.reconcile(migName)
	m := h.want(migName, migrationv1alpha1.MachinePhaseValidating)
	if m.Port == nil || m.Port.IP != engineAddress {
		t.Fatalf("the landed port is %+v; want the server's own address %s", m.Port, engineAddress)
	}
	h.reconcile(migName)
	j := h.job(migName, "probe")
	if j == nil {
		t.Fatalf("no probe Job among %q", h.jobNames())
	}
	if args := strings.Join(workerArgs(t, j), " "); args != "probe --address "+engineAddress+" --port 22" {
		t.Fatalf("the probe runs %q", args)
	}
}

// TestAServerWithoutAnAddressFailsAfterTheApplyTimeout: on a pack that gives
// addresses, a server that reports none is waited for, then fails the
// landing.
func TestAServerWithoutAnAddressFailsAfterTheApplyTimeout(t *testing.T) {
	h, _ := localCutover(t)
	h.reconcile(migName)
	h.applyWith(&landingtest.Provider{Client: h.c, ExtraOutputs: map[string]interface{}{"private_address": ""}}, migName)
	h.reconcile(migName)
	h.want(migName, migrationv1alpha1.MachinePhaseLanding)
	h.now = h.now.Add(h.cfg.applyTimeout() + time.Second)
	h.reconcile(migName)
	m := h.want(migName, migrationv1alpha1.MachinePhaseFailed)
	if m.Error == nil || m.Error.Reason != migrationv1alpha1.ReasonLandingFailed || !strings.Contains(m.Error.Message, "the server reports no address") {
		t.Fatalf("the error is %+v; want LandingFailed for a server with no address", m.Error)
	}
}

// TestAVariableFileGoneBeforeTheServerFailsTheLanding: the server stage is
// not sent when a variable file cannot be copied; the machine fails and
// says which.
func TestAVariableFileGoneBeforeTheServerFailsTheLanding(t *testing.T) {
	h, _ := localCutover(t)
	h.del(h.configMap(InfraNamespace, "machine-access"))
	h.reconcile(migName)
	m := h.want(migName, migrationv1alpha1.MachinePhaseFailed)
	if m.Error == nil || m.Error.Reason != migrationv1alpha1.ReasonLandingFailed ||
		!strings.Contains(m.Error.Message, "the ConfigMap "+InfraNamespace+"/machine-access that the landing variable files read does not exist") {
		t.Fatalf("the error is %+v; want LandingFailed naming the missing file", m.Error)
	}
	if ws := h.workspace(h.wsName(migName)); landing.Stage(ws) != landing.StagePort {
		t.Fatalf("the Workspace moved to stage %q without its variable files", landing.Stage(ws))
	}
}
