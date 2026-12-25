package migration

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	migrationv1alpha1 "github.com/openova-io/openova/products/vm-migration/api/v1alpha1"
	"github.com/openova-io/openova/products/vm-migration/internal/jobs"
	"github.com/openova-io/openova/products/vm-migration/internal/landing"
	"github.com/openova-io/openova/products/vm-migration/internal/landing/landingtest"
	"github.com/openova-io/openova/products/vm-migration/internal/result"
)

const (
	testNS    = "vm-migration"
	migName   = "mig"
	planName  = "plan"
	provName  = "vc"
	netName   = "net"
	storeName = "store"
	vmID      = "vm-1"
	rootKey   = int32(2000)
	dataKey   = int32(2001)
	testImage = "ubuntu-22"
	workerImg = "registry.example/vmcopy:1"
	interval  = 10 * time.Minute

	ready   = string(migrationv1alpha1.ConditionReady)
	lagging = string(migrationv1alpha1.ConditionSyncLagging)

	unreachable = "SourceUnreachable: the host did not answer"
)

// t0 is the time every test starts at; the clock moves only when a test
// moves it.
var t0 = time.Date(2026, time.December, 1, 9, 0, 0, 0, time.UTC)

func testScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	s := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	if err := migrationv1alpha1.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	return s
}

func testMapper(s *runtime.Scheme) meta.RESTMapper {
	m := meta.NewDefaultRESTMapper(nil)
	for gvk := range s.AllKnownTypes() {
		m.Add(gvk, meta.RESTScopeNamespace)
	}
	m.Add(corev1.SchemeGroupVersion.WithKind("PersistentVolume"), meta.RESTScopeRoot)
	m.Add(landing.GVK, meta.RESTScopeNamespace)
	return m
}

func objMeta(name string) metav1.ObjectMeta {
	return metav1.ObjectMeta{Namespace: testNS, Name: name}
}

func newWorkspace() *unstructured.Unstructured {
	ws := &unstructured.Unstructured{}
	ws.SetGroupVersionKind(landing.GVK)
	return ws
}

func catalogue() map[string]landing.MachineImage {
	return map[string]landing.MachineImage{testImage: {
		Refs: map[string]string{"native": "img-1"}, OSFamily: "linux", OSVersion: "22.04", Arch: "x86_64", DefaultUser: "ubuntu",
	}}
}

func validConfig() Config {
	return Config{
		Namespace:        testNS,
		WorkerImage:      workerImg,
		WorkerPool:       "migration-pool",
		DeadlineSeconds:  7200,
		ModuleSource:     "git::https://git.example/landing.git",
		VolumeMode:       corev1.PersistentVolumeBlock,
		SecurityGroupIDs: []string{"sg-1"},
		Image:            testImage,
		MachineImages:    catalogue(),
		FixedAddress:     true,
	}
}

// world is the plan of one warm machine with two disks, its provider and
// both maps.
type world struct {
	provider *migrationv1alpha1.SourceProvider
	plan     *migrationv1alpha1.MigrationPlan
	networks *migrationv1alpha1.NetworkMap
	storage  *migrationv1alpha1.StorageMap
}

func newWorld() *world {
	return &world{
		provider: &migrationv1alpha1.SourceProvider{
			ObjectMeta: objMeta(provName),
			Spec: migrationv1alpha1.SourceProviderSpec{
				Type: migrationv1alpha1.SourceProviderTypeVSphere, URL: "https://vc.example", Thumbprint: "AA:BB",
			},
		},
		plan: &migrationv1alpha1.MigrationPlan{
			ObjectMeta: objMeta(planName),
			Spec: migrationv1alpha1.MigrationPlanSpec{
				Provider: provName,
				Target:   migrationv1alpha1.PlanTarget{Region: "region-a", Zone: "zone-a", Organization: "acme"},
				Map:      migrationv1alpha1.PlanMaps{Network: netName, Storage: storeName},
				Type:     migrationv1alpha1.MigrationTypeWarm,
				Warm:     &migrationv1alpha1.WarmSettings{PrecopyIntervalMinutes: 10},
				VMs:      []migrationv1alpha1.PlanVM{{ID: vmID, Name: "web", Flavor: "s6.large.2"}},
			},
			Status: migrationv1alpha1.MigrationPlanStatus{
				Conditions: []metav1.Condition{{
					Type: ready, Status: metav1.ConditionTrue, Reason: "Validated", ObservedGeneration: 1,
					LastTransitionTime: metav1.NewTime(t0),
				}},
				VMs: []migrationv1alpha1.PlanVMStatus{{
					ID: vmID, Name: "web",
					Disks: []migrationv1alpha1.SourceDisk{
						{Key: dataKey, File: "[ds] web/web_1.vmdk", CapacityBytes: 10*gib + 1, DatastoreID: "ds-1"},
						{Key: rootKey, File: "[ds] web/web.vmdk", CapacityBytes: 20 * gib, DatastoreID: "ds-1"},
					},
					NICs: []migrationv1alpha1.SourceNIC{{MAC: "00:50:56:00:00:01", NetworkID: "net-1", Connected: true, IP: "10.0.0.5", Prefix: 24}},
				}},
			},
		},
		networks: &migrationv1alpha1.NetworkMap{
			ObjectMeta: objMeta(netName),
			Spec:       migrationv1alpha1.NetworkMapSpec{Provider: provName},
			Status: migrationv1alpha1.NetworkMapStatus{
				Resolved: []migrationv1alpha1.ResolvedNetwork{{SourceID: "net-1", SubnetID: "subnet-1"}},
			},
		},
		storage: &migrationv1alpha1.StorageMap{
			ObjectMeta: objMeta(storeName),
			Spec: migrationv1alpha1.StorageMapSpec{Provider: provName, Map: []migrationv1alpha1.StorageMapEntry{{
				Source:      migrationv1alpha1.MapSource{ID: "ds-1"},
				Destination: migrationv1alpha1.StorageDestination{StorageClass: "fast"},
			}}},
		},
	}
}

func cold(w *world) {
	w.plan.Spec.Type = migrationv1alpha1.MigrationTypeCold
	w.plan.Spec.Warm = nil
}

func twoMachines(w *world) {
	w.plan.Spec.VMs = append(w.plan.Spec.VMs, migrationv1alpha1.PlanVM{ID: "vm-2", Name: "db", Flavor: "s6.large.2"})
	facts := *w.plan.Status.VMs[0].DeepCopy()
	facts.ID, facts.Name = "vm-2", "db"
	w.plan.Status.VMs = append(w.plan.Status.VMs, facts)
}

func imagePlan(images int) func(*world) {
	return func(w *world) {
		w.provider.Spec.Type = migrationv1alpha1.SourceProviderTypeImage
		w.plan.Spec.VMs[0].Disks = nil
		for i := 0; i < images; i++ {
			w.plan.Spec.VMs[0].Disks = append(w.plan.Spec.VMs[0].Disks, migrationv1alpha1.PlanDisk{
				URL: fmt.Sprintf("https://images.example/web-%d.qcow2", i), SHA256: fmt.Sprintf("%064d", i),
			})
		}
	}
}

func rehearse(m *migrationv1alpha1.Migration) { m.Spec.Rehearsal = true }

// harness is a fake API server with an injected clock. It stamps what the
// API server stamps on a create (uid, creation time, generation) and can
// refuse the next status writes of a Migration, the next creates of a Job
// or the n-th next patch of a claim (the ledger), as a controller cut off
// between two writes.
type harness struct {
	t          *testing.T
	ctx        context.Context
	c          client.WithWatch
	now        time.Time
	rec        *record.FakeRecorder
	cfg        Config
	uids       int
	failStatus int
	failCreate int
	cutPatch   int
	// jobDeletes is the propagation policy of each delete of a Job, by name.
	jobDeletes map[string][]metav1.DeletionPropagation
}

var errCut = errors.New("the connection to the API server was cut")

// delete records the propagation policy a Job is deleted with; the fake API
// server has no garbage collector to honor it.
func (h *harness) delete(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
	if _, ok := obj.(*batchv1.Job); ok {
		o := &client.DeleteOptions{}
		o.ApplyOptions(opts)
		var policy metav1.DeletionPropagation
		if o.PropagationPolicy != nil {
			policy = *o.PropagationPolicy
		}
		if h.jobDeletes == nil {
			h.jobDeletes = map[string][]metav1.DeletionPropagation{}
		}
		h.jobDeletes[obj.GetName()] = append(h.jobDeletes[obj.GetName()], policy)
	}
	return cl.Delete(ctx, obj, opts...)
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	h := &harness{t: t, ctx: context.Background(), now: t0, rec: record.NewFakeRecorder(64), cfg: validConfig()}
	s := testScheme(t)
	h.c = fake.NewClientBuilder().WithScheme(s).WithRESTMapper(testMapper(s)).
		WithStatusSubresource(newWorkspace(), &migrationv1alpha1.Migration{}).
		WithInterceptorFuncs(interceptor.Funcs{Create: h.stamp, Patch: h.patch, Delete: h.delete, SubResourceUpdate: h.statusUpdate}).
		Build()
	return h
}

func (h *harness) patch(ctx context.Context, cl client.WithWatch, obj client.Object, p client.Patch, opts ...client.PatchOption) error {
	if _, ok := obj.(*corev1.PersistentVolumeClaim); ok && h.cutPatch > 0 {
		h.cutPatch--
		if h.cutPatch == 0 {
			return errCut
		}
	}
	return cl.Patch(ctx, obj, p, opts...)
}

func (h *harness) stamp(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
	if _, ok := obj.(*batchv1.Job); ok && h.failCreate > 0 {
		h.failCreate--
		return errCut
	}
	if obj.GetUID() == "" {
		h.uids++
		obj.SetUID(types.UID(fmt.Sprintf("uid-%d", h.uids)))
	}
	if created := obj.GetCreationTimestamp(); created.IsZero() {
		obj.SetCreationTimestamp(metav1.NewTime(h.now))
	}
	if obj.GetGeneration() == 0 {
		obj.SetGeneration(1)
	}
	return cl.Create(ctx, obj, opts...)
}

func (h *harness) statusUpdate(ctx context.Context, cl client.Client, sub string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
	if _, ok := obj.(*migrationv1alpha1.Migration); ok && h.failStatus > 0 {
		h.failStatus--
		return errCut
	}
	return cl.SubResource(sub).Update(ctx, obj, opts...)
}

func (h *harness) create(objs ...client.Object) {
	h.t.Helper()
	for _, o := range objs {
		if err := h.c.Create(h.ctx, o); err != nil {
			h.t.Fatalf("create %T %s: %v", o, o.GetName(), err)
		}
	}
}

func (h *harness) update(o client.Object) {
	h.t.Helper()
	if err := h.c.Update(h.ctx, o); err != nil {
		h.t.Fatalf("update %T %s: %v", o, o.GetName(), err)
	}
}

// status writes the status of an object; the fake client keeps the status of
// the in-tree kinds (Job, claim) apart from their spec.
func (h *harness) status(o client.Object) {
	h.t.Helper()
	if err := h.c.Status().Update(h.ctx, o); err != nil {
		h.t.Fatalf("update the status of %T %s: %v", o, o.GetName(), err)
	}
}

func (h *harness) del(o client.Object) {
	h.t.Helper()
	if err := h.c.Delete(h.ctx, o); err != nil {
		h.t.Fatalf("delete %T %s: %v", o, o.GetName(), err)
	}
}

func (h *harness) install(w *world) {
	h.t.Helper()
	if w.provider != nil {
		h.create(w.provider)
	}
	if w.plan != nil {
		h.create(w.plan)
	}
	if w.networks != nil {
		h.create(w.networks)
	}
	if w.storage != nil {
		h.create(w.storage)
	}
}

// put creates a Migration with the status it carries.
func (h *harness) put(m *migrationv1alpha1.Migration) *migrationv1alpha1.Migration {
	h.t.Helper()
	status := m.Status.DeepCopy()
	h.create(m)
	if len(status.VMs) > 0 || status.Phase != "" {
		m.Status = *status
		if err := h.c.Status().Update(h.ctx, m); err != nil {
			h.t.Fatal(err)
		}
	}
	return m
}

func (h *harness) migration(name string, mutate func(*migrationv1alpha1.Migration)) *migrationv1alpha1.Migration {
	h.t.Helper()
	m := &migrationv1alpha1.Migration{ObjectMeta: objMeta(name), Spec: migrationv1alpha1.MigrationSpec{Plan: planName}}
	if mutate != nil {
		mutate(m)
	}
	return h.put(m)
}

// reconciler is a new controller each time: every pass is a restart.
func (h *harness) reconciler() *MigrationReconciler {
	return &MigrationReconciler{Client: h.c, Reader: h.c, Recorder: h.rec, Config: h.cfg, Now: func() time.Time { return h.now }}
}

func (h *harness) reconcileErr(name string) (ctrl.Result, error) {
	return h.reconciler().Reconcile(h.ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: testNS, Name: name}})
}

func (h *harness) reconcile(name string) ctrl.Result {
	h.t.Helper()
	res, err := h.reconcileErr(name)
	if err != nil {
		h.t.Fatalf("reconcile %s: %v", name, err)
	}
	return res
}

func (h *harness) get(name string) *migrationv1alpha1.Migration {
	h.t.Helper()
	m := &migrationv1alpha1.Migration{}
	if err := h.c.Get(h.ctx, client.ObjectKey{Namespace: testNS, Name: name}, m); err != nil {
		h.t.Fatal(err)
	}
	return m
}

func (h *harness) machine(name, id string) migrationv1alpha1.MachineStatus {
	h.t.Helper()
	for _, m := range h.get(name).Status.VMs {
		if m.ID == id {
			return m
		}
	}
	h.t.Fatalf("the Migration %s holds no machine %s", name, id)
	return migrationv1alpha1.MachineStatus{}
}

func (h *harness) machineIDs(name string) []string {
	var ids []string
	for _, m := range h.get(name).Status.VMs {
		ids = append(ids, m.ID)
	}
	return ids
}

func (h *harness) condition(name, kind string) *metav1.Condition {
	return meta.FindStatusCondition(h.get(name).Status.Conditions, kind)
}

func wantCondition(t *testing.T, c *metav1.Condition, status metav1.ConditionStatus, reason, message string) {
	t.Helper()
	if c == nil {
		t.Errorf("the condition is missing; want %s %s %q", status, reason, message)
		return
	}
	if c.Status != status || c.Reason != reason || c.Message != message {
		t.Errorf("the condition %s is %s %s %q; want %s %s %q", c.Type, c.Status, c.Reason, c.Message, status, reason, message)
	}
}

func (h *harness) workspace(name string) *unstructured.Unstructured {
	h.t.Helper()
	ws := newWorkspace()
	err := h.c.Get(h.ctx, client.ObjectKey{Namespace: testNS, Name: name}, ws)
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		h.t.Fatal(err)
	}
	return ws
}

func (h *harness) wsName(mig string) string {
	return landing.Name(mig, vmID, h.get(mig).Spec.Rehearsal)
}

// apply plays the provider of the landing module on the machine's Workspace:
// it applies it, or fails it with the message.
func (h *harness) apply(mig, failure string) {
	h.t.Helper()
	name := h.wsName(mig)
	p := &landingtest.Provider{Client: h.c}
	if failure != "" {
		p.Fail = map[string]string{name: failure}
	}
	if err := p.Reconcile(h.ctx, types.NamespacedName{Namespace: testNS, Name: name}); err != nil {
		h.t.Fatal(err)
	}
}

func wsVar(ws *unstructured.Unstructured, key string) string {
	list, _, _ := unstructured.NestedSlice(ws.Object, "spec", "forProvider", "vars")
	for _, item := range list {
		if v, ok := item.(map[string]interface{}); ok && v["key"] == key {
			if s, ok := v["value"].(string); ok {
				return s
			}
			return fmt.Sprint(v["value"])
		}
	}
	return ""
}

func (h *harness) jobName(mig, step string) string { return jobs.JobName(mig+"/"+vmID, step) }

func (h *harness) job(mig, step string) *batchv1.Job {
	h.t.Helper()
	j := &batchv1.Job{}
	err := h.c.Get(h.ctx, client.ObjectKey{Namespace: testNS, Name: h.jobName(mig, step)}, j)
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		h.t.Fatal(err)
	}
	return j
}

func (h *harness) jobNames() []string {
	h.t.Helper()
	list := &batchv1.JobList{}
	if err := h.c.List(h.ctx, list, client.InNamespace(testNS)); err != nil {
		h.t.Fatal(err)
	}
	var names []string
	for _, j := range list.Items {
		names = append(names, j.Name)
	}
	sort.Strings(names)
	return names
}

// wantJobs says the Jobs of the namespace are exactly the steps of the
// machine of mig.
func (h *harness) wantJobs(mig string, steps ...string) {
	h.t.Helper()
	var want []string
	for _, s := range steps {
		want = append(want, h.jobName(mig, s))
	}
	sort.Strings(want)
	if got := h.jobNames(); !slices.Equal(got, want) {
		h.t.Errorf("the Jobs are %q; want %q (the steps %q)", got, want, steps)
	}
}

func workerArgs(t *testing.T, j *batchv1.Job) []string {
	t.Helper()
	for _, c := range j.Spec.Template.Spec.Containers {
		if c.Name == jobs.Container {
			return c.Args
		}
	}
	t.Fatalf("the Job %s has no %s container", j.Name, jobs.Container)
	return nil
}

func encoded(t *testing.T, r result.Result) string {
	t.Helper()
	raw, err := result.Encode(r)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// finish ends the Job of the step: its pod reports res (nil: no pod), and
// the Job completes or fails.
func (h *harness) finish(mig, step string, res *result.Result, complete bool) {
	h.t.Helper()
	j := h.job(mig, step)
	if j == nil {
		h.t.Fatalf("the Job of the step %s is not there; the Jobs are %q", step, h.jobNames())
	}
	kind, phase := batchv1.JobComplete, corev1.PodSucceeded
	if !complete {
		kind, phase = batchv1.JobFailed, corev1.PodFailed
	}
	if res != nil {
		h.create(&corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Namespace: testNS, Name: j.Name + "-" + string(j.UID), Labels: map[string]string{
				"batch.kubernetes.io/job-name":       j.Name,
				"batch.kubernetes.io/controller-uid": string(j.UID),
			}},
			Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: jobs.Container, Image: workerImg}}},
			Status: corev1.PodStatus{Phase: phase, ContainerStatuses: []corev1.ContainerStatus{{
				Name:  jobs.Container,
				State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{Message: encoded(h.t, *res)}},
			}}},
		})
	}
	j.Status.Conditions = append(j.Status.Conditions, batchv1.JobCondition{Type: kind, Status: corev1.ConditionTrue})
	h.status(j)
}

func copied(cycle int, root, data string) *result.Result {
	removed := true
	return &result.Result{
		Command: "sync", VM: vmID, Cycle: &cycle, OK: true, SnapshotRemoved: &removed,
		Disks: []result.Disk{
			{Key: rootKey, ChangeID: root, BytesCopied: 1000},
			{Key: dataKey, ChangeID: data, BytesCopied: 500},
		},
	}
}

func notCopied(cycle int) *result.Result {
	removed := true
	return &result.Result{
		Command: "sync", VM: vmID, Cycle: &cycle, SnapshotRemoved: &removed,
		Error: result.Fail("SourceUnreachable", "the host did not answer"),
	}
}

func (h *harness) claimName(mig string, key int32) string { return jobs.ClaimName(mig+"/"+vmID, key) }

func (h *harness) claim(mig string, key int32) *corev1.PersistentVolumeClaim {
	h.t.Helper()
	pvc := &corev1.PersistentVolumeClaim{}
	err := h.c.Get(h.ctx, client.ObjectKey{Namespace: testNS, Name: h.claimName(mig, key)}, pvc)
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		h.t.Fatal(err)
	}
	return pvc
}

func (h *harness) ledger(mig string) *ledger {
	h.t.Helper()
	pvc := h.claim(mig, rootKey)
	if pvc == nil {
		h.t.Fatal("the root claim that holds the ledger is not there")
	}
	l, err := readLedger(pvc)
	if err != nil {
		h.t.Fatal(err)
	}
	return l
}

// warnings drains the recorded events and counts the SnapshotLeftBehind
// warnings.
func (h *harness) warnings() int {
	n := 0
	for {
		select {
		case e := <-h.rec.Events:
			if strings.HasPrefix(e, corev1.EventTypeWarning+" SnapshotLeftBehind ") {
				n++
			}
		default:
			return n
		}
	}
}

// copying lands the machine of a warm plan and starts its first copy.
func (h *harness) copying(mig string) {
	h.t.Helper()
	h.reconcile(mig)
	h.apply(mig, "")
	h.reconcile(mig)
	if m := h.machine(mig, vmID); m.Phase != migrationv1alpha1.MachinePhaseInitialCopy || h.job(mig, "c0") == nil {
		h.t.Fatalf("the machine is %s with %+v and the Jobs are %q; want its first copy running", m.Phase, m.Error, h.jobNames())
	}
}

// syncing runs the first copy to a good end a minute after it started.
func (h *harness) syncing(mig string) {
	h.t.Helper()
	h.copying(mig)
	h.now = h.now.Add(time.Minute)
	h.finish(mig, "c0", copied(0, "cid-root-0", "cid-data-0"), true)
	h.reconcile(mig)
	if m := h.machine(mig, vmID); m.Phase != migrationv1alpha1.MachinePhaseSyncing {
		h.t.Fatalf("the machine is %s with %+v; want Syncing", m.Phase, m.Error)
	}
}

// settle ends the cycle in hand and lets the controller start the next one,
// moving the clock by the interval when the machine synchronises.
func (h *harness) settle(mig string, cycle int, ok bool) {
	h.t.Helper()
	step := cycleStep(cycle)
	if ok {
		h.finish(mig, step, copied(cycle, fmt.Sprintf("cid-root-%d", cycle), fmt.Sprintf("cid-data-%d", cycle)), true)
	} else {
		h.finish(mig, step, notCopied(cycle), false)
	}
	h.reconcile(mig)
	if h.machine(mig, vmID).Phase == migrationv1alpha1.MachinePhaseSyncing && h.job(mig, cycleStep(cycle+1)) == nil {
		h.now = h.now.Add(interval)
		h.reconcile(mig)
	}
}

// engineAddress is the address the local pack's network gives a server.
const engineAddress = "172.18.0.7"

// packVarFiles are the variable files of the local pack's document
// provider-values-vm-migration: three ConfigMaps of InfraNamespace.
var packVarFiles = []string{"infrastructure-facts", "sovereign-base-inputs", "machine-access"}

// localPack configures the reconciler as the local pack does (landing.
// fixedAddress false, its three variable files), writes those files in
// InfraNamespace and returns the provider that plays the pack's module.
func (h *harness) localPack() *landingtest.Provider {
	h.t.Helper()
	h.cfg.FixedAddress = false
	keys := []string{"facts.auto.tfvars.json", "inputs.auto.tfvars.json", "access.auto.tfvars.json"}
	for i, name := range packVarFiles {
		h.cfg.VarFiles = append(h.cfg.VarFiles, []byte(fmt.Sprintf(
			`{"source":"ConfigMapKey","format":"JSON","configMapKeyRef":{"name":%q,"key":%q}}`, name, keys[i])))
		h.create(&corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Namespace: InfraNamespace, Name: name},
			Data:       map[string]string{keys[i]: fmt.Sprintf(`{"from":%q}`, name)},
		})
	}
	return &landingtest.Provider{Client: h.c, AssignedAddress: engineAddress}
}

// applyWith reconciles the machine's Workspace once with the provider p.
func (h *harness) applyWith(p *landingtest.Provider, mig string) {
	h.t.Helper()
	if err := p.Reconcile(h.ctx, types.NamespacedName{Namespace: testNS, Name: h.wsName(mig)}); err != nil {
		h.t.Fatal(err)
	}
}

// bindHostPath binds both claims of the machine to host-path volumes, as
// the local-path storage of the local pack does: no CSI driver.
func (h *harness) bindHostPath(mig string) {
	h.t.Helper()
	for _, key := range []int32{rootKey, dataKey} {
		pv := &corev1.PersistentVolume{
			ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("pvc-local-%d", key)},
			Spec: corev1.PersistentVolumeSpec{PersistentVolumeSource: corev1.PersistentVolumeSource{
				HostPath: &corev1.HostPathVolumeSource{Path: fmt.Sprintf("/opt/local-path-provisioner/pvc-local-%d", key)},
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

// configMap is the ConfigMap name of namespace ns, or nil.
func (h *harness) configMap(ns, name string) *corev1.ConfigMap {
	h.t.Helper()
	cm := &corev1.ConfigMap{}
	err := h.c.Get(h.ctx, client.ObjectKey{Namespace: ns, Name: name}, cm)
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		h.t.Fatal(err)
	}
	return cm
}
