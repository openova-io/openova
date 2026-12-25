package migration

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"reflect"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-logr/logr"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/cache/informertest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	ctrlconfig "sigs.k8s.io/controller-runtime/pkg/config"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllertest"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	migrationv1alpha1 "github.com/openova-io/openova/products/vm-migration/api/v1alpha1"
	"github.com/openova-io/openova/products/vm-migration/internal/jobs"
	"github.com/openova-io/openova/products/vm-migration/internal/landing"
)

// onceInputs are the inputs of the first copy of the machine.
func onceInputs() jobs.Inputs {
	return jobs.Inputs{
		HashKey: migName + "/" + vmID, VM: vmID, Host: provName, Provider: provName,
		Disks: []int32{2000}, Args: []string{"sync", "--vm=" + vmID},
	}
}

// bareController is a controller on c, a fake API server without the stamps of
// the harness, so two controllers may call it at once.
func bareController(c client.Client) *MigrationReconciler {
	return &MigrationReconciler{Client: c, Reader: c, Recorder: record.NewFakeRecorder(8), Config: validConfig(), Now: func() time.Time { return t0 }}
}

func jobsOf(t *testing.T, c client.Client) []string {
	t.Helper()
	list := &batchv1.JobList{}
	if err := c.List(context.Background(), list); err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, j := range list.Items {
		names = append(names, j.Namespace+"/"+j.Name)
	}
	sort.Strings(names)
	return names
}

// TestTheStartOfAJobIsOnceAcrossTwoControllers starts the same step from two
// controllers at once on one API server: the API server creates the Job once,
// one controller is told it made it and the other that it exists; a third
// start after both makes nothing.
func TestTheStartOfAJobIsOnceAcrossTwoControllers(t *testing.T) {
	ctx := context.Background()
	s := testScheme(t)
	mig := &migrationv1alpha1.Migration{
		ObjectMeta: metav1.ObjectMeta{Namespace: testNS, Name: migName, UID: "uid-mig"},
		Spec:       migrationv1alpha1.MigrationSpec{Plan: planName},
	}
	c := fake.NewClientBuilder().WithScheme(s).WithRESTMapper(testMapper(s)).WithObjects(mig.DeepCopy()).Build()

	type start struct {
		created bool
		err     error
	}
	starts := make(chan start, 2)
	gate := make(chan struct{})
	var ready sync.WaitGroup
	for _, r := range []*MigrationReconciler{bareController(c), bareController(c)} {
		ready.Add(1)
		go func() {
			ready.Done()
			<-gate
			created, err := r.startJob(ctx, mig, jobs.RoleCopy, "c0", onceInputs())
			starts <- start{created, err}
		}()
	}
	ready.Wait()
	close(gate)
	made := 0
	for range 2 {
		st := <-starts
		if st.err != nil {
			t.Fatalf("a controller could not start the Job: %v", st.err)
		}
		if st.created {
			made++
		}
	}
	if made != 1 {
		t.Errorf("%d of the two controllers created the Job; want exactly one", made)
	}
	if created, err := bareController(c).startJob(ctx, mig, jobs.RoleCopy, "c0", onceInputs()); created || err != nil {
		t.Errorf("a third start after both gave created=%v err=%v; want false and nil", created, err)
	}
	if got, want := jobsOf(t, c), []string{testNS + "/" + jobs.JobName(migName+"/"+vmID, "c0")}; !slices.Equal(got, want) {
		t.Errorf("the Jobs are %q; want %q", got, want)
	}
}

// TestAJobCarriesTheConfigAndIsControlledByTheMigration reads each value of
// the configuration back from the Job it starts.
func TestAJobCarriesTheConfigAndIsControlledByTheMigration(t *testing.T) {
	for _, c := range []struct {
		name    string
		mode    corev1.PersistentVolumeMode
		devices int
		mounts  int
	}{
		{name: "a block volume reaches the worker as a device", mode: corev1.PersistentVolumeBlock, devices: 1},
		{name: "a filesystem volume reaches the worker as a mount", mode: corev1.PersistentVolumeFilesystem, mounts: 1},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := newHarness(t)
			h.cfg.VolumeMode = c.mode
			h.cfg.DeadlineSeconds = 5400
			m := h.migration(migName, nil)
			if created, err := h.reconciler().startJob(h.ctx, m, jobs.RoleCopy, "c0", onceInputs()); !created || err != nil {
				t.Fatalf("the start gave created=%v err=%v; want true and nil", created, err)
			}
			j := h.job(migName, "c0")
			if j == nil {
				t.Fatal("the Job was not created")
			}
			if j.Namespace != testNS || j.Labels[jobs.LabelMigration] != migName {
				t.Errorf("the Job is in %q with the migration label %q; want %q and %q", j.Namespace, j.Labels[jobs.LabelMigration], testNS, migName)
			}
			if d := j.Spec.ActiveDeadlineSeconds; d == nil || *d != 5400 {
				t.Errorf("the deadline of the Job is %v; want 5400", d)
			}
			pod := j.Spec.Template.Spec
			if want := map[string]string{"catalyst.openova.io/pool": "migration-pool"}; !reflect.DeepEqual(pod.NodeSelector, want) {
				t.Errorf("the node selector is %v; want %v", pod.NodeSelector, want)
			}
			if len(pod.Containers) == 0 {
				t.Fatal("the Job has no container")
			}
			for _, ct := range pod.Containers {
				if ct.Image != workerImg {
					t.Errorf("the container %s runs %q; want %q", ct.Name, ct.Image, workerImg)
				}
			}
			if got := workerArgs(t, j); !slices.Equal(got, onceInputs().Args) {
				t.Errorf("the worker arguments are %q; want %q", got, onceInputs().Args)
			}
			devices, mounts := 0, 0
			for _, d := range pod.Containers[0].VolumeDevices {
				if strings.HasPrefix(d.DevicePath, "/dev/target/") {
					devices++
				}
			}
			for _, v := range pod.Containers[0].VolumeMounts {
				if strings.HasPrefix(v.MountPath, "/target/") {
					mounts++
				}
			}
			if devices != c.devices || mounts != c.mounts {
				t.Errorf("the disk reaches the worker as %d devices and %d mounts; want %d and %d", devices, mounts, c.devices, c.mounts)
			}
			want := &corev1.Affinity{PodAntiAffinity: &corev1.PodAntiAffinity{
				PreferredDuringSchedulingIgnoredDuringExecution: []corev1.WeightedPodAffinityTerm{{
					Weight: 100,
					PodAffinityTerm: corev1.PodAffinityTerm{
						LabelSelector: &metav1.LabelSelector{MatchLabels: map[string]string{jobs.LabelRole: jobs.RoleCopy}},
						TopologyKey:   "kubernetes.io/hostname",
					},
				}},
			}}
			if !reflect.DeepEqual(pod.Affinity, want) {
				t.Errorf("the affinity is %+v; want %+v", pod.Affinity, want)
			}
			owner := metav1.GetControllerOf(j)
			if owner == nil || owner.Kind != "Migration" || owner.Name != migName || owner.UID != m.UID {
				t.Errorf("the Job is controlled by %+v; want the Migration %s (%s)", owner, migName, m.UID)
			}
		})
	}
}

// TestAJobThatCannotStartIsAnError: a start that creates no Job says why.
func TestAJobThatCannotStartIsAnError(t *testing.T) {
	refused := errors.New("the admission webhook refused the Job")
	for _, c := range []struct {
		name      string
		role      string
		namespace string
		create    error
		want      string
	}{
		{name: "a role the jobs package does not know", role: "nonsense", namespace: testNS, want: `renders no Job for the role "nonsense"`},
		{name: "a Migration of another namespace cannot control the Job", role: jobs.RoleCopy, namespace: "elsewhere", want: "cross-namespace owner references are disallowed"},
		{name: "the API server refuses the Job", role: jobs.RoleCopy, namespace: testNS, create: refused, want: refused.Error()},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := testScheme(t)
			cl := fake.NewClientBuilder().WithScheme(s).WithRESTMapper(testMapper(s)).WithInterceptorFuncs(interceptor.Funcs{
				Create: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
					if c.create != nil {
						return c.create
					}
					return cl.Create(ctx, obj, opts...)
				},
			}).Build()
			mig := &migrationv1alpha1.Migration{ObjectMeta: metav1.ObjectMeta{Namespace: c.namespace, Name: migName, UID: "uid-mig"}}
			created, err := bareController(cl).startJob(context.Background(), mig, c.role, "c0", onceInputs())
			if created || err == nil || !strings.Contains(err.Error(), c.want) {
				t.Errorf("the start gave created=%v err=%v; want false and an error with %q", created, err, c.want)
			}
			if got := jobsOf(t, cl); len(got) != 0 {
				t.Errorf("the Jobs are %q; want none", got)
			}
		})
	}
}

// versions are the resource versions of every Migration, by namespace/name.
func (h *harness) versions() map[string]string {
	h.t.Helper()
	list := &migrationv1alpha1.MigrationList{}
	if err := h.c.List(h.ctx, list); err != nil {
		h.t.Fatal(err)
	}
	v := map[string]string{}
	for _, m := range list.Items {
		v[m.Namespace+"/"+m.Name] = m.ResourceVersion
	}
	return v
}

// TestOnlyAnActiveMigrationOfTheNamespaceIsMoved: a Migration of another
// namespace, one that does not exist, one being deleted and one in a phase
// this reconciler does not move are all treated as unknown: nothing is
// written, started or announced and nothing is asked again.
func TestOnlyAnActiveMigrationOfTheNamespaceIsMoved(t *testing.T) {
	type row struct {
		name  string
		setup func(h *harness) types.NamespacedName
	}
	rows := []row{
		{name: "a Migration of another namespace", setup: func(h *harness) types.NamespacedName {
			h.create(&migrationv1alpha1.Migration{
				ObjectMeta: metav1.ObjectMeta{Namespace: "elsewhere", Name: migName},
				Spec:       migrationv1alpha1.MigrationSpec{Plan: planName},
			})
			return types.NamespacedName{Namespace: "elsewhere", Name: migName}
		}},
		{name: "a Migration that does not exist", setup: func(h *harness) types.NamespacedName {
			return types.NamespacedName{Namespace: testNS, Name: "missing"}
		}},
		{name: "a Migration being deleted", setup: func(h *harness) types.NamespacedName {
			m := h.migration(migName, func(m *migrationv1alpha1.Migration) { m.Finalizers = []string{"test.openova.io/hold"} })
			h.del(m)
			return types.NamespacedName{Namespace: testNS, Name: migName}
		}},
	}
	// A Landed Migration awaits its acceptance or its rollback and one
	// RollingBack is moved: neither is among these.
	for _, p := range []migrationv1alpha1.MigrationPhase{
		migrationv1alpha1.MigrationPhaseAccepted, migrationv1alpha1.MigrationPhaseRolledBack,
		migrationv1alpha1.MigrationPhaseFailed, migrationv1alpha1.MigrationPhaseCanceled,
	} {
		rows = append(rows, row{name: "a Migration " + string(p), setup: func(h *harness) types.NamespacedName {
			h.migration(migName, func(m *migrationv1alpha1.Migration) { m.Status.Phase = p })
			return types.NamespacedName{Namespace: testNS, Name: migName}
		}})
	}
	for _, c := range rows {
		t.Run(c.name, func(t *testing.T) {
			h := newHarness(t)
			h.install(newWorld())
			key := c.setup(h)
			before := h.versions()
			res, err := h.reconciler().Reconcile(h.ctx, ctrl.Request{NamespacedName: key})
			if err != nil || res != (ctrl.Result{}) {
				t.Errorf("the pass gave %+v, %v; want an empty result and no error", res, err)
			}
			if after := h.versions(); !maps.Equal(after, before) {
				t.Errorf("the Migrations changed from %v to %v; want none written", before, after)
			}
			if got := jobsOf(t, h.c); len(got) != 0 {
				t.Errorf("the Jobs are %q; want none", got)
			}
			if ws := h.workspace(landing.Name(migName, vmID, false)); ws != nil {
				t.Errorf("the Workspace %s was created; want none", ws.GetName())
			}
			if n := len(h.rec.Events); n != 0 {
				t.Errorf("%d events were announced; want none", n)
			}
		})
	}
}

// TestAPlanMapsToTheMigrationsThatRunIt: a plan maps to the Migrations of its
// own namespace that name it, and to nothing when they cannot be listed.
func TestAPlanMapsToTheMigrationsThatRunIt(t *testing.T) {
	h := newHarness(t)
	h.migration(migName, nil)
	h.migration("mig-2", nil)
	h.migration("mig-other", func(m *migrationv1alpha1.Migration) { m.Spec.Plan = "other" })
	h.create(&migrationv1alpha1.Migration{
		ObjectMeta: metav1.ObjectMeta{Namespace: "elsewhere", Name: "mig-elsewhere"},
		Spec:       migrationv1alpha1.MigrationSpec{Plan: planName},
	})
	keys := func(requests []reconcile.Request) []string {
		var got []string
		for _, r := range requests {
			got = append(got, r.String())
		}
		sort.Strings(got)
		return got
	}
	for _, c := range []struct {
		name string
		plan *migrationv1alpha1.MigrationPlan
		want []string
	}{
		{name: "the plan of the namespace", plan: &migrationv1alpha1.MigrationPlan{ObjectMeta: objMeta(planName)},
			want: []string{testNS + "/" + migName, testNS + "/mig-2"}},
		{name: "the plan of the same name in another namespace",
			plan: &migrationv1alpha1.MigrationPlan{ObjectMeta: metav1.ObjectMeta{Namespace: "elsewhere", Name: planName}},
			want: []string{"elsewhere/mig-elsewhere"}},
		{name: "a plan no Migration runs", plan: &migrationv1alpha1.MigrationPlan{ObjectMeta: objMeta("unused")}},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := keys(h.reconciler().migrationsOf(h.ctx, c.plan)); !slices.Equal(got, c.want) {
				t.Errorf("the plan maps to %q; want %q", got, c.want)
			}
		})
	}
	t.Run("a list that fails", func(t *testing.T) {
		r := h.reconciler()
		r.Client = fake.NewClientBuilder().WithScheme(testScheme(t)).WithInterceptorFuncs(interceptor.Funcs{
			List: func(context.Context, client.WithWatch, client.ObjectList, ...client.ListOption) error {
				return errors.New("the cache is not synced")
			},
		}).Build()
		if got := r.migrationsOf(h.ctx, &migrationv1alpha1.MigrationPlan{ObjectMeta: objMeta(planName)}); got != nil {
			t.Errorf("a failed list maps to %v; want nothing", got)
		}
	})
}

// wiringCache is the fake cache of controller-runtime behind a lock, so the
// test reads the informers the controller asked for without a data race.
type wiringCache struct {
	*informertest.FakeInformers
	mu sync.Mutex
}

func (c *wiringCache) GetInformer(ctx context.Context, obj client.Object, opts ...cache.InformerGetOption) (cache.Informer, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.FakeInformers.GetInformer(ctx, obj, opts...)
}

func (c *wiringCache) GetInformerForKind(ctx context.Context, gvk schema.GroupVersionKind, opts ...cache.InformerGetOption) (cache.Informer, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.FakeInformers.GetInformerForKind(ctx, gvk, opts...)
}

// kinds are the kinds the started controller watches, "group/Kind" each.
func (c *wiringCache) kinds() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	var kinds []string
	for gvk := range c.InformersByGVK {
		kinds = append(kinds, gvk.Group+"/"+gvk.Kind)
	}
	sort.Strings(kinds)
	return kinds
}

// informer is the fake informer of the kind of obj: an object added to it or
// updated on it reaches the event handlers the controller gave that kind.
func (c *wiringCache) informer(t *testing.T, obj client.Object) *controllertest.FakeInformer {
	t.Helper()
	c.mu.Lock()
	defer c.mu.Unlock()
	i, err := c.FakeInformerFor(context.Background(), obj)
	if err != nil {
		t.Fatal(err)
	}
	return i
}

// startedSink closes started when a controller logs that it starts its
// workers, which controller-runtime does only after every watch of the
// controller asked the cache for its informer.
type startedSink struct {
	once    *sync.Once
	started chan struct{}
}

func (s startedSink) Init(logr.RuntimeInfo)          {}
func (s startedSink) Enabled(int) bool               { return true }
func (s startedSink) Error(error, string, ...any)    {}
func (s startedSink) WithValues(...any) logr.LogSink { return s }
func (s startedSink) WithName(string) logr.LogSink   { return s }
func (s startedSink) Info(_ int, msg string, _ ...any) {
	if msg == "Starting workers" {
		s.once.Do(func() { close(s.started) })
	}
}

// wiringManager is a manager that is never reachable: its address is
// unroutable, it binds no port and it contacts no cluster; its cache is fc.
func wiringManager(t *testing.T, s *runtime.Scheme, fc *wiringCache, log logr.Logger) ctrl.Manager {
	t.Helper()
	skip := true
	mgr, err := ctrl.NewManager(&rest.Config{Host: "http://127.0.0.1:1"}, ctrl.Options{
		Scheme:                 s,
		Metrics:                metricsserver.Options{BindAddress: "0"},
		HealthProbeBindAddress: "0",
		Controller:             ctrlconfig.Controller{SkipNameValidation: &skip},
		Logger:                 log,
		NewCache:               func(*rest.Config, cache.Options) (cache.Cache, error) { return fc, nil },
		MapperProvider:         func(*rest.Config, *http.Client) (meta.RESTMapper, error) { return testMapper(s), nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	return mgr
}

// reconciledUntil are the Migrations reconciled before the Migration last,
// sorted. The timeout only fails a test that would otherwise hang.
func reconciledUntil(t *testing.T, reconciled <-chan string, last string) []string {
	t.Helper()
	var got []string
	timeout := time.After(10 * time.Second)
	for {
		select {
		case key := <-reconciled:
			if key == last {
				sort.Strings(got)
				return got
			}
			got = append(got, key)
		case <-timeout:
			t.Fatalf("%s was not reconciled within 10s; reconciled before it: %q", last, got)
			return nil
		}
	}
}

// controlledBy is o named name in the namespace, controlled by the object
// kind/mig of the migration group.
func controlledBy(o client.Object, name, kind string) client.Object {
	yes := true
	o.SetNamespace(testNS)
	o.SetName(name)
	o.SetOwnerReferences([]metav1.OwnerReference{{
		APIVersion: migrationv1alpha1.GroupVersion.String(), Kind: kind, Name: migName, UID: "uid-mig", Controller: &yes,
	}})
	return o
}

// changedAt is the Migration with a new label at generation gen.
func changedAt(m *migrationv1alpha1.Migration, gen int64) *migrationv1alpha1.Migration {
	c := m.DeepCopy()
	c.Labels = map[string]string{"changed": fmt.Sprint(gen)}
	c.Generation = gen
	return c
}

// TestTheControllerWatchesWhatMovesAMigration sets the controller up alone on
// a manager with a fake cache and no cluster. It is refused without an API
// reader, an event recorder or a valid configuration. Started, it watches the
// Migrations, their plans and the Jobs, claims and Workspaces they control;
// events pushed through the fake informers reach Reconcile as the Migrations
// they concern, and a Migration changed at its generation does not.
func TestTheControllerWatchesWhatMovesAMigration(t *testing.T) {
	s := testScheme(t)
	mig := &migrationv1alpha1.Migration{
		ObjectMeta: metav1.ObjectMeta{Namespace: testNS, Name: migName, UID: "uid-mig", Generation: 1},
		Spec:       migrationv1alpha1.MigrationSpec{Plan: planName},
	}
	// The reconciler's client hands each Migration it is asked for to the test
	// and answers that it is gone, so the pass ends.
	reconciled := make(chan string, 64)
	cl := fake.NewClientBuilder().WithScheme(s).WithRESTMapper(testMapper(s)).WithObjects(
		mig.DeepCopy(),
		&migrationv1alpha1.Migration{ObjectMeta: metav1.ObjectMeta{Namespace: testNS, Name: "mig-other"}, Spec: migrationv1alpha1.MigrationSpec{Plan: "other"}},
		&migrationv1alpha1.Migration{ObjectMeta: metav1.ObjectMeta{Namespace: "elsewhere", Name: migName}, Spec: migrationv1alpha1.MigrationSpec{Plan: planName}},
	).WithInterceptorFuncs(interceptor.Funcs{
		Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if _, ok := obj.(*migrationv1alpha1.Migration); ok {
				reconciled <- key.String()
				return apierrors.NewNotFound(schema.GroupResource{}, key.Name)
			}
			return cl.Get(ctx, key, obj, opts...)
		},
	}).Build()
	controller := func(mutate func(*MigrationReconciler)) *MigrationReconciler {
		r := &MigrationReconciler{Client: cl, Reader: cl, Recorder: record.NewFakeRecorder(8), Config: validConfig(), Now: func() time.Time { return t0 }}
		if mutate != nil {
			mutate(r)
		}
		return r
	}

	invalid := validConfig()
	invalid.WorkerImage = ""
	notValid := invalid.validate()
	if notValid == nil {
		t.Fatal("a configuration without a worker image is valid")
	}
	for _, c := range []struct {
		name   string
		mutate func(*MigrationReconciler)
		want   string
	}{
		{name: "without an API reader", mutate: func(r *MigrationReconciler) { r.Reader = nil }, want: "no API reader or event recorder"},
		{name: "without an event recorder", mutate: func(r *MigrationReconciler) { r.Recorder = nil }, want: "no API reader or event recorder"},
		{name: "with a configuration that is not valid", mutate: func(r *MigrationReconciler) { r.Config = invalid }, want: notValid.Error()},
	} {
		s := &wiringCache{FakeInformers: &informertest.FakeInformers{Scheme: s}}
		if err := controller(c.mutate).SetupWithManager(wiringManager(t, testScheme(t), s, logr.Discard())); err == nil || err.Error() != c.want {
			t.Errorf("a controller %s was set up with %v; want it refused with %q", c.name, err, c.want)
		}
	}

	fc := &wiringCache{FakeInformers: &informertest.FakeInformers{Scheme: s}}
	sink := startedSink{once: &sync.Once{}, started: make(chan struct{})}
	mgr := wiringManager(t, s, fc, logr.New(sink))
	if err := controller(nil).SetupWithManager(mgr); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	var stopErr error
	stopped := make(chan struct{})
	go func() {
		stopErr = mgr.Start(ctx)
		close(stopped)
	}()
	t.Cleanup(func() {
		cancel()
		<-stopped
		if stopErr != nil {
			t.Errorf("the manager stopped with %v", stopErr)
		}
	})
	select {
	case <-sink.started:
	case <-stopped:
		t.Fatalf("the manager stopped before the controller started: %v", stopErr)
	}
	kinds := []string{
		"/PersistentVolumeClaim", "/Pod", "batch/Job", "migration.openova.io/Migration", "migration.openova.io/MigrationPlan",
		"migration.openova.io/MigrationWave", landing.GVK.Group + "/" + landing.GVK.Kind,
	}
	sort.Strings(kinds)
	if got := fc.kinds(); !slices.Equal(got, kinds) {
		t.Errorf("the started controller watches %q; want %q", got, kinds)
	}

	moved := []string{testNS + "/" + migName}
	for i, ev := range []struct {
		name     string
		old, obj client.Object
		want     []string
	}{
		{name: "the plan the Migration runs", obj: &migrationv1alpha1.MigrationPlan{ObjectMeta: objMeta(planName)}, want: moved},
		{name: "a plan no Migration runs", obj: &migrationv1alpha1.MigrationPlan{ObjectMeta: objMeta("unused")}},
		{name: "a Job the Migration controls", obj: controlledBy(&batchv1.Job{}, "job", "Migration"), want: moved},
		{name: "a claim the Migration controls", obj: controlledBy(&corev1.PersistentVolumeClaim{}, "claim", "Migration"), want: moved},
		{name: "a Workspace the Migration controls", obj: controlledBy(newWorkspace(), "ws", "Migration"), want: moved},
		{name: "a Job a plan of the same name controls", obj: controlledBy(&batchv1.Job{}, "plan-job", "MigrationPlan")},
		{name: "a pod of a Job the Migration started", obj: &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
			Namespace: testNS, Name: "job-pod", Labels: map[string]string{jobs.LabelMigration: migName},
		}}, want: moved},
		{name: "a pod of no Migration", obj: &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: testNS, Name: "other-pod"}}},
		{name: "the Migration changed at its generation", old: mig, obj: changedAt(mig, 1)},
		{name: "the Migration at a new generation", old: mig, obj: changedAt(mig, 2), want: moved},
	} {
		if ev.old == nil {
			fc.informer(t, ev.obj).Add(ev.obj)
		} else {
			fc.informer(t, ev.obj).Update(ev.old, ev.obj)
		}
		flush := &migrationv1alpha1.Migration{ObjectMeta: metav1.ObjectMeta{Namespace: testNS, Name: fmt.Sprintf("flush-%d", i), Generation: 1}}
		fc.informer(t, flush).Add(flush)
		if got := reconciledUntil(t, reconciled, client.ObjectKeyFromObject(flush).String()); !slices.Equal(got, ev.want) {
			t.Errorf("%s: reconciled %q; want %q", ev.name, got, ev.want)
		}
	}
}

// A Migration that failed records when it failed once: a later pass over it
// keeps that time.
func TestAFailedMigrationKeepsTheTimeItFailed(t *testing.T) {
	earlier := metav1.NewTime(t0)
	later := metav1.NewTime(t0.Add(time.Hour))
	for _, tc := range []struct {
		name string
		was  *metav1.Time
		want metav1.Time
	}{
		{"the first pass that sees a failed machine", nil, later},
		{"a later pass", &earlier, earlier},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := &pass{mig: &migrationv1alpha1.Migration{Status: migrationv1alpha1.MigrationStatus{
				CompletedAt: tc.was,
				VMs:         []migrationv1alpha1.MachineStatus{{ID: vmID, Phase: migrationv1alpha1.MachinePhaseFailed}},
			}}, now: later}
			p.conclude()
			st := p.mig.Status
			if st.Phase != migrationv1alpha1.MigrationPhaseFailed {
				t.Fatalf("the Migration is %s; want Failed", st.Phase)
			}
			if st.CompletedAt == nil || !st.CompletedAt.Equal(&tc.want) {
				t.Errorf("the Migration completed at %v; want %v", st.CompletedAt, tc.want)
			}
		})
	}
}
