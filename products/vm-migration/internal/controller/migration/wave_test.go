package migration

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	migrationv1alpha1 "github.com/openova-io/openova/products/vm-migration/api/v1alpha1"
)

const waveName = "w1"

const (
	awaiting   = migrationv1alpha1.MachinePhaseAwaitingCutover
	syncingVM  = migrationv1alpha1.MachinePhaseSyncing
	converting = migrationv1alpha1.MachinePhaseConverting
	acceptedVM = migrationv1alpha1.MachinePhaseAccepted
)

// waveOf is a wave whose window holds t0, changed by mutate.
func waveOf(mutate func(*migrationv1alpha1.MigrationWave)) *migrationv1alpha1.MigrationWave {
	w := &migrationv1alpha1.MigrationWave{
		ObjectMeta: metav1.ObjectMeta{Namespace: testNS, Name: waveName},
		Spec: migrationv1alpha1.MigrationWaveSpec{
			Window:      migrationv1alpha1.WaveWindow{NotBefore: metav1.NewTime(t0.Add(-time.Hour)), NotAfter: metav1.NewTime(t0.Add(time.Hour))},
			MaxInFlight: 5,
		},
	}
	if mutate != nil {
		mutate(w)
	}
	return w
}

// joined is another Migration of the wave with machines in these phases.
func joined(name string, phases ...migrationv1alpha1.MachinePhase) *migrationv1alpha1.Migration {
	m := &migrationv1alpha1.Migration{
		ObjectMeta: metav1.ObjectMeta{Namespace: testNS, Name: name},
		Spec:       migrationv1alpha1.MigrationSpec{Plan: planName, Wave: waveName},
		Status:     migrationv1alpha1.MigrationStatus{Phase: migrationv1alpha1.MigrationPhaseRunning},
	}
	for i, ph := range phases {
		m.Status.VMs = append(m.Status.VMs, migrationv1alpha1.MachineStatus{ID: fmt.Sprintf("%s-%d", name, i), Phase: ph})
	}
	return m
}

func with(m *migrationv1alpha1.Migration, mutate func(*migrationv1alpha1.Migration)) *migrationv1alpha1.Migration {
	mutate(m)
	return m
}

// gatePass is a pass of the Migration mig, whose cutover is due, with a
// machine in each phase; groups gives the plan group of each machine.
func gatePass(cl client.Client, wave string, groups []string, phases []migrationv1alpha1.MachinePhase) *pass {
	c := metav1.NewTime(t0.Add(-time.Minute))
	mig := &migrationv1alpha1.Migration{
		ObjectMeta: metav1.ObjectMeta{Namespace: testNS, Name: migName},
		Spec:       migrationv1alpha1.MigrationSpec{Plan: planName, Wave: wave, Cutover: &c},
	}
	plan := &migrationv1alpha1.MigrationPlan{ObjectMeta: metav1.ObjectMeta{Namespace: testNS, Name: planName}}
	for i, ph := range phases {
		id := fmt.Sprintf("vm-%d", i+1)
		mig.Status.VMs = append(mig.Status.VMs, migrationv1alpha1.MachineStatus{ID: id, Phase: ph})
		vm := migrationv1alpha1.PlanVM{ID: id}
		if i < len(groups) {
			vm.Group = groups[i]
		}
		plan.Spec.VMs = append(plan.Spec.VMs, vm)
	}
	return &pass{r: &MigrationReconciler{Client: cl, Reader: cl}, mig: mig, now: metav1.NewTime(t0), plan: plan, ready: true}
}

func (p *pass) fencedIDs() []string {
	var ids []string
	for _, m := range p.mig.Status.VMs {
		if m.Phase == migrationv1alpha1.MachinePhaseFencing {
			ids = append(ids, m.ID)
		}
	}
	return ids
}

func TestAWaveAdmitsGroupsByItsWindowItsOrderAndItsLimit(t *testing.T) {
	two := []migrationv1alpha1.MachinePhase{awaiting, awaiting}
	three := []migrationv1alpha1.MachinePhase{awaiting, awaiting, awaiting}
	together := []string{"g", "g", "g"}
	held := func(m *migrationv1alpha1.Migration) { m.Finalizers = []string{"test.openova.io/hold"}; m.DeletionTimestamp = &metav1.Time{Time: t0} }
	cases := []struct {
		name   string
		noWave bool
		wave   func(*migrationv1alpha1.MigrationWave)
		absent bool
		groups []string
		self   []migrationv1alpha1.MachinePhase
		others []*migrationv1alpha1.Migration
		fenced []string
		wait   time.Duration
	}{
		{name: "a Migration of no wave cuts over as before", noWave: true, self: two, fenced: []string{"vm-1", "vm-2"}, wait: time.Second},
		{name: "a wave inside its window admits every group under the limit", self: two, fenced: []string{"vm-1", "vm-2"}, wait: time.Second},
		{name: "a wave that is missing holds the cutover", absent: true, self: two, wait: waitPoll},
		{name: "a wave being deleted holds the cutover", wave: func(w *migrationv1alpha1.MigrationWave) {
			w.Finalizers = []string{"test.openova.io/hold"}
			w.DeletionTimestamp = &metav1.Time{Time: t0}
		}, self: two, wait: waitPoll},
		{name: "a window that has not opened holds until it opens", wave: func(w *migrationv1alpha1.MigrationWave) {
			w.Spec.Window.NotBefore = metav1.NewTime(t0.Add(30 * time.Minute))
			w.Spec.Window.NotAfter = metav1.NewTime(t0.Add(2 * time.Hour))
		}, self: two, wait: 30 * time.Minute},
		{name: "a window that opens at this instant admits", wave: func(w *migrationv1alpha1.MigrationWave) { w.Spec.Window.NotBefore = metav1.NewTime(t0) }, self: two, fenced: []string{"vm-1", "vm-2"}, wait: time.Second},
		{name: "a window that closes at this instant holds for good", wave: func(w *migrationv1alpha1.MigrationWave) { w.Spec.Window.NotAfter = metav1.NewTime(t0) }, self: two},
		{name: "a window that closes a second later admits", wave: func(w *migrationv1alpha1.MigrationWave) { w.Spec.Window.NotAfter = metav1.NewTime(t0.Add(time.Second)) }, self: two, fenced: []string{"vm-1", "vm-2"}, wait: time.Second},
		{name: "a limit of one admits one machine", wave: func(w *migrationv1alpha1.MigrationWave) { w.Spec.MaxInFlight = 1 }, self: two, fenced: []string{"vm-1"}, wait: time.Second},
		{name: "a limit counts the machines of the Migration already in flight", wave: func(w *migrationv1alpha1.MigrationWave) { w.Spec.MaxInFlight = 2 },
			self: []migrationv1alpha1.MachinePhase{converting, awaiting, awaiting}, fenced: []string{"vm-2"}, wait: time.Second},
		{name: "a limit counts the machines of the other Migrations in flight", wave: func(w *migrationv1alpha1.MigrationWave) { w.Spec.MaxInFlight = 2 },
			self: two, others: []*migrationv1alpha1.Migration{joined("zeta", converting, acceptedVM)}, fenced: []string{"vm-1"}, wait: time.Second},
		{name: "a full wave refuses and looks again", wave: func(w *migrationv1alpha1.MigrationWave) { w.Spec.MaxInFlight = 2 },
			self: two, others: []*migrationv1alpha1.Migration{joined("zeta", converting, migrationv1alpha1.MachinePhaseFencing)}, wait: waitPoll},
		{name: "a wave that names no limit admits five", wave: func(w *migrationv1alpha1.MigrationWave) { w.Spec.MaxInFlight = 0 },
			self: two, others: []*migrationv1alpha1.Migration{joined("zeta", converting, converting, converting, converting)}, fenced: []string{"vm-1"}, wait: time.Second},
		{name: "a group larger than the limit goes alone", wave: func(w *migrationv1alpha1.MigrationWave) { w.Spec.MaxInFlight = 2 },
			groups: together, self: three, fenced: []string{"vm-1", "vm-2", "vm-3"}, wait: time.Second},
		{name: "a group larger than the limit waits for the wave to empty", wave: func(w *migrationv1alpha1.MigrationWave) { w.Spec.MaxInFlight = 2 },
			groups: together, self: three, others: []*migrationv1alpha1.Migration{joined("zeta", converting)}, wait: waitPoll},
		{name: "a group is admitted whole or not at all", wave: func(w *migrationv1alpha1.MigrationWave) { w.Spec.MaxInFlight = 5 },
			groups: together, self: three, others: []*migrationv1alpha1.Migration{joined("zeta", converting, converting, converting)}, wait: waitPoll},
		{name: "a refused group holds the groups behind it", wave: func(w *migrationv1alpha1.MigrationWave) { w.Spec.MaxInFlight = 3 },
			groups: []string{"b", "b", "b", "a"}, self: []migrationv1alpha1.MachinePhase{awaiting, awaiting, awaiting, awaiting},
			others: []*migrationv1alpha1.Migration{joined("zeta", converting)}, wait: waitPoll},
		{name: "the machines of another wave are not counted", wave: func(w *migrationv1alpha1.MigrationWave) { w.Spec.MaxInFlight = 1 },
			self: two, others: []*migrationv1alpha1.Migration{with(joined("zeta", converting), func(m *migrationv1alpha1.Migration) { m.Spec.Wave = "w2" })}, fenced: []string{"vm-1"}, wait: time.Second},
		{name: "the machines of a deleted Migration are not counted", wave: func(w *migrationv1alpha1.MigrationWave) { w.Spec.MaxInFlight = 1 },
			self: two, others: []*migrationv1alpha1.Migration{with(joined("zeta", converting), held)}, fenced: []string{"vm-1"}, wait: time.Second},
		{name: "a Migration earlier in the order with a machine still copying holds", wave: func(w *migrationv1alpha1.MigrationWave) { w.Spec.Order = []migrationv1alpha1.WaveMember{"zeta", migName} },
			self: two, others: []*migrationv1alpha1.Migration{joined("zeta", syncingVM)}, wait: waitPoll},
		{name: "a Migration earlier in the order that reported no machine holds", wave: func(w *migrationv1alpha1.MigrationWave) { w.Spec.Order = []migrationv1alpha1.WaveMember{"zeta", migName} },
			self: two, others: []*migrationv1alpha1.Migration{joined("zeta")}, wait: waitPoll},
		{name: "a Migration earlier in the order whose machines all began does not hold", wave: func(w *migrationv1alpha1.MigrationWave) { w.Spec.Order = []migrationv1alpha1.WaveMember{"zeta", migName} },
			self: two, others: []*migrationv1alpha1.Migration{joined("zeta", converting, migrationv1alpha1.MachinePhaseFailed)}, fenced: []string{"vm-1", "vm-2"}, wait: time.Second},
		{name: "a rehearsal earlier in the order does not hold", wave: func(w *migrationv1alpha1.MigrationWave) { w.Spec.Order = []migrationv1alpha1.WaveMember{"zeta", migName} },
			self: two, others: []*migrationv1alpha1.Migration{with(joined("zeta", syncingVM), func(m *migrationv1alpha1.Migration) { m.Spec.Rehearsal = true })}, fenced: []string{"vm-1", "vm-2"}, wait: time.Second},
		{name: "a failed Migration earlier in the order does not hold", wave: func(w *migrationv1alpha1.MigrationWave) { w.Spec.Order = []migrationv1alpha1.WaveMember{"zeta", migName} },
			self: two, others: []*migrationv1alpha1.Migration{with(joined("zeta", syncingVM), func(m *migrationv1alpha1.Migration) { m.Status.Phase = migrationv1alpha1.MigrationPhaseFailed })}, fenced: []string{"vm-1", "vm-2"}, wait: time.Second},
		{name: "a canceled machine earlier in the order does not hold", wave: func(w *migrationv1alpha1.MigrationWave) { w.Spec.Order = []migrationv1alpha1.WaveMember{"zeta", migName} },
			self: two, others: []*migrationv1alpha1.Migration{with(joined("zeta", syncingVM), func(m *migrationv1alpha1.Migration) { m.Spec.Cancel = []string{"zeta-0"} })}, fenced: []string{"vm-1", "vm-2"}, wait: time.Second},
		{name: "a Migration later in the order does not hold", wave: func(w *migrationv1alpha1.MigrationWave) { w.Spec.Order = []migrationv1alpha1.WaveMember{migName, "alpha"} },
			self: two, others: []*migrationv1alpha1.Migration{joined("alpha", syncingVM)}, fenced: []string{"vm-1", "vm-2"}, wait: time.Second},
		{name: "a Migration the order names goes before one it does not", wave: func(w *migrationv1alpha1.MigrationWave) { w.Spec.Order = []migrationv1alpha1.WaveMember{"zeta"} },
			self: two, others: []*migrationv1alpha1.Migration{joined("zeta", syncingVM)}, wait: waitPoll},
		{name: "Migrations the order does not name go by name", self: two,
			others: []*migrationv1alpha1.Migration{joined("alpha", syncingVM), joined("zeta", syncingVM)}, wait: waitPoll},
		{name: "a Migration the order does not name and whose name sorts later does not hold", self: two,
			others: []*migrationv1alpha1.Migration{joined("zeta", syncingVM)}, fenced: []string{"vm-1", "vm-2"}, wait: time.Second},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var objs []client.Object
			if !tc.absent && !tc.noWave {
				objs = append(objs, waveOf(tc.wave))
			}
			for _, o := range tc.others {
				objs = append(objs, o)
			}
			cl := fake.NewClientBuilder().WithScheme(testScheme(t)).WithObjects(objs...).Build()
			wave := waveName
			if tc.noWave {
				wave = ""
			}
			p := gatePass(cl, wave, tc.groups, tc.self)
			if err := p.gather(t.Context()); err != nil {
				t.Fatalf("gather: %v", err)
			}
			if got := p.fencedIDs(); !slices.Equal(got, tc.fenced) {
				t.Errorf("fenced %q; want %q", got, tc.fenced)
			}
			if p.wait != tc.wait {
				t.Errorf("looks again after %s; want %s", p.wait, tc.wait)
			}
		})
	}
}

func TestAWaveThatCannotBeReadIsReturned(t *testing.T) {
	gone := errors.New("the apiserver is gone")
	cases := []struct {
		name  string
		funcs interceptor.Funcs
		want  string
	}{
		{name: "the wave", funcs: interceptor.Funcs{Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if _, ok := obj.(*migrationv1alpha1.MigrationWave); ok {
				return gone
			}
			return c.Get(ctx, key, obj, opts...)
		}}, want: "reading the wave w1"},
		{name: "the Migrations of the wave", funcs: interceptor.Funcs{List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			if _, ok := list.(*migrationv1alpha1.MigrationList); ok {
				return gone
			}
			return c.List(ctx, list, opts...)
		}}, want: "listing the migrations of the wave w1"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cl := fake.NewClientBuilder().WithScheme(testScheme(t)).WithObjects(waveOf(nil)).WithInterceptorFuncs(tc.funcs).Build()
			p := gatePass(cl, waveName, nil, []migrationv1alpha1.MachinePhase{awaiting})
			err := p.gather(t.Context())
			if !errors.Is(err, gone) || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("gather returned %v; want %q wrapping the read error", err, tc.want)
			}
			if got := p.fencedIDs(); len(got) != 0 {
				t.Fatalf("fenced %q on a wave it could not read", got)
			}
		})
	}
}

// TestAWaveHoldsTheCutoverOfTheReconcileUntilItsWindowOpens drives the gate
// through the whole reconcile: the machine awaits its cutover until the window
// opens and is fenced at the first pass inside it.
func TestAWaveHoldsTheCutoverOfTheReconcileUntilItsWindowOpens(t *testing.T) {
	h := newHarness(t)
	w := newWorld()
	cutoverFacts(w)
	h.install(w)
	opens := t0.Add(2 * time.Hour)
	h.create(waveOf(func(wv *migrationv1alpha1.MigrationWave) {
		wv.Spec.Window.NotBefore = metav1.NewTime(opens)
		wv.Spec.Window.NotAfter = metav1.NewTime(opens.Add(time.Hour))
	}))
	h.migration(migName, func(m *migrationv1alpha1.Migration) {
		c := metav1.NewTime(t0)
		m.Spec.Cutover = &c
		m.Spec.Wave = waveName
	})
	h.copying(migName)
	h.bind(migName)
	h.now = h.now.Add(time.Minute)
	h.finish(migName, "c0", copied(0, "cid-root-0", "cid-data-0"), true)
	res := h.reconcile(migName)
	h.want(migName, awaiting)
	if res.RequeueAfter <= 0 || res.RequeueAfter > opens.Sub(h.now) {
		t.Fatalf("the Migration is looked at again after %s; want at most %s, when the window opens", res.RequeueAfter, opens.Sub(h.now))
	}
	h.now = opens
	h.reconcile(migName)
	h.want(migName, migrationv1alpha1.MachinePhaseFencing)
}

// TestAWaveThatCannotBeReadFailsTheReconcile drives the read error through the
// whole reconcile: the pass returns it, the machine stays awaiting, and the next
// pass that reads the wave fences it.
func TestAWaveThatCannotBeReadFailsTheReconcile(t *testing.T) {
	h := newHarness(t)
	w := newWorld()
	cutoverFacts(w)
	h.install(w)
	opens := t0.Add(2 * time.Hour)
	h.create(waveOf(func(wv *migrationv1alpha1.MigrationWave) {
		wv.Spec.Window.NotBefore = metav1.NewTime(opens)
		wv.Spec.Window.NotAfter = metav1.NewTime(opens.Add(time.Hour))
	}))
	h.migration(migName, func(m *migrationv1alpha1.Migration) {
		c := metav1.NewTime(t0)
		m.Spec.Cutover = &c
		m.Spec.Wave = waveName
	})
	h.copying(migName)
	h.bind(migName)
	h.now = h.now.Add(time.Minute)
	h.finish(migName, "c0", copied(0, "cid-root-0", "cid-data-0"), true)
	h.reconcile(migName)
	h.want(migName, awaiting)
	h.now = opens
	gone := errors.New("the apiserver is gone")
	healthy := h.c
	h.c = interceptor.NewClient(healthy, interceptor.Funcs{Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
		if _, ok := obj.(*migrationv1alpha1.MigrationWave); ok {
			return gone
		}
		return c.Get(ctx, key, obj, opts...)
	}})
	_, err := h.reconcileErr(migName)
	h.c = healthy
	if !errors.Is(err, gone) {
		t.Fatalf("the reconcile returned %v; want the read error of the wave", err)
	}
	h.want(migName, awaiting)
	h.reconcile(migName)
	h.want(migName, migrationv1alpha1.MachinePhaseFencing)
}

func TestAWaveMapsToTheMigrationsThatJoinIt(t *testing.T) {
	objs := []client.Object{
		joined("a"), joined("c"),
		with(joined("b"), func(m *migrationv1alpha1.Migration) { m.Spec.Wave = "w2" }),
		with(joined("d"), func(m *migrationv1alpha1.Migration) { m.Spec.Wave = "" }),
		with(joined("e"), func(m *migrationv1alpha1.Migration) { m.Namespace = "elsewhere" }),
	}
	cl := fake.NewClientBuilder().WithScheme(testScheme(t)).WithObjects(objs...).Build()
	r := &MigrationReconciler{Client: cl}
	var got []string
	for _, req := range r.migrationsOfWave(t.Context(), waveOf(nil)) {
		got = append(got, req.String())
	}
	slices.Sort(got)
	if want := []string{testNS + "/a", testNS + "/c"}; !slices.Equal(got, want) {
		t.Fatalf("the wave maps to %q; want %q", got, want)
	}

	failing := fake.NewClientBuilder().WithScheme(testScheme(t)).WithObjects(objs...).WithInterceptorFuncs(interceptor.Funcs{
		List: func(context.Context, client.WithWatch, client.ObjectList, ...client.ListOption) error { return errors.New("the apiserver is gone") },
	}).Build()
	r.Client = failing
	if got := r.migrationsOfWave(t.Context(), waveOf(nil)); got != nil {
		t.Fatalf("a failed list maps to %v; want nothing", got)
	}
}
