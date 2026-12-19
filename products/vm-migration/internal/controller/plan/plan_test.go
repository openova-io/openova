package plan

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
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
	kubefake "k8s.io/client-go/kubernetes/fake"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	clienttesting "k8s.io/client-go/testing"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/cache/informertest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/apiutil"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	ctrlconfig "sigs.k8s.io/controller-runtime/pkg/config"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllertest"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	migrationv1alpha1 "github.com/openova-io/openova/products/vm-migration/api/v1alpha1"
	"github.com/openova-io/openova/products/vm-migration/internal/jobs"
	"github.com/openova-io/openova/products/vm-migration/internal/reader"
	"github.com/openova-io/openova/products/vm-migration/internal/source"
	"github.com/openova-io/openova/products/vm-migration/internal/validate"
)

const (
	testNS     = "vm-migration-system"
	testURL    = "https://vc.example.test/sdk"
	testThumb  = "AA:BB:CC:DD:EE:FF:00:11:22:33:44:55:66:77:88:99:AA:BB:CC:DD"
	testWorker = "registry.example.test/vm-migration/vmcopy@sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
)

var t0 = time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)

// describeResult is a describe result that counted asked and found machines.
func describeResult(asked, found int) string {
	return fmt.Sprintf(`{"schema":"openova.io/vmcopy-result/v1","command":"describe","ok":true,"seconds":0.8,"disks":[],"data":{"asked":%d,"found":%d}}`, asked, found)
}

const failResult = `{"schema":"openova.io/vmcopy-result/v1","command":"describe","ok":false,"seconds":0.4,"disks":[],"error":{"reason":"SourceUnreachable","message":"dial refused"}}`

// fakeLogs answers every log read with log or err and records the reads.
type fakeLogs struct {
	log   []byte
	err   error
	reads []string
}

func (l *fakeLogs) Log(_ context.Context, namespace, pod, container string) ([]byte, error) {
	l.reads = append(l.reads, namespace+"/"+pod+"/"+container)
	return l.log, l.err
}

type env struct {
	t         *testing.T
	c         client.Client
	r         *MigrationPlanReconciler
	logs      *fakeLogs
	now       time.Time
	uids      int
	writes    []string
	recording bool
	// get and list, when set, answer a Get and a List before the fake client.
	get  func(obj client.Object) error
	list func(list client.ObjectList) error
}

func newEnv(t *testing.T, objs ...client.Object) *env {
	t.Helper()
	s := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	if err := migrationv1alpha1.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	e := &env{t: t, now: t0, logs: &fakeLogs{}}
	record := func(verb string, obj client.Object) {
		if e.recording {
			e.writes = append(e.writes, verb+" "+reflect.TypeOf(obj).Elem().Name())
		}
	}
	b := fake.NewClientBuilder().WithScheme(s).WithObjects(objs...).
		WithStatusSubresource(&migrationv1alpha1.MigrationPlan{}, &batchv1.Job{}, &corev1.Pod{})
	for _, ix := range indexes {
		b = b.WithIndex(&migrationv1alpha1.MigrationPlan{}, ix.field, index(ix.value))
	}
	e.c = b.WithInterceptorFuncs(interceptor.Funcs{
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			record("create", obj)
			if obj.GetUID() == "" {
				e.uids++
				obj.SetUID(types.UID(fmt.Sprintf("uid-%d", e.uids)))
			}
			return c.Create(ctx, obj, opts...)
		},
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if e.get != nil {
				if err := e.get(obj); err != nil {
					return err
				}
			}
			return c.Get(ctx, key, obj, opts...)
		},
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			if e.list != nil {
				if err := e.list(list); err != nil {
					return err
				}
			}
			return c.List(ctx, list, opts...)
		},
		Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
			record("update", obj)
			return c.Update(ctx, obj, opts...)
		},
		Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			record("delete", obj)
			return c.Delete(ctx, obj, opts...)
		},
		SubResourceUpdate: func(ctx context.Context, c client.Client, sub string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
			record(sub, obj)
			return c.SubResource(sub).Update(ctx, obj, opts...)
		},
	}).Build()
	e.r = &MigrationPlanReconciler{Client: e.c, Pods: e.c, Logs: e.logs, Now: func() time.Time { return e.now }, Config: Config{
		Namespace: testNS, WorkerImage: testWorker, WorkerPool: "migration", WriterRegion: "r1", RegistryHost: "harbor.example",
		Landing:  validate.Landing{Enabled: true, Image: "ubuntu-22", MaxDisksPerWorker: 2, Firmware: []string{"bios", "efi"}},
		Database: validate.DefaultDatabasePattern,
	}}
	return e
}

func ready(gen int64) []metav1.Condition {
	return []metav1.Condition{{Type: migrationv1alpha1.ConditionReady, Status: metav1.ConditionTrue, ObservedGeneration: gen,
		Reason: "Ready", Message: "ok", LastTransitionTime: metav1.NewTime(t0.Add(-time.Hour))}}
}

func provider() *migrationv1alpha1.SourceProvider {
	return &migrationv1alpha1.SourceProvider{
		ObjectMeta: metav1.ObjectMeta{Namespace: testNS, Name: "vc", UID: "sp-uid", Generation: 1},
		Spec: migrationv1alpha1.SourceProviderSpec{Type: migrationv1alpha1.SourceProviderTypeVSphere, URL: testURL, Thumbprint: testThumb,
			Credentials: &migrationv1alpha1.SourceCredentials{Name: "vc", Epoch: 3}},
		Status: migrationv1alpha1.SourceProviderStatus{Conditions: ready(1)},
	}
}

func networkMap() *migrationv1alpha1.NetworkMap {
	return &migrationv1alpha1.NetworkMap{
		ObjectMeta: metav1.ObjectMeta{Namespace: testNS, Name: "nets", UID: "nm-uid", Generation: 1},
		Spec: migrationv1alpha1.NetworkMapSpec{Provider: "vc", Map: []migrationv1alpha1.NetworkMapEntry{{
			Source: migrationv1alpha1.MapSource{ID: "network-1"}}}},
		Status: migrationv1alpha1.NetworkMapStatus{Conditions: ready(1), Resolved: []migrationv1alpha1.ResolvedNetwork{{
			SourceID: "network-1", SubnetID: "subnet-1", CIDR: "10.0.0.0/24"}}},
	}
}

func storageMap() *migrationv1alpha1.StorageMap {
	return &migrationv1alpha1.StorageMap{
		ObjectMeta: metav1.ObjectMeta{Namespace: testNS, Name: "stores", UID: "sm-uid", Generation: 1},
		Spec: migrationv1alpha1.StorageMapSpec{Provider: "vc", Map: []migrationv1alpha1.StorageMapEntry{{
			Source: migrationv1alpha1.MapSource{ID: "datastore-1"}}}},
		Status: migrationv1alpha1.StorageMapStatus{Conditions: ready(1)},
	}
}

// newPlan is the plan p of the machines ids; an earlier validation listed vm-1.
func newPlan(ids ...string) *migrationv1alpha1.MigrationPlan {
	p := &migrationv1alpha1.MigrationPlan{
		ObjectMeta: metav1.ObjectMeta{Namespace: testNS, Name: "p", UID: "plan-uid", Generation: 1},
		Spec: migrationv1alpha1.MigrationPlanSpec{
			Provider: "vc",
			Target:   migrationv1alpha1.PlanTarget{Route: migrationv1alpha1.TargetRouteCloudServer, Region: "r1", Organization: "acme"},
			Map:      migrationv1alpha1.PlanMaps{Network: "nets", Storage: "stores"},
			Type:     migrationv1alpha1.MigrationTypeWarm,
		},
	}
	for _, id := range ids {
		p.Spec.VMs = append(p.Spec.VMs, migrationv1alpha1.PlanVM{ID: id, Name: "app01", Flavor: "s.large"})
	}
	earlier := metav1.NewTime(t0.Add(-time.Hour))
	p.Status.ValidatedAt = &earlier
	p.Status.VMs = []migrationv1alpha1.PlanVMStatus{{ID: "vm-1"}}
	return p
}

// factsLine is the answer line of a describe that found vm-1, a machine
// without a critical concern.
func factsLine(t *testing.T) []byte {
	t.Helper()
	line, err := validate.EncodeLine(map[string]source.Facts{"vm-1": {
		ID: "vm-1", Name: "app01", HardwareVersion: 19, Firmware: "efi", GuestFamily: "linux", ToolsRunning: true, ChangeTracking: true,
		Disks: []reader.Disk{{Key: 2000, File: "[ds1] app01/app01.vmdk", CapacityBytes: 10 << 30, DatastoreID: "datastore-1",
			Mode: "persistent", Sharing: "sharingNone"}},
		NICs: []source.NIC{{MAC: "00:50:56:00:00:01", NetworkID: "network-1", IP: "10.0.0.5", Prefix: 24, Gateway: "10.0.0.1",
			Addresses: 1, Connected: true}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	return []byte("progress 1 of 1\n" + line + "\n")
}

// run reconciles the plan name of ns and records the writes it makes.
func (e *env) run(ns, name string) error {
	e.t.Helper()
	e.writes = nil
	e.recording = true
	res, err := e.r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: ns, Name: name}})
	e.recording = false
	if res != (ctrl.Result{}) {
		e.t.Errorf("Reconcile asked for %+v; a plan is never validated on a timer", res)
	}
	return err
}

func (e *env) reconcile(want ...string) {
	e.t.Helper()
	if err := e.run(testNS, "p"); err != nil {
		e.t.Fatalf("Reconcile: %v", err)
	}
	if !reflect.DeepEqual(e.writes, want) && (len(e.writes) > 0 || len(want) > 0) {
		e.t.Errorf("writes %q; want %q", e.writes, want)
	}
}

func (e *env) plan() *migrationv1alpha1.MigrationPlan {
	e.t.Helper()
	p := &migrationv1alpha1.MigrationPlan{}
	if err := e.c.Get(context.Background(), client.ObjectKey{Namespace: testNS, Name: "p"}, p); err != nil {
		e.t.Fatal(err)
	}
	return p
}

// wantCond checks the condition typ of the plan; message is a prefix.
func (e *env) wantCond(typ string, status metav1.ConditionStatus, reason, message string) {
	e.t.Helper()
	p := e.plan()
	c := meta.FindStatusCondition(p.Status.Conditions, typ)
	if c == nil || c.Status != status || c.Reason != reason || !strings.HasPrefix(c.Message, message) || c.ObservedGeneration != p.Generation {
		e.t.Errorf("%s condition %+v; want %s %s %q at generation %d", typ, c, status, reason, message, p.Generation)
	}
	if p.Status.ObservedGeneration != p.Generation {
		e.t.Errorf("observedGeneration %d; want %d", p.Status.ObservedGeneration, p.Generation)
	}
}

// wantNot checks a plan without a verdict: both conditions alike, no machine
// listed and the time of the last validation kept.
func (e *env) wantNot(status metav1.ConditionStatus, reason, message string) {
	e.t.Helper()
	e.wantCond(migrationv1alpha1.ConditionValidated, status, reason, message)
	e.wantCond(migrationv1alpha1.ConditionReady, status, reason, message)
	p := e.plan()
	if p.Status.VMs != nil || p.Status.ValidatedAt == nil || !p.Status.ValidatedAt.Time.Equal(t0.Add(-time.Hour)) {
		e.t.Errorf("vms %+v validatedAt %v; want none and the earlier time", p.Status.VMs, p.Status.ValidatedAt)
	}
}

func (e *env) jobNames() []string {
	e.t.Helper()
	list := &batchv1.JobList{}
	if err := e.c.List(context.Background(), list); err != nil {
		e.t.Fatal(err)
	}
	var names []string
	for _, j := range list.Items {
		names = append(names, j.Name)
	}
	sort.Strings(names)
	return names
}

// onlyJob is the name of the one Job.
func (e *env) onlyJob() string {
	e.t.Helper()
	names := e.jobNames()
	if len(names) != 1 {
		e.t.Fatalf("jobs %q; want one", names)
	}
	return names[0]
}

func (e *env) job(name string) *batchv1.Job {
	e.t.Helper()
	job := &batchv1.Job{}
	if err := e.c.Get(context.Background(), client.ObjectKey{Namespace: testNS, Name: name}, job); err != nil {
		e.t.Fatalf("job %s: %v", name, err)
	}
	return job
}

// addPod stores a pod of the Job name whose vmcopy container ended with
// message, created at the given time.
func (e *env) addPod(name, pod, message string, at time.Time, labels map[string]string) {
	e.t.Helper()
	if labels == nil {
		labels = map[string]string{jobNameLabel: name, controllerUIDLabel: string(e.job(name).UID)}
	}
	p := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: testNS, Name: pod, Labels: labels, CreationTimestamp: metav1.NewTime(at)}}
	ctx := context.Background()
	if err := e.c.Create(ctx, p); err != nil {
		e.t.Fatal(err)
	}
	p.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: jobs.Container, State: corev1.ContainerState{
		Terminated: &corev1.ContainerStateTerminated{Message: message}}}}
	if err := e.c.Status().Update(ctx, p); err != nil {
		e.t.Fatal(err)
	}
}

// finish plays the job controller: the Job name ended, its pod with message.
func (e *env) finish(name, message string) {
	e.t.Helper()
	e.addPod(name, name+"-pod", message, e.now, nil)
	e.complete(name)
}

func (e *env) complete(name string) {
	e.t.Helper()
	job := e.job(name)
	job.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}}
	if err := e.c.Status().Update(context.Background(), job); err != nil {
		e.t.Fatal(err)
	}
}

// wantSourceJob checks what a source Job runs with: the source role and the
// provider vc on its pod, the login of vc mounted where the worker reads it,
// the worker image on the migration pool, the deadline and the TTL.
func wantSourceJob(t *testing.T, job *batchv1.Job, deadline int64) {
	t.Helper()
	pod := job.Spec.Template
	c := pod.Spec.Containers[0]
	var class, mount string
	for _, v := range pod.Spec.Volumes {
		if v.Name == "credentials" && v.CSI != nil {
			class = v.CSI.Driver + " " + v.CSI.VolumeAttributes["secretProviderClass"]
		}
	}
	for _, m := range c.VolumeMounts {
		if m.Name == "credentials" {
			mount = m.MountPath
		}
	}
	got := []any{pod.Labels[jobs.LabelRole], pod.Labels[jobs.LabelProvider], class, mount, c.Image, pod.Spec.NodeSelector["catalyst.openova.io/pool"],
		*job.Spec.ActiveDeadlineSeconds, *job.Spec.TTLSecondsAfterFinished}
	want := []any{"source", "vc", "secrets-store.csi.k8s.io source-vc", "/var/run/secrets/openova", testWorker, "migration", deadline, int32(3600)}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("source Job (role, provider, login, mount, image, pool, deadline, TTL) = %v; want %v", got, want)
	}
}

func TestValidatesAPlanAgainstTheFactsOfItsMachines(t *testing.T) {
	e := newEnv(t, provider(), networkMap(), storageMap(), newPlan("vm-1", "vm-2"))
	e.reconcile("create Job", "status MigrationPlan")
	name := e.onlyJob()
	job := e.job(name)
	if owner := metav1.GetControllerOf(job); owner == nil || owner.UID != "plan-uid" {
		t.Errorf("job controller %+v; want the plan", owner)
	}
	wantSourceJob(t, job, 600)
	args := strings.Join(job.Spec.Template.Spec.Containers[0].Args, " ")
	if want := "describe --provider-url " + testURL + " --thumbprint " + testThumb + " --vm vm-1 --vm vm-2"; args != want {
		t.Errorf("args %q; want %q", args, want)
	}
	e.wantNot(metav1.ConditionUnknown, ReasonPending, "the describe Job "+name+" was started")

	e.reconcile("status MigrationPlan")
	e.wantNot(metav1.ConditionUnknown, ReasonPending, "the describe Job "+name+" is running")

	// A retried Job: its older pod failed, the newest one answers.
	e.logs.log = factsLine(t)
	e.addPod(name, name+"-old", failResult, t0.Add(-time.Minute), nil)
	e.finish(name, describeResult(2, 1))
	e.reconcile("status MigrationPlan")
	e.wantCond(migrationv1alpha1.ConditionValidated, metav1.ConditionTrue, ReasonValidated, "the describe Job "+name+" answered: 1 of 2 machines found")
	e.wantCond(migrationv1alpha1.ConditionReady, metav1.ConditionFalse, ReasonCriticalConcerns, "1 machines have a critical concern: vm-2")
	p := e.plan()
	if len(p.Status.VMs) != 2 || p.Status.VMs[0].ID != "vm-1" || p.Status.VMs[1].ID != "vm-2" || p.Status.VMs[0].Name != "app01" {
		t.Fatalf("vms %+v; want vm-1 and vm-2", p.Status.VMs)
	}
	if c := p.Status.VMs[1].Concerns; len(c) != 1 || c[0].Code != migrationv1alpha1.ConcernCodeNotFound {
		t.Errorf("concerns of vm-2 %+v; want NotFound", c)
	}
	if !p.Status.ValidatedAt.Time.Equal(t0) {
		t.Errorf("validatedAt %v; want %v", p.Status.ValidatedAt, t0)
	}
	if want := []string{testNS + "/" + name + "-pod/" + jobs.Container}; !reflect.DeepEqual(e.logs.reads, want) {
		t.Errorf("log reads %q; want %q", e.logs.reads, want)
	}

	// The verdict stands: the Job is not read again.
	e.reconcile()
	if len(e.logs.reads) != 1 {
		t.Errorf("log reads %q; want the one", e.logs.reads)
	}

	// A new generation names a new Job; the old verdict is withdrawn.
	p.Spec.VMs = p.Spec.VMs[:1]
	p.Generation = 2
	if err := e.c.Update(context.Background(), p); err != nil {
		t.Fatal(err)
	}
	e.reconcile("create Job", "status MigrationPlan")
	names := e.jobNames()
	if len(names) != 2 {
		t.Fatalf("jobs %q; want a second", names)
	}
	second := names[0]
	if second == name {
		second = names[1]
	}
	if p = e.plan(); p.Status.VMs != nil || !p.Status.ValidatedAt.Time.Equal(t0) {
		t.Errorf("vms %+v validatedAt %v; want none and the last validation", p.Status.VMs, p.Status.ValidatedAt)
	}
	e.now = t0.Add(time.Hour)
	e.finish(second, describeResult(1, 1))
	e.reconcile("status MigrationPlan")
	e.wantCond(migrationv1alpha1.ConditionReady, metav1.ConditionTrue, ReasonReady, "no machine has a critical concern")
	if p = e.plan(); len(p.Status.VMs) != 1 || !p.Status.ValidatedAt.Time.Equal(e.now) {
		t.Errorf("vms %+v validatedAt %v; want vm-1 at %v", p.Status.VMs, p.Status.ValidatedAt, e.now)
	}
}

// edit reads o, changes it and writes it back.
func (e *env) edit(o client.Object, change func()) {
	e.t.Helper()
	ctx := context.Background()
	if err := e.c.Get(ctx, client.ObjectKeyFromObject(o), o); err != nil {
		e.t.Fatal(err)
	}
	change()
	if err := e.c.Update(ctx, o); err != nil {
		e.t.Fatal(err)
	}
}

// recreate deletes o and creates it again under the UID uid.
func (e *env) recreate(o client.Object, uid types.UID) {
	e.t.Helper()
	ctx := context.Background()
	if err := e.c.Delete(ctx, o); err != nil {
		e.t.Fatal(err)
	}
	o.SetUID(uid)
	if err := e.c.Create(ctx, o); err != nil {
		e.t.Fatal(err)
	}
}

// TestEveryInputOfTheVerdictValidatesASettledPlanAgain changes one input of a
// settled verdict at a time: each names another describe Job.
func TestEveryInputOfTheVerdictValidatesASettledPlanAgain(t *testing.T) {
	for _, c := range []struct {
		name   string
		change func(e *env)
	}{
		{"plan generation", func(e *env) { p := e.plan(); e.edit(p, func() { p.Generation = 2 }) }},
		{"provider UID", func(e *env) { e.recreate(provider(), "sp-uid-2") }},
		{"provider generation", func(e *env) {
			sp := provider()
			e.edit(sp, func() { sp.Generation, sp.Status.Conditions = 2, ready(2) })
		}},
		{"network map UID", func(e *env) { e.recreate(networkMap(), "nm-uid-2") }},
		{"network map generation", func(e *env) {
			nm := networkMap()
			e.edit(nm, func() { nm.Generation, nm.Status.Conditions = 2, ready(2) })
		}},
		{"network map resolved", func(e *env) {
			nm := networkMap()
			e.edit(nm, func() { nm.Status.Resolved[0].SubnetID = "subnet-2" })
		}},
		{"storage map UID", func(e *env) { e.recreate(storageMap(), "sm-uid-2") }},
		{"storage map generation", func(e *env) {
			sm := storageMap()
			e.edit(sm, func() { sm.Generation, sm.Status.Conditions = 2, ready(2) })
		}},
		{"landing offered", func(e *env) { e.r.Config.Landing.Enabled = false }},
		{"landing image", func(e *env) { e.r.Config.Landing.Image = "" }},
		{"landing disks", func(e *env) { e.r.Config.Landing.MaxDisksPerWorker = 3 }},
		{"landing firmware", func(e *env) { e.r.Config.Landing.Firmware = []string{"efi"} }},
		{"registry host", func(e *env) { e.r.Config.RegistryHost = "harbor.other" }},
		{"writer region", func(e *env) { e.r.Config.WriterRegion = "r2" }},
		{"database pattern", func(e *env) { e.r.Config.Database = "^db-" }},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newEnv(t, provider(), networkMap(), storageMap(), newPlan("vm-1"))
			e.logs.log = factsLine(t)
			e.reconcile("create Job", "status MigrationPlan")
			first := e.onlyJob()
			e.finish(first, describeResult(1, 1))
			e.reconcile("status MigrationPlan")
			e.wantCond(migrationv1alpha1.ConditionValidated, metav1.ConditionTrue, ReasonValidated, "the describe Job "+first+" answered: ")
			e.reconcile()

			c.change(e)
			e.reconcile("create Job", "status MigrationPlan")
			names := e.jobNames()
			if len(names) != 2 {
				t.Fatalf("jobs %q; want a second", names)
			}
			second := names[0]
			if second == first {
				second = names[1]
			}
			e.wantCond(migrationv1alpha1.ConditionValidated, metav1.ConditionUnknown, ReasonPending, "the describe Job "+second+" was started")
		})
	}
}

// TestAFailingSourceIsAskedAtMostOnceAnHour plays the TTL controller minute
// by minute on the injected clock: a Job that ended is removed with its pods
// once its TTL passed. Only that removal starts the Job of an unsettled plan
// again; a settled plan starts none.
func TestAFailingSourceIsAskedAtMostOnceAnHour(t *testing.T) {
	e := newEnv(t, provider(), networkMap(), storageMap(), newPlan("vm-1"))
	ctx := context.Background()
	ended := map[string]time.Time{}
	expire := func() {
		t.Helper()
		for _, name := range e.jobNames() {
			job := e.job(name)
			at, ok := ended[name]
			if !ok || e.now.Before(at.Add(time.Duration(*job.Spec.TTLSecondsAfterFinished)*time.Second)) {
				continue
			}
			if err := e.c.DeleteAllOf(ctx, &corev1.Pod{}, client.InNamespace(testNS), client.MatchingLabels{jobNameLabel: name}); err != nil {
				t.Fatal(err)
			}
			if err := e.c.Delete(ctx, job); err != nil {
				t.Fatal(err)
			}
			delete(ended, name)
		}
	}
	var asked []time.Duration
	for e.now = t0; e.now.Before(t0.Add(3 * time.Hour)); e.now = e.now.Add(time.Minute) {
		expire()
		if err := e.run(testNS, "p"); err != nil {
			t.Fatal(err)
		}
		if len(e.writes) > 0 && e.writes[0] == "create Job" {
			asked = append(asked, e.now.Sub(t0))
			e.finish(e.onlyJob(), failResult)
			ended[e.onlyJob()] = e.now
		}
	}
	if want := []time.Duration{0, time.Hour, 2 * time.Hour}; !reflect.DeepEqual(asked, want) {
		t.Errorf("the source was asked after %v; want %v", asked, want)
	}
	name := e.onlyJob()
	e.wantNot(metav1.ConditionUnknown, ReasonSourceUnreadable, "the describe Job "+name+" could not read the source: SourceUnreachable")

	e.now = t0.Add(3 * time.Hour)
	expire()
	e.logs.log = factsLine(t)
	e.reconcile("create Job", "status MigrationPlan")
	e.finish(name, describeResult(1, 1))
	ended[name] = e.now
	e.reconcile("status MigrationPlan")
	e.wantCond(migrationv1alpha1.ConditionValidated, metav1.ConditionTrue, ReasonValidated, "the describe Job "+name+" answered: ")
	e.now = e.now.Add(2 * time.Hour)
	expire()
	e.reconcile()
	if names := e.jobNames(); len(names) != 0 {
		t.Errorf("jobs %q; a settled plan starts none", names)
	}
}

func TestAPlanWithoutAUsableProviderOrMapIsNotValidated(t *testing.T) {
	deleted := func(o client.Object) {
		now := metav1.NewTime(t0)
		o.SetDeletionTimestamp(&now)
		o.SetFinalizers([]string{"example.test/hold"})
	}
	notReady := []metav1.Condition{{Type: migrationv1alpha1.ConditionReady, Status: metav1.ConditionFalse, ObservedGeneration: 1,
		Reason: "Unreachable", Message: "refused", LastTransitionTime: metav1.NewTime(t0)}}
	for _, tc := range []struct {
		name    string
		edit    func(sp *migrationv1alpha1.SourceProvider, nm *migrationv1alpha1.NetworkMap, sm *migrationv1alpha1.StorageMap) []client.Object
		reason  string
		message string
	}{
		{"no provider", func(_ *migrationv1alpha1.SourceProvider, nm *migrationv1alpha1.NetworkMap, sm *migrationv1alpha1.StorageMap) []client.Object {
			return []client.Object{nm, sm}
		}, migrationv1alpha1.ReasonProviderNotReady, "provider vc does not exist"},
		{"provider not ready", func(sp *migrationv1alpha1.SourceProvider, _ *migrationv1alpha1.NetworkMap, _ *migrationv1alpha1.StorageMap) []client.Object {
			sp.Status.Conditions = notReady
			return nil
		}, migrationv1alpha1.ReasonProviderNotReady, "provider vc is not Ready: Unreachable: refused"},
		{"provider unchecked", func(sp *migrationv1alpha1.SourceProvider, _ *migrationv1alpha1.NetworkMap, _ *migrationv1alpha1.StorageMap) []client.Object {
			sp.Generation = 2
			return nil
		}, migrationv1alpha1.ReasonProviderNotReady, "provider vc has not been checked at its generation 2 yet"},
		{"provider deleted", func(sp *migrationv1alpha1.SourceProvider, _ *migrationv1alpha1.NetworkMap, _ *migrationv1alpha1.StorageMap) []client.Object {
			deleted(sp)
			return nil
		}, migrationv1alpha1.ReasonProviderNotReady, "provider vc is being deleted"},
		{"image provider", func(sp *migrationv1alpha1.SourceProvider, _ *migrationv1alpha1.NetworkMap, _ *migrationv1alpha1.StorageMap) []client.Object {
			sp.Spec.Type = migrationv1alpha1.SourceProviderTypeImage
			return nil
		}, ReasonSourceNotDescribable, "provider vc is of type image, whose machines are not described in this version"},
		{"no network map", func(sp *migrationv1alpha1.SourceProvider, _ *migrationv1alpha1.NetworkMap, sm *migrationv1alpha1.StorageMap) []client.Object {
			return []client.Object{sp, sm}
		}, ReasonMapNotFound, "network map nets does not exist"},
		{"no storage map", func(sp *migrationv1alpha1.SourceProvider, nm *migrationv1alpha1.NetworkMap, _ *migrationv1alpha1.StorageMap) []client.Object {
			return []client.Object{sp, nm}
		}, ReasonMapNotFound, "storage map stores does not exist"},
		{"network map of another provider", func(_ *migrationv1alpha1.SourceProvider, nm *migrationv1alpha1.NetworkMap, _ *migrationv1alpha1.StorageMap) []client.Object {
			nm.Spec.Provider = "other"
			return nil
		}, ReasonMapNotReady, "network map nets belongs to provider other, not vc"},
		{"network map unchecked", func(_ *migrationv1alpha1.SourceProvider, nm *migrationv1alpha1.NetworkMap, _ *migrationv1alpha1.StorageMap) []client.Object {
			nm.Generation = 2
			return nil
		}, ReasonMapNotReady, "network map nets has not been checked at its generation 2 yet"},
		{"storage map not ready", func(_ *migrationv1alpha1.SourceProvider, _ *migrationv1alpha1.NetworkMap, sm *migrationv1alpha1.StorageMap) []client.Object {
			sm.Status.Conditions = notReady
			return nil
		}, ReasonMapNotReady, "storage map stores is not Ready: Unreachable: refused"},
		{"storage map deleted", func(_ *migrationv1alpha1.SourceProvider, _ *migrationv1alpha1.NetworkMap, sm *migrationv1alpha1.StorageMap) []client.Object {
			deleted(sm)
			return nil
		}, ReasonMapNotReady, "storage map stores is being deleted"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sp, nm, sm := provider(), networkMap(), storageMap()
			objs := tc.edit(sp, nm, sm)
			if objs == nil {
				objs = []client.Object{sp, nm, sm}
			}
			e := newEnv(t, append(objs, newPlan("vm-1"))...)
			e.reconcile("status MigrationPlan")
			e.wantNot(metav1.ConditionFalse, tc.reason, tc.message)
			if names := e.jobNames(); len(names) > 0 {
				t.Errorf("jobs %q; want none", names)
			}
		})
	}
}

func TestAnAnswerThatIsNoVerdictLeavesThePlanUnknown(t *testing.T) {
	for _, tc := range []struct {
		name    string
		play    func(e *env, job string)
		message string
	}{
		{"the source refused", func(e *env, job string) {
			e.finish(job, failResult)
		}, "could not read the source: SourceUnreachable: dial refused"},
		{"a pod of the legacy labels refused", func(e *env, job string) {
			e.addPod(job, job+"-pod", failResult, t0, map[string]string{legacyJobNameLabel: job, legacyControllerUIDLabel: string(e.job(job).UID)})
		}, "could not read the source: SourceUnreachable: dial refused"},
		{"a garbled result", func(e *env, job string) {
			e.finish(job, "not a result")
		}, "left no result: "},
		{"no pod", func(e *env, job string) {
			e.complete(job)
		}, "finished without a result: "},
		{"only the pod of an expired Job of the same name", func(e *env, job string) {
			e.addPod(job, job+"-expired", describeResult(1, 1), t0, map[string]string{jobNameLabel: job, controllerUIDLabel: "an-expired-job"})
			e.addPod(job, job+"-expired-legacy", describeResult(1, 1), t0, map[string]string{legacyJobNameLabel: job, legacyControllerUIDLabel: "an-expired-job"})
			e.complete(job)
		}, "finished without a result: "},
		{"no counts", func(e *env, job string) {
			e.finish(job, strings.Replace(describeResult(1, 1), `{"asked":1,"found":1}`, `[1]`, 1))
		}, "answered: no counts: "},
		{"empty counts", func(e *env, job string) {
			e.finish(job, strings.Replace(describeResult(1, 1), `{"asked":1,"found":1}`, `{}`, 1))
		}, "answered: no counts: the result counts no asked and found machines"},
		{"null counts", func(e *env, job string) {
			e.finish(job, strings.Replace(describeResult(1, 1), `{"asked":1,"found":1}`, `null`, 1))
		}, "answered: no counts: the result counts no asked and found machines"},
		{"no asked count", func(e *env, job string) {
			e.finish(job, strings.Replace(describeResult(1, 1), `"asked":1,`, ``, 1))
		}, "answered: no counts: the result counts no asked and found machines"},
		{"no found count", func(e *env, job string) {
			e.finish(job, strings.Replace(describeResult(1, 1), `,"found":1`, ``, 1))
		}, "answered: no counts: the result counts no asked and found machines"},
		{"asked about other machines", func(e *env, job string) {
			e.finish(job, describeResult(2, 1))
		}, "answered: it was asked about 2 machines, but the plan names 1"},
		{"no facts", func(e *env, job string) {
			e.logs.log = []byte("progress only\n")
			e.finish(job, describeResult(1, 1))
		}, "answered: no facts: "},
		{"fewer facts than found", func(e *env, job string) {
			e.finish(job, describeResult(1, 2))
		}, "answered: the facts of 1 machines, but it found 2"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t, provider(), networkMap(), storageMap(), newPlan("vm-1"))
			e.logs.log = factsLine(t)
			e.reconcile("create Job", "status MigrationPlan")
			job := e.onlyJob()
			tc.play(e, job)
			e.reconcile("status MigrationPlan")
			p := e.plan()
			c := meta.FindStatusCondition(p.Status.Conditions, migrationv1alpha1.ConditionValidated)
			if c == nil || !strings.Contains(c.Message, tc.message) || !strings.HasPrefix(c.Message, "the describe Job "+job+" ") {
				t.Errorf("validated %+v; want a message with %q", c, tc.message)
			}
			e.wantNot(metav1.ConditionUnknown, ReasonSourceUnreadable, "the describe Job "+job)
		})
	}
}

func TestAJobOfAnotherObjectIsNotTheAnswer(t *testing.T) {
	e := newEnv(t, provider(), networkMap(), storageMap(), newPlan("vm-1"))
	e.reconcile("create Job", "status MigrationPlan")
	job := e.job(e.onlyJob())
	job.OwnerReferences[0].UID = "someone-else"
	if err := e.c.Update(context.Background(), job); err != nil {
		t.Fatal(err)
	}
	e.reconcile("status MigrationPlan")
	e.wantNot(metav1.ConditionUnknown, ReasonSourceUnreadable, "the Job "+job.Name+" is controlled by another object")
}

func TestReadErrorsAreReturned(t *testing.T) {
	boom := errors.New("boom")
	for _, tc := range []struct {
		name  string
		setup func(e *env)
		want  string
	}{
		{"the log", func(e *env) {
			e.logs.err = boom
			e.finish(e.onlyJob(), describeResult(1, 1))
		}, "reading the log of pod"},
		{"the provider", func(e *env) {
			e.get = func(o client.Object) error {
				if _, ok := o.(*migrationv1alpha1.SourceProvider); ok {
					return boom
				}
				return nil
			}
		}, "boom"},
		{"a map", func(e *env) {
			e.get = func(o client.Object) error {
				if _, ok := o.(*migrationv1alpha1.StorageMap); ok {
					return boom
				}
				return nil
			}
		}, "boom"},
		{"the Job", func(e *env) {
			e.get = func(o client.Object) error {
				if _, ok := o.(*batchv1.Job); ok {
					return boom
				}
				return nil
			}
		}, "boom"},
		{"the pods", func(e *env) {
			e.list = func(l client.ObjectList) error {
				if _, ok := l.(*corev1.PodList); ok {
					return boom
				}
				return nil
			}
		}, "boom"},
		{"the database pattern", func(e *env) {
			e.r.Config.Database = "("
		}, "the database name pattern"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t, provider(), networkMap(), storageMap(), newPlan("vm-1"))
			e.reconcile("create Job", "status MigrationPlan")
			tc.setup(e)
			err := e.run(testNS, "p")
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("Reconcile error %v; want %q", err, tc.want)
			}
			if len(e.writes) > 0 {
				t.Errorf("writes %q; want none", e.writes)
			}
		})
	}
}

func TestPlansOutsideTheNamespaceOrBeingDeletedAreLeftAlone(t *testing.T) {
	gone := newPlan("vm-1")
	now := metav1.NewTime(t0)
	gone.DeletionTimestamp, gone.Finalizers = &now, []string{"example.test/hold"}
	e := newEnv(t, provider(), networkMap(), storageMap(), gone)
	reads := 0
	e.get = func(client.Object) error { reads++; return nil }
	if err := e.run("elsewhere", "p"); err != nil || reads != 0 {
		t.Errorf("another namespace: error %v after %d reads; want none", err, reads)
	}
	if err := e.run(testNS, "missing"); err != nil {
		t.Errorf("a missing plan: %v", err)
	}
	e.reconcile()
	if names := e.jobNames(); len(names) > 0 {
		t.Errorf("jobs %q; want none", names)
	}
}

func TestPlansOfAnObject(t *testing.T) {
	a, b := newPlan("vm-1"), newPlan("vm-1")
	b.Name, b.Spec.Provider, b.Spec.Map = "q", "other", migrationv1alpha1.PlanMaps{Network: "n2", Storage: "s2"}
	e := newEnv(t, a, b)
	for _, tc := range []struct {
		field, name string
		want        []string
	}{
		{ProviderField, "vc", []string{"p"}},
		{ProviderField, "other", []string{"q"}},
		{NetworkMapField, "nets", []string{"p"}},
		{StorageMapField, "s2", []string{"q"}},
		{StorageMapField, "none", nil},
	} {
		obj := &migrationv1alpha1.NetworkMap{ObjectMeta: metav1.ObjectMeta{Namespace: testNS, Name: tc.name}}
		var got []string
		for _, req := range e.r.plansOf(tc.field)(context.Background(), obj) {
			if req.Namespace != testNS {
				t.Errorf("request %v; want namespace %s", req, testNS)
			}
			got = append(got, req.Name)
		}
		if !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s=%s: plans %q; want %q", tc.field, tc.name, got, tc.want)
		}
	}
	if got := e.r.plansOf(ProviderField)(context.Background(), &migrationv1alpha1.SourceProvider{ObjectMeta: metav1.ObjectMeta{Namespace: "elsewhere", Name: "vc"}}); got != nil {
		t.Errorf("another namespace: %v; want none", got)
	}
	e.list = func(client.ObjectList) error { return errors.New("boom") }
	if got := e.r.plansOf(ProviderField)(context.Background(), provider()); got != nil {
		t.Errorf("a list error: %v; want none", got)
	}
	if got := index(indexes[0].value)(provider()); got != nil {
		t.Errorf("index of a provider %q; want none", got)
	}
}

func TestAskWithoutAnOwner(t *testing.T) {
	e := newEnv(t, provider())
	a := Asker{Client: e.c, Pods: e.c, Logs: e.logs, Config: e.r.Config}
	ask := func() (*Answer, string, string) {
		t.Helper()
		ans, reason, message, err := a.Ask(context.Background(), nil, provider(), "list/key", "list-machines", 120, []string{"list-machines"})
		if err != nil {
			t.Fatal(err)
		}
		return ans, reason, message
	}
	if _, reason, _ := ask(); reason != ReasonPending {
		t.Fatalf("reason %q; want %s", reason, ReasonPending)
	}
	name := e.onlyJob()
	job := e.job(name)
	if len(job.OwnerReferences) != 0 || job.Spec.ActiveDeadlineSeconds == nil || *job.Spec.ActiveDeadlineSeconds != 120 {
		t.Errorf("job owners %+v deadline %v; want none and 120", job.OwnerReferences, job.Spec.ActiveDeadlineSeconds)
	}
	e.logs.log = []byte("line\n")
	e.finish(name, strings.Replace(describeResult(1, 1), `"describe"`, `"list-machines"`, 1))
	if ans, _, _ := ask(); ans == nil || string(ans.Log) != "line\n" || string(ans.Data) != `{"asked":1,"found":1}` {
		t.Errorf("answer %+v; want the log and the data", ans)
	}
	job = e.job(name)
	job.OwnerReferences = []metav1.OwnerReference{{APIVersion: "v1", Kind: "ConfigMap", Name: "x", UID: "x-uid", Controller: ptr(true)}}
	if err := e.c.Update(context.Background(), job); err != nil {
		t.Fatal(err)
	}
	if _, reason, message := ask(); reason != ReasonSourceUnreadable || message != "the Job "+name+" is controlled by another object" {
		t.Errorf("reason %q message %q; want the Job of another object", reason, message)
	}
}

func ptr[T any](v T) *T { return &v }

func TestPodLogsReadsTheContainerLog(t *testing.T) {
	cs := kubefake.NewSimpleClientset(&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: testNS, Name: "pod"}})
	got, err := PodLogs{Clientset: cs}.Log(context.Background(), testNS, "pod", jobs.Container)
	if err != nil || string(got) != "fake logs" {
		t.Errorf("log %q, %v; want the fake logs", got, err)
	}
	var opts []string
	for _, a := range cs.Actions() {
		if g, ok := a.(clienttesting.GenericAction); ok && a.GetSubresource() == "log" {
			o := g.GetValue().(*corev1.PodLogOptions)
			opts = append(opts, fmt.Sprintf("%s %s %d", a.GetNamespace(), o.Container, *o.LimitBytes))
		}
	}
	if want := []string{testNS + " vmcopy " + fmt.Sprint(16<<20)}; !reflect.DeepEqual(opts, want) {
		t.Errorf("log reads %q; want %q", opts, want)
	}
}

func TestSetupNeedsReaders(t *testing.T) {
	for name, r := range map[string]*MigrationPlanReconciler{
		"no readers": {},
		"no pods":    {Logs: &fakeLogs{}},
		"no logs":    {Pods: fake.NewClientBuilder().Build()},
	} {
		if err := r.SetupWithManager(nil); err == nil {
			t.Errorf("SetupWithManager with %s: no error", name)
		}
	}
}

func TestCutKeepsWholeRunes(t *testing.T) {
	long := strings.Repeat("a", maxMessage-1) + "é" + "b"
	if got := cut(long); got != strings.Repeat("a", maxMessage-1) {
		t.Errorf("cut to %d bytes; want %d", len(got), maxMessage-1)
	}
	if got := cut("short"); got != "short" {
		t.Errorf("cut %q; want it whole", got)
	}
	b, _ := json.Marshal(cut(long))
	if !json.Valid(b) {
		t.Error("cut message is not valid JSON")
	}
}

// fakeCache is the fake cache of controller-runtime behind a lock, so the test
// reads the informers the controller asked for without a data race. Unlike the
// fake cache it keeps the field indexes added to it.
type fakeCache struct {
	*informertest.FakeInformers
	mu      sync.Mutex
	indexes map[string]client.IndexerFunc
}

func (c *fakeCache) IndexField(ctx context.Context, obj client.Object, field string, extract client.IndexerFunc) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	gvk, err := apiutil.GVKForObject(obj, c.Scheme)
	if err != nil {
		return err
	}
	c.indexes[gvk.Kind+" "+field] = extract
	return c.FakeInformers.IndexField(ctx, obj, field, extract)
}

func (c *fakeCache) GetInformer(ctx context.Context, obj client.Object, opts ...cache.InformerGetOption) (cache.Informer, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.FakeInformers.GetInformer(ctx, obj, opts...)
}

func (c *fakeCache) GetInformerForKind(ctx context.Context, gvk schema.GroupVersionKind, opts ...cache.InformerGetOption) (cache.Informer, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.FakeInformers.GetInformerForKind(ctx, gvk, opts...)
}

// kinds are the kinds the started controller watches, "group/Kind" each.
func (c *fakeCache) kinds() []string {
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
func (c *fakeCache) informer(t *testing.T, obj client.Object) *controllertest.FakeInformer {
	t.Helper()
	c.mu.Lock()
	defer c.mu.Unlock()
	i, err := c.FakeInformerFor(context.Background(), obj)
	if err != nil {
		t.Fatal(err)
	}
	return i
}

// startedSink is a log sink that closes started when the controller logs that
// it starts its workers, which controller-runtime does only after every watch
// of the controller asked the cache for its informer.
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

// restMapper maps the kinds of the test without an API server, as an owner
// reference is mapped.
func restMapper(*rest.Config, *http.Client) (meta.RESTMapper, error) {
	m := meta.NewDefaultRESTMapper(nil)
	for _, gvk := range []schema.GroupVersionKind{
		migrationv1alpha1.GroupVersion.WithKind("MigrationPlan"),
		migrationv1alpha1.GroupVersion.WithKind("NetworkMap"),
		migrationv1alpha1.GroupVersion.WithKind("StorageMap"),
		migrationv1alpha1.GroupVersion.WithKind("SourceProvider"),
		batchv1.SchemeGroupVersion.WithKind("Job"),
	} {
		m.Add(gvk, meta.RESTScopeNamespace)
	}
	return m, nil
}

// reconciledUntil are the plans reconciled before the plan last, sorted.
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

// TestThePlanControllerWatchesWhatItsPlansName sets the plan controller up
// alone on a manager with a fake cache and no cluster. It must index the plans
// by what they name and watch the plans, the Jobs it owns, the providers and
// both map kinds. Events pushed through the fake informers must reach
// Reconcile as the plans they concern: a map reaches the plans that name it in
// its own field, never a plan that names a map of the other kind by the same
// name, and a plan changed at its generation is not reconciled.
func TestThePlanControllerWatchesWhatItsPlansName(t *testing.T) {
	s := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	if err := migrationv1alpha1.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	p := newPlan("vm-1")
	p.Spec.Map = migrationv1alpha1.PlanMaps{Network: "a", Storage: "b"}
	q := newPlan("vm-1")
	q.Name, q.UID, q.Spec.Provider, q.Spec.Map = "q", "q-uid", "vc-2", migrationv1alpha1.PlanMaps{Network: "b", Storage: "a"}
	named := func(name string) metav1.ObjectMeta {
		return metav1.ObjectMeta{Namespace: testNS, Name: name, Generation: 1}
	}
	notReady := provider()
	notReady.Status.Conditions = nil
	controller := true
	job := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Namespace: testNS, Name: "describe-p", OwnerReferences: []metav1.OwnerReference{{
		APIVersion: migrationv1alpha1.GroupVersion.String(), Kind: "MigrationPlan", Name: "p", Controller: &controller,
	}}}}
	ended := job.DeepCopy()
	ended.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: "True"}}
	changed := func(gen int64) *migrationv1alpha1.MigrationPlan {
		c := p.DeepCopy()
		c.Labels, c.Generation = map[string]string{"changed": fmt.Sprint(gen)}, gen
		return c
	}
	pKey, qKey := testNS+"/p", testNS+"/q"

	// The reconciler's client hands each plan it is asked for to the test and
	// answers that the plan is gone, so the reconcile ends.
	reconciled := make(chan string, 64)
	b := fake.NewClientBuilder().WithScheme(s).WithObjects(p.DeepCopy(), q.DeepCopy())
	for _, ix := range indexes {
		b = b.WithIndex(&migrationv1alpha1.MigrationPlan{}, ix.field, index(ix.value))
	}
	cl := b.WithInterceptorFuncs(interceptor.Funcs{
		Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if _, ok := obj.(*migrationv1alpha1.MigrationPlan); ok {
				reconciled <- key.String()
				return apierrors.NewNotFound(schema.GroupResource{}, key.Name)
			}
			return cl.Get(ctx, key, obj, opts...)
		},
	}).Build()

	fc := &fakeCache{FakeInformers: &informertest.FakeInformers{Scheme: s}, indexes: map[string]client.IndexerFunc{}}
	sink := startedSink{once: &sync.Once{}, started: make(chan struct{})}
	skip := true
	mgr, err := ctrl.NewManager(&rest.Config{Host: "http://127.0.0.1:1"}, ctrl.Options{
		Scheme:                 s,
		Metrics:                metricsserver.Options{BindAddress: "0"},
		HealthProbeBindAddress: "0",
		Controller:             ctrlconfig.Controller{SkipNameValidation: &skip},
		Logger:                 logr.New(sink),
		NewCache:               func(*rest.Config, cache.Options) (cache.Cache, error) { return fc, nil },
		MapperProvider:         restMapper,
	})
	if err != nil {
		t.Fatal(err)
	}
	r := &MigrationPlanReconciler{Client: cl, Pods: cl, Logs: &fakeLogs{}, Config: Config{Namespace: testNS}}
	if err := r.SetupWithManager(mgr); err != nil {
		t.Fatal(err)
	}
	fc.mu.Lock()
	got := map[string][]string{}
	for key, extract := range fc.indexes {
		got[key] = extract(p)
	}
	fc.mu.Unlock()
	if want := map[string][]string{
		"MigrationPlan " + ProviderField:   {"vc"},
		"MigrationPlan " + NetworkMapField: {"a"},
		"MigrationPlan " + StorageMapField: {"b"},
	}; !reflect.DeepEqual(got, want) {
		t.Errorf("field indexes extract %q; want %q", got, want)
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
			t.Errorf("manager stopped with %v", stopErr)
		}
	})
	select {
	case <-sink.started:
	case <-stopped:
		t.Fatalf("manager stopped before the controller started: %v", stopErr)
	}
	if got, want := fc.kinds(), []string{"batch/Job", "migration.openova.io/MigrationPlan", "migration.openova.io/NetworkMap",
		"migration.openova.io/SourceProvider", "migration.openova.io/StorageMap"}; !reflect.DeepEqual(got, want) {
		t.Errorf("the started controller watches %q; want %q", got, want)
	}

	// After each event a new plan is added: one worker reconciles in order, so
	// what is reconciled before it is what the event caused.
	for i, ev := range []struct {
		name     string
		old, obj client.Object
		want     []string
	}{
		{name: "the provider turns Ready", old: notReady, obj: provider(), want: []string{pKey}},
		{name: "network map a", obj: &migrationv1alpha1.NetworkMap{ObjectMeta: named("a")}, want: []string{pKey}},
		{name: "storage map a", obj: &migrationv1alpha1.StorageMap{ObjectMeta: named("a")}, want: []string{qKey}},
		{name: "network map b", obj: &migrationv1alpha1.NetworkMap{ObjectMeta: named("b")}, want: []string{qKey}},
		{name: "storage map b", obj: &migrationv1alpha1.StorageMap{ObjectMeta: named("b")}, want: []string{pKey}},
		{name: "a Job the plan controls ends", old: job, obj: ended, want: []string{pKey}},
		{name: "the plan changed at its generation", old: p, obj: changed(1)},
		{name: "the plan at a new generation", old: p, obj: changed(2), want: []string{pKey}},
	} {
		if ev.old == nil {
			fc.informer(t, ev.obj).Add(ev.obj)
		} else {
			fc.informer(t, ev.obj).Update(ev.old, ev.obj)
		}
		flush := &migrationv1alpha1.MigrationPlan{ObjectMeta: named(fmt.Sprintf("flush-%d", i))}
		fc.informer(t, flush).Add(flush)
		if got := reconciledUntil(t, reconciled, client.ObjectKeyFromObject(flush).String()); !slices.Equal(got, ev.want) {
			t.Errorf("%s: reconciled %q; want %q", ev.name, got, ev.want)
		}
	}
}
