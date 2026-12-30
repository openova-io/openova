package wave

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	migrationv1alpha1 "github.com/openova-io/openova/products/vm-migration/api/v1alpha1"
)

const (
	ns       = "vm-migration"
	waveName = "w1"
)

var (
	t0    = time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	opens = t0.Add(time.Hour)
	shuts = t0.Add(3 * time.Hour)
)

// env is a fake cluster and a reconciler with a clock the test moves.
type env struct {
	t   *testing.T
	c   client.Client
	r   *Reconciler
	now time.Time
	// fail is the list type whose List fails.
	fail string
}

func newEnv(t *testing.T, objs ...client.Object) *env {
	t.Helper()
	s := runtime.NewScheme()
	if err := migrationv1alpha1.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	e := &env{t: t, now: t0}
	e.c = fake.NewClientBuilder().WithScheme(s).WithObjects(objs...).
		WithStatusSubresource(&migrationv1alpha1.MigrationWave{}, &migrationv1alpha1.Migration{},
			&migrationv1alpha1.MigrationPlan{}, &migrationv1alpha1.NetworkMap{}).
		WithInterceptorFuncs(interceptor.Funcs{
			List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
				if fmt.Sprintf("%T", list) == e.fail {
					return errors.New("the apiserver is gone")
				}
				return c.List(ctx, list, opts...)
			},
		}).Build()
	e.r = &Reconciler{Client: e.c, Config: Config{Namespace: ns}, Now: func() time.Time { return e.now }}
	return e
}

func (e *env) reconcile() (ctrl.Result, *migrationv1alpha1.MigrationWave) {
	e.t.Helper()
	res, err := e.r.Reconcile(e.t.Context(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: ns, Name: waveName}})
	if err != nil {
		e.t.Fatalf("reconcile: %v", err)
	}
	return res, e.wave()
}

func (e *env) wave() *migrationv1alpha1.MigrationWave {
	e.t.Helper()
	w := &migrationv1alpha1.MigrationWave{}
	if err := e.c.Get(e.t.Context(), types.NamespacedName{Namespace: ns, Name: waveName}, w); err != nil {
		e.t.Fatalf("get the wave: %v", err)
	}
	return w
}

func newWave(mutate func(*migrationv1alpha1.MigrationWave)) *migrationv1alpha1.MigrationWave {
	w := &migrationv1alpha1.MigrationWave{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: waveName, Generation: 2},
		Spec: migrationv1alpha1.MigrationWaveSpec{
			Window:      migrationv1alpha1.WaveWindow{NotBefore: metav1.NewTime(opens), NotAfter: metav1.NewTime(shuts)},
			MaxInFlight: 5,
		},
	}
	if mutate != nil {
		mutate(w)
	}
	return w
}

// member is a running Migration of the wave with one machine per phase.
func member(name, wave string, phases ...migrationv1alpha1.MachinePhase) *migrationv1alpha1.Migration {
	m := &migrationv1alpha1.Migration{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name},
		Spec:       migrationv1alpha1.MigrationSpec{Plan: "plan", Wave: wave},
		Status:     migrationv1alpha1.MigrationStatus{Phase: migrationv1alpha1.MigrationPhaseRunning},
	}
	for i, p := range phases {
		m.Status.VMs = append(m.Status.VMs, migrationv1alpha1.MachineStatus{ID: fmt.Sprintf("%s-vm-%d", name, i), Phase: p})
	}
	return m
}

func condition(t *testing.T, w *migrationv1alpha1.MigrationWave, kind string) *metav1.Condition {
	t.Helper()
	c := meta.FindStatusCondition(w.Status.Conditions, kind)
	if c == nil {
		t.Fatalf("condition %s is missing: %+v", kind, w.Status.Conditions)
	}
	return c
}

func TestTheWaveCountsTheMachinesOfItsMigrationsByStage(t *testing.T) {
	gone := member("gone", waveName, migrationv1alpha1.MachinePhaseFencing)
	gone.DeletionTimestamp = &metav1.Time{Time: t0}
	gone.Finalizers = []string{"migration.openova.io/test"}
	e := newEnv(t, newWave(nil),
		member("a", waveName, migrationv1alpha1.MachinePhasePending, migrationv1alpha1.MachinePhaseSyncing,
			migrationv1alpha1.MachinePhaseAwaitingCutover, migrationv1alpha1.MachinePhaseFencing, migrationv1alpha1.MachinePhaseValidating),
		member("b", waveName, migrationv1alpha1.MachinePhaseLanded, migrationv1alpha1.MachinePhaseAccepted,
			migrationv1alpha1.MachinePhaseFailed, migrationv1alpha1.MachinePhaseRolledBack,
			migrationv1alpha1.MachinePhaseCanceled, migrationv1alpha1.MachinePhaseRollingBack),
		member("other", "w2", migrationv1alpha1.MachinePhaseFencing),
		member("alone", "", migrationv1alpha1.MachinePhaseFencing),
		gone,
	)
	_, w := e.reconcile()
	want := migrationv1alpha1.WaveCounts{Total: 11, Awaiting: 3, CuttingOver: 2, Landed: 1, Accepted: 1, Failed: 1, RolledBack: 1}
	if w.Status.Counts != want {
		t.Fatalf("counts = %+v, want %+v", w.Status.Counts, want)
	}
	if w.Status.ObservedGeneration != 2 {
		t.Fatalf("observedGeneration = %d, want 2", w.Status.ObservedGeneration)
	}
}

func TestReadyIsFalseWhileTheOrderNamesNoMigrationOfTheWave(t *testing.T) {
	for _, tc := range []struct {
		name    string
		order   []migrationv1alpha1.WaveMember
		status  metav1.ConditionStatus
		reason  string
		message string
	}{
		{"every entry is a member", []migrationv1alpha1.WaveMember{"b", "a"}, metav1.ConditionTrue,
			migrationv1alpha1.ReasonWaveReady, "the wave has 2 Migrations"},
		{"no order", nil, metav1.ConditionTrue, migrationv1alpha1.ReasonWaveReady, "the wave has 2 Migrations"},
		{"an entry names nothing and one another wave", []migrationv1alpha1.WaveMember{"a", "x", "other"}, metav1.ConditionFalse,
			migrationv1alpha1.ReasonOrderUnknown, "the order names x, other, which name no Migration of the wave"},
		{"one entry names nothing", []migrationv1alpha1.WaveMember{"b", "x"}, metav1.ConditionFalse,
			migrationv1alpha1.ReasonOrderUnknown, "the order names x, which name no Migration of the wave"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t, newWave(func(w *migrationv1alpha1.MigrationWave) { w.Spec.Order = tc.order }),
				member("a", waveName), member("b", waveName), member("other", "w2"))
			_, w := e.reconcile()
			c := condition(t, w, migrationv1alpha1.ConditionReady)
			if c.Status != tc.status || c.Reason != tc.reason || c.Message != tc.message || c.ObservedGeneration != 2 {
				t.Fatalf("Ready = %s %s %q (generation %d), want %s %s %q", c.Status, c.Reason, c.Message,
					c.ObservedGeneration, tc.status, tc.reason, tc.message)
			}
		})
	}
}

func TestTheWindowIsMissedOnlyWhenAMachineHadNotBegunItsCutoverAtTheClose(t *testing.T) {
	rehearsal := member("r", waveName, migrationv1alpha1.MachinePhaseAwaitingCutover)
	rehearsal.Spec.Rehearsal = true
	canceled := member("c", waveName, migrationv1alpha1.MachinePhaseSyncing)
	canceled.Status.Phase = migrationv1alpha1.MigrationPhaseCanceled
	for _, tc := range []struct {
		name    string
		now     time.Time
		members []client.Object
		status  metav1.ConditionStatus
		reason  string
		message string
	}{
		{"open, a machine waits", opens, []client.Object{member("a", waveName, migrationv1alpha1.MachinePhaseAwaitingCutover)},
			metav1.ConditionFalse, migrationv1alpha1.ReasonWindowKept, "the window is still open"},
		{"a second before the close", shuts.Add(-time.Second), []client.Object{member("a", waveName, migrationv1alpha1.MachinePhaseSyncing)},
			metav1.ConditionFalse, migrationv1alpha1.ReasonWindowKept, "the window is still open"},
		{"at the close, two machines wait", shuts, []client.Object{member("a", waveName,
			migrationv1alpha1.MachinePhaseSyncing, migrationv1alpha1.MachinePhaseFencing, migrationv1alpha1.MachinePhasePending)},
			metav1.ConditionTrue, migrationv1alpha1.ReasonWindowMissed,
			"2 of the wave's machines had not begun their cutover when the window closed at 2026-12-01T12:00:00Z"},
		{"after the close, a machine waits", shuts.Add(time.Hour), []client.Object{member("a", waveName, migrationv1alpha1.MachinePhaseInitialCopy)},
			metav1.ConditionTrue, migrationv1alpha1.ReasonWindowMissed,
			"1 of the wave's machines had not begun their cutover when the window closed at 2026-12-01T12:00:00Z"},
		{"at the close, only a rehearsal and a canceled Migration wait", shuts, []client.Object{rehearsal, canceled},
			metav1.ConditionFalse, migrationv1alpha1.ReasonWindowKept,
			"no machine of the wave was left before its cutover when the window closed"},
		{"at the close, every machine began", shuts, []client.Object{member("a", waveName,
			migrationv1alpha1.MachinePhaseValidating, migrationv1alpha1.MachinePhaseLanded)},
			metav1.ConditionFalse, migrationv1alpha1.ReasonWindowKept,
			"no machine of the wave was left before its cutover when the window closed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t, append([]client.Object{newWave(nil)}, tc.members...)...)
			e.now = tc.now
			_, w := e.reconcile()
			c := condition(t, w, migrationv1alpha1.ConditionWindowMissed)
			if c.Status != tc.status || c.Reason != tc.reason || c.Message != tc.message {
				t.Fatalf("WindowMissed = %s %s %q, want %s %s %q", c.Status, c.Reason, c.Message, tc.status, tc.reason, tc.message)
			}
		})
	}
	// A miss is fixed at the close: the machine left waiting is canceled
	// afterwards and the window stays missed; a new generation of the wave
	// (a window moved, closed still) is judged again.
	t.Run("a missed close stays missed when its machine is canceled after it", func(t *testing.T) {
		e := newEnv(t, newWave(nil), member("a", waveName, migrationv1alpha1.MachinePhaseSyncing))
		e.now = shuts
		_, missed := e.reconcile()
		at := *condition(t, missed, migrationv1alpha1.ConditionWindowMissed)
		m := &migrationv1alpha1.Migration{}
		if err := e.c.Get(t.Context(), types.NamespacedName{Namespace: ns, Name: "a"}, m); err != nil {
			t.Fatal(err)
		}
		m.Status.Phase = migrationv1alpha1.MigrationPhaseCanceled
		if err := e.c.Status().Update(t.Context(), m); err != nil {
			t.Fatal(err)
		}
		e.now = shuts.Add(time.Minute)
		_, w := e.reconcile()
		c := condition(t, w, migrationv1alpha1.ConditionWindowMissed)
		if at.Status != metav1.ConditionTrue || c.Status != at.Status || c.Reason != at.Reason || c.Message != at.Message {
			t.Fatalf("WindowMissed after the cancel = %s %s %q, want it kept as %s %s %q", c.Status, c.Reason, c.Message,
				at.Status, at.Reason, at.Message)
		}
		w.Generation++
		w.Spec.Window.NotAfter = metav1.NewTime(shuts.Add(30 * time.Second))
		if err := e.c.Update(t.Context(), w); err != nil {
			t.Fatal(err)
		}
		if _, w = e.reconcile(); condition(t, w, migrationv1alpha1.ConditionWindowMissed).Reason != migrationv1alpha1.ReasonWindowKept {
			t.Fatalf("WindowMissed of a moved window = %+v, want False", condition(t, w, migrationv1alpha1.ConditionWindowMissed))
		}
	})
}

func TestTheWaveIsLookedAtAgainWhenItsWindowOpensAndCloses(t *testing.T) {
	for _, tc := range []struct {
		name string
		now  time.Time
		want time.Duration
	}{
		{"before the window", t0, time.Hour},
		{"at the open", opens, 2 * time.Hour},
		{"inside the window", opens.Add(30 * time.Minute), 90 * time.Minute},
		{"at the close", shuts, 0},
		{"after the close", shuts.Add(time.Minute), 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t, newWave(nil))
			e.now = tc.now
			res, _ := e.reconcile()
			if res.RequeueAfter != tc.want {
				t.Fatalf("requeueAfter = %s, want %s", res.RequeueAfter, tc.want)
			}
		})
	}
}

func TestAnUnchangedStatusIsNotWrittenAgain(t *testing.T) {
	e := newEnv(t, newWave(nil), member("a", waveName, migrationv1alpha1.MachinePhaseSyncing))
	_, first := e.reconcile()
	e.now = e.now.Add(time.Minute)
	_, second := e.reconcile()
	if first.ResourceVersion != second.ResourceVersion {
		t.Fatalf("the status was written again: resourceVersion %s then %s", first.ResourceVersion, second.ResourceVersion)
	}
}

// gatewayWorld is a network map that puts net-1 onto extension ext-1 and net-2
// onto a pod network, a plan of three machines (vm-1 and vm-2 on net-1, vm-3 on
// net-2) and a Migration of vm-1 and vm-2.
type gatewayWorld struct {
	wave  *migrationv1alpha1.MigrationWave
	nets  *migrationv1alpha1.NetworkMap
	plan  *migrationv1alpha1.MigrationPlan
	other *migrationv1alpha1.MigrationPlan
	mig   *migrationv1alpha1.Migration
	more  []client.Object
}

func newGatewayWorld() *gatewayWorld {
	g := &gatewayWorld{wave: newWave(func(w *migrationv1alpha1.MigrationWave) { w.Spec.ExtensionRef = "ext-1" })}
	g.nets = &migrationv1alpha1.NetworkMap{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "nm"},
		Spec: migrationv1alpha1.NetworkMapSpec{Map: []migrationv1alpha1.NetworkMapEntry{
			{Source: migrationv1alpha1.MapSource{ID: "net-1"}, Destination: migrationv1alpha1.NetworkDestination{
				Type: migrationv1alpha1.NetworkDestinationExtension, ExtensionRef: "ext-1"}},
			{Source: migrationv1alpha1.MapSource{ID: "net-2"}, Destination: migrationv1alpha1.NetworkDestination{
				Type: migrationv1alpha1.NetworkDestinationExtension, ExtensionRef: "ext-2"}},
		}},
		Status: migrationv1alpha1.NetworkMapStatus{Resolved: []migrationv1alpha1.ResolvedNetwork{
			{SourceID: "net-1", CIDR: "10.0.0.0/24"}, {SourceID: "net-2", CIDR: "10.0.1.0/24"},
		}},
	}
	g.plan = plan("plan", "nm", vm("vm-1", "net-1", "10.0.0.5"), vm("vm-2", "net-1", "10.0.0.6"), vm("vm-3", "net-2", "10.0.1.7"))
	g.other = plan("plan-b", "nm-b", vm("vm-9", "net-9", "10.0.0.9"))
	g.mig = &migrationv1alpha1.Migration{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "m1"},
		Spec:       migrationv1alpha1.MigrationSpec{Plan: "plan", VMs: []string{"vm-1", "vm-2"}, Wave: waveName},
		Status: migrationv1alpha1.MigrationStatus{Phase: migrationv1alpha1.MigrationPhaseAccepted, VMs: []migrationv1alpha1.MachineStatus{
			{ID: "vm-1", Phase: migrationv1alpha1.MachinePhaseAccepted}, {ID: "vm-2", Phase: migrationv1alpha1.MachinePhaseAccepted},
		}},
	}
	return g
}

func plan(name, networkMap string, vms ...migrationv1alpha1.PlanVMStatus) *migrationv1alpha1.MigrationPlan {
	p := &migrationv1alpha1.MigrationPlan{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: name}}
	p.Spec.Map.Network = networkMap
	for _, v := range vms {
		p.Spec.VMs = append(p.Spec.VMs, migrationv1alpha1.PlanVM{ID: v.ID})
	}
	p.Status.VMs = vms
	return p
}

func vm(id, network, ip string) migrationv1alpha1.PlanVMStatus {
	return migrationv1alpha1.PlanVMStatus{ID: id, NICs: []migrationv1alpha1.SourceNIC{{NetworkID: network, IP: ip, Connected: true}}}
}

// running is a running Migration of one machine of plan-b.
func running(phase migrationv1alpha1.MigrationPhase) *migrationv1alpha1.Migration {
	return &migrationv1alpha1.Migration{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "m2"},
		Spec:       migrationv1alpha1.MigrationSpec{Plan: "plan-b"},
		Status: migrationv1alpha1.MigrationStatus{Phase: phase, VMs: []migrationv1alpha1.MachineStatus{
			{ID: "vm-9", Phase: migrationv1alpha1.MachinePhaseSyncing},
		}},
	}
}

func TestTheGatewayMovesOnlyWhenEveryMachineOnTheExtensionIsAccepted(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*gatewayWorld)
		want   bool
	}{
		{"every machine on the extension is accepted", func(*gatewayWorld) {}, true},
		{"a machine on the extension has landed only", func(g *gatewayWorld) {
			g.mig.Status.VMs[1].Phase = migrationv1alpha1.MachinePhaseLanded
		}, false},
		{"a machine on the extension is in no Migration", func(g *gatewayWorld) { g.mig.Status.VMs = g.mig.Status.VMs[:1] }, false},
		{"the wave names no extension", func(g *gatewayWorld) { g.wave.Spec.ExtensionRef = "" }, false},
		{"the range is not resolved yet", func(g *gatewayWorld) { g.nets.Status.Resolved = g.nets.Status.Resolved[1:] }, false},
		{"the range cannot be read", func(g *gatewayWorld) { g.nets.Status.Resolved[0].CIDR = "10.0.0/24" }, false},
		{"no machine is on the extension", func(g *gatewayWorld) {
			g.plan.Status.VMs[0].NICs[0].NetworkID = "net-2"
			g.plan.Status.VMs[1].NICs[0].NetworkID = "net-2"
		}, false},
		{"a running Migration moves a machine with an address in the range", func(g *gatewayWorld) {
			g.more = append(g.more, g.other, running(migrationv1alpha1.MigrationPhaseRunning))
		}, false},
		{"that Migration has ended", func(g *gatewayWorld) {
			g.more = append(g.more, g.other, running(migrationv1alpha1.MigrationPhaseFailed))
		}, true},
		{"its machine's address is outside the range", func(g *gatewayWorld) {
			g.other.Status.VMs[0].NICs[0].IP = "10.0.2.9"
			g.more = append(g.more, g.other, running(migrationv1alpha1.MigrationPhaseRunning))
		}, true},
		{"its machine reports no address", func(g *gatewayWorld) {
			g.other.Status.VMs[0].NICs[0].IP = ""
			g.more = append(g.more, g.other, running(migrationv1alpha1.MigrationPhaseRunning))
		}, true},
		{"its machine's address cannot be read", func(g *gatewayWorld) {
			g.other.Status.VMs[0].NICs[0].IP = "10.0.0"
			g.more = append(g.more, g.other, running(migrationv1alpha1.MigrationPhaseRunning))
		}, false},
		{"its plan has not reported the machine", func(g *gatewayWorld) {
			g.other.Status.VMs = nil
			g.more = append(g.more, g.other, running(migrationv1alpha1.MigrationPhaseRunning))
		}, false},
		{"its plan does not exist", func(g *gatewayWorld) {
			g.more = append(g.more, running(migrationv1alpha1.MigrationPhaseRunning))
		}, true},
		{"it names only a machine outside the range", func(g *gatewayWorld) {
			g.other = plan("plan-b", "nm-b", vm("vm-9", "net-9", "10.0.0.9"), vm("vm-8", "net-9", "10.0.2.8"))
			r := running(migrationv1alpha1.MigrationPhaseRunning)
			r.Spec.VMs = []string{"vm-8"}
			r.Status.VMs[0].ID = "vm-8"
			g.more = append(g.more, g.other, r)
		}, true},
		{"a running Migration whose machines in the range are accepted", func(g *gatewayWorld) {
			g.mig.Status.Phase = migrationv1alpha1.MigrationPhaseRunning
		}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := newGatewayWorld()
			tc.change(g)
			e := newEnv(t, append([]client.Object{g.wave, g.nets, g.plan, g.mig}, g.more...)...)
			_, w := e.reconcile()
			if w.Status.ReadyForGatewayMove != tc.want {
				t.Fatalf("readyForGatewayMove = %t, want %t", w.Status.ReadyForGatewayMove, tc.want)
			}
		})
	}
}

func TestAListThatFailsIsReturnedAndNothingIsWritten(t *testing.T) {
	for _, tc := range []struct{ list, want string }{
		{"*v1alpha1.MigrationList", "listing the migrations"},
		{"*v1alpha1.MigrationPlanList", "listing the migration plans"},
		{"*v1alpha1.NetworkMapList", "listing the network maps"},
	} {
		t.Run(tc.list, func(t *testing.T) {
			e := newEnv(t, newWave(nil), member("a", waveName, migrationv1alpha1.MachinePhaseSyncing))
			e.fail = tc.list
			_, err := e.r.Reconcile(t.Context(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: ns, Name: waveName}})
			if err == nil || !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), "the apiserver is gone") {
				t.Fatalf("err = %v, want %q wrapping the list error", err, tc.want)
			}
			if w := e.wave(); w.Status.ObservedGeneration != 0 || len(w.Status.Conditions) != 0 {
				t.Fatalf("the status was written: %+v", w.Status)
			}
		})
	}
}

func TestOnlyTheControllersNamespaceIsLookedAt(t *testing.T) {
	far := newWave(nil)
	far.Namespace = "elsewhere"
	gone := newWave(nil)
	gone.Name = "gone"
	gone.DeletionTimestamp = &metav1.Time{Time: t0}
	gone.Finalizers = []string{"migration.openova.io/test"}
	e := newEnv(t, newWave(nil), far, gone, member("a", waveName))
	for _, req := range []types.NamespacedName{{Namespace: "elsewhere", Name: waveName}, {Namespace: ns, Name: "gone"}, {Namespace: ns, Name: "missing"}} {
		res, err := e.r.Reconcile(t.Context(), ctrl.Request{NamespacedName: req})
		if err != nil || res != (ctrl.Result{}) {
			t.Fatalf("%s: result %+v, err %v, want nothing", req, res, err)
		}
	}
	w := &migrationv1alpha1.MigrationWave{}
	for _, key := range []types.NamespacedName{{Namespace: "elsewhere", Name: waveName}, {Namespace: ns, Name: "gone"}} {
		if err := e.c.Get(t.Context(), key, w); err != nil {
			t.Fatal(err)
		}
		if len(w.Status.Conditions) != 0 {
			t.Fatalf("%s: the status was written: %+v", key, w.Status)
		}
	}

	got := e.r.waves(t.Context(), member("a", waveName))
	if len(got) != 2 || got[0].Namespace != ns || got[1].Namespace != ns {
		t.Fatalf("a Migration of the namespace maps to %v, want both waves of the namespace", got)
	}
	far2 := member("b", waveName)
	far2.Namespace = "elsewhere"
	if got := e.r.waves(t.Context(), far2); got != nil {
		t.Fatalf("a Migration of another namespace maps to %v, want nothing", got)
	}
	e.fail = "*v1alpha1.MigrationWaveList"
	if got := e.r.waves(t.Context(), member("a", waveName)); got != nil {
		t.Fatalf("a failed list maps to %v, want nothing", got)
	}
}
