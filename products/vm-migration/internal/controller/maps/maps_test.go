package maps

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/go-logr/logr/funcr"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	migrationv1alpha1 "github.com/openova-io/openova/products/vm-migration/api/v1alpha1"
	"github.com/openova-io/openova/products/vm-migration/internal/jobs"
)

const (
	testNS     = "vm-migration-system"
	testURL    = "https://vc.example.test/sdk"
	testThumb  = "AA:BB:CC:DD:EE:FF:00:11:22:33:44:55:66:77:88:99:AA:BB:CC:DD"
	testWorker = "registry.example.test/vm-migration/vmcopy@sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
)

var t0 = time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)

// The describe-refs Jobs of generation 1 of the maps nm and sm with
// generation 1 and 2 of provider vc.
var (
	nmJob     = jobs.JobName("networkmap/nm-uid/1/sp-uid/1", "describe-refs")
	nmJobGen2 = jobs.JobName("networkmap/nm-uid/1/sp-uid/2", "describe-refs")
	smJob     = jobs.JobName("storagemap/sm-uid/1/sp-uid/1", "describe-refs")
)

// refsResult is a describe-refs result that answered data.
func refsResult(data string) string {
	return `{"schema":"openova.io/vmcopy-result/v1","command":"describe-refs","ok":true,"seconds":0.8,"disks":[],"data":` + data + `}`
}

func failResult(reason, message string) string {
	b, _ := json.Marshal(map[string]interface{}{
		"schema": "openova.io/vmcopy-result/v1", "command": "describe-refs", "ok": false, "seconds": 0.4, "disks": []interface{}{},
		"error": map[string]string{"reason": reason, "message": message},
	})
	return string(b)
}

type env struct {
	t    *testing.T
	c    client.Client
	nr   *NetworkMapReconciler
	sr   *StorageMapReconciler
	now  time.Time
	uids int
	// writes are the writes of the reconcilers, "verb Kind" each.
	writes    []string
	recording bool
	// get, list, create and status, when set, answer a Get, a List, a Create
	// and a status update before the fake client does; nil lets the fake
	// client answer.
	get    func(obj client.Object) error
	list   func(list client.ObjectList) error
	create func(obj client.Object) error
	status func(obj client.Object) error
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
	e := &env{t: t, now: t0}
	record := func(verb string, obj client.Object) {
		if e.recording {
			e.writes = append(e.writes, verb+" "+reflect.TypeOf(obj).Elem().Name())
		}
	}
	e.c = fake.NewClientBuilder().
		WithScheme(s).
		WithObjects(objs...).
		WithStatusSubresource(&migrationv1alpha1.NetworkMap{}, &migrationv1alpha1.StorageMap{}).
		WithIndex(&migrationv1alpha1.NetworkMap{}, ProviderField, mapProvider).
		WithIndex(&migrationv1alpha1.StorageMap{}, ProviderField, mapProvider).
		WithIndex(&migrationv1alpha1.StorageMap{}, StorageClassField, storageClasses).
		WithInterceptorFuncs(interceptor.Funcs{
			// The fake client assigns no UID; the API server does, and a pod
			// is matched to its Job by the Job's UID.
			Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				record("create", obj)
				if e.create != nil {
					if err := e.create(obj); err != nil {
						return err
					}
				}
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
			Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
				record("patch", obj)
				return c.Patch(ctx, obj, patch, opts...)
			},
			Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
				record("delete", obj)
				return c.Delete(ctx, obj, opts...)
			},
			DeleteAllOf: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteAllOfOption) error {
				record("deleteAllOf", obj)
				return c.DeleteAllOf(ctx, obj, opts...)
			},
			SubResourceCreate: func(ctx context.Context, c client.Client, sub string, obj client.Object, subObj client.Object, opts ...client.SubResourceCreateOption) error {
				record(sub+" create", obj)
				return c.SubResource(sub).Create(ctx, obj, subObj, opts...)
			},
			SubResourceUpdate: func(ctx context.Context, c client.Client, sub string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
				record(sub, obj)
				if e.status != nil {
					if err := e.status(obj); err != nil {
						return err
					}
				}
				return c.SubResource(sub).Update(ctx, obj, opts...)
			},
			SubResourcePatch: func(ctx context.Context, c client.Client, sub string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
				record(sub+" patch", obj)
				return c.SubResource(sub).Patch(ctx, obj, patch, opts...)
			},
		}).
		Build()
	cfg := Config{Namespace: testNS, WorkerImage: testWorker, WorkerPool: "migration"}
	now := func() time.Time { return e.now }
	e.nr = &NetworkMapReconciler{Client: e.c, Pods: e.c, Config: cfg, Now: now}
	e.sr = &StorageMapReconciler{Client: e.c, Pods: e.c, Config: cfg, Now: now}
	return e
}

func readyProvider() *migrationv1alpha1.SourceProvider {
	return &migrationv1alpha1.SourceProvider{
		ObjectMeta: metav1.ObjectMeta{Namespace: testNS, Name: "vc", UID: "sp-uid", Generation: 1},
		Spec: migrationv1alpha1.SourceProviderSpec{
			Type:        migrationv1alpha1.SourceProviderTypeVSphere,
			URL:         testURL,
			Thumbprint:  testThumb,
			Credentials: &migrationv1alpha1.SourceCredentials{Name: "vc", Epoch: 3},
		},
		Status: migrationv1alpha1.SourceProviderStatus{Conditions: []metav1.Condition{{
			Type: ConditionReady, Status: metav1.ConditionTrue, ObservedGeneration: 1,
			Reason: "Connected", Message: "signed in", LastTransitionTime: metav1.NewTime(t0.Add(-time.Hour)),
		}}},
	}
}

func storageClass(name string) *storagev1.StorageClass {
	return &storagev1.StorageClass{ObjectMeta: metav1.ObjectMeta{Name: name}, Provisioner: "csi.example.test"}
}

// run reconciles one map and records the writes the reconciler makes. A
// reconcile never asks to run again later: nothing resolves on a timer.
func (e *env) run(r reconcile.Reconciler, ns, name string) error {
	e.t.Helper()
	e.writes = nil
	e.recording = true
	res, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: ns, Name: name}})
	e.recording = false
	if res != (ctrl.Result{}) {
		e.t.Errorf("Reconcile asked for %+v; a map is never resolved on a timer", res)
	}
	return err
}

func (e *env) reconcile(r reconcile.Reconciler, name string) {
	e.t.Helper()
	if err := e.run(r, testNS, name); err != nil {
		e.t.Fatalf("Reconcile %s: %v", name, err)
	}
}

func (e *env) wantWrites(want ...string) {
	e.t.Helper()
	if !reflect.DeepEqual(e.writes, want) && (len(e.writes) > 0 || len(want) > 0) {
		e.t.Errorf("writes %q; want %q", e.writes, want)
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

func (e *env) job(name string) *batchv1.Job {
	e.t.Helper()
	job := &batchv1.Job{}
	if err := e.c.Get(context.Background(), client.ObjectKey{Namespace: testNS, Name: name}, job); err != nil {
		e.t.Fatalf("job %s: %v", name, err)
	}
	return job
}

// resultPod is the pod the job controller starts for the Job name, its vmcopy
// container finished with message.
func (e *env) resultPod(name, message string) *corev1.Pod {
	e.t.Helper()
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
		Namespace: testNS, Name: name + "-pod",
		Labels:            map[string]string{jobNameLabel: name, controllerUIDLabel: string(e.job(name).UID)},
		CreationTimestamp: metav1.NewTime(e.now),
	}}
	code := int32(0)
	if !strings.Contains(message, `"ok":true`) {
		code = 1
	}
	pod.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: jobs.Container, State: corev1.ContainerState{
		Terminated: &corev1.ContainerStateTerminated{ExitCode: code, Message: message},
	}}}
	return pod
}

// addPod stores pod with its status: the fake client drops the status of a
// kind with a status subresource on create.
func (e *env) addPod(pod *corev1.Pod) {
	e.t.Helper()
	ctx := context.Background()
	status := pod.Status
	if err := e.c.Create(ctx, pod); err != nil {
		e.t.Fatal(err)
	}
	pod.Status = status
	if err := e.c.Status().Update(ctx, pod); err != nil {
		e.t.Fatal(err)
	}
}

// finish plays the job controller: the Job name ran one pod that ended with
// message, and the Job completed or failed with it.
func (e *env) finish(name, message string) {
	e.t.Helper()
	e.addPod(e.resultPod(name, message))
	e.failJob(name, strings.Contains(message, `"ok":true`))
}

func (e *env) failJob(name string, complete bool) {
	e.t.Helper()
	typ := batchv1.JobFailed
	if complete {
		typ = batchv1.JobComplete
	}
	e.jobConditions(name, batchv1.JobCondition{Type: typ, Status: corev1.ConditionTrue})
}

// jobConditions writes the conditions of the Job name.
func (e *env) jobConditions(name string, conds ...batchv1.JobCondition) {
	e.t.Helper()
	job := e.job(name)
	job.Status.Conditions = conds
	if err := e.c.Status().Update(context.Background(), job); err != nil {
		e.t.Fatal(err)
	}
}

// expire plays the TTL controller: the Job and its pods are gone.
func (e *env) expire(name string) {
	e.t.Helper()
	ctx := context.Background()
	if err := e.c.Delete(ctx, e.job(name)); err != nil {
		e.t.Fatal(err)
	}
	if err := e.c.DeleteAllOf(ctx, &corev1.Pod{}, client.InNamespace(testNS)); err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) update(obj client.Object) {
	e.t.Helper()
	if err := e.c.Update(context.Background(), obj); err != nil {
		e.t.Fatal(err)
	}
}

// want is the Ready condition a map must carry.
type want struct {
	status  metav1.ConditionStatus
	reason  string
	message string
}

func checkReady(t *testing.T, conds []metav1.Condition, gen int64, at time.Time, w want) {
	t.Helper()
	if len(conds) != 1 {
		t.Fatalf("conditions %+v; want only Ready", conds)
	}
	c := meta.FindStatusCondition(conds, ConditionReady)
	if c == nil {
		t.Fatalf("no Ready condition in %+v", conds)
	}
	if c.Status != w.status || c.Reason != w.reason || c.Message != w.message || c.ObservedGeneration != gen || !c.LastTransitionTime.Time.Equal(at) {
		t.Errorf("Ready = %s %s %q (generation %d, at %s); want %s %s %q (generation %d, at %s)",
			c.Status, c.Reason, c.Message, c.ObservedGeneration, c.LastTransitionTime.UTC(), w.status, w.reason, w.message, gen, at)
	}
}

func TestProviderMustBeReadyAtItsGeneration(t *testing.T) {
	deleted := metav1.NewTime(t0)
	cases := []struct {
		name     string
		provider func() *migrationv1alpha1.SourceProvider
		reason   func(networks bool) string
		message  string
	}{
		{"missing", nil, nil, "provider vc does not exist"},
		{"not ready", func() *migrationv1alpha1.SourceProvider {
			sp := readyProvider()
			sp.Status.Conditions[0].Status, sp.Status.Conditions[0].Reason, sp.Status.Conditions[0].Message = metav1.ConditionFalse, "LoginFailed", "refused"
			return sp
		}, nil, "provider vc is not Ready: LoginFailed: refused"},
		{"checking", func() *migrationv1alpha1.SourceProvider {
			sp := readyProvider()
			sp.Status.Conditions[0].Status, sp.Status.Conditions[0].Reason = metav1.ConditionUnknown, "Pending"
			sp.Status.Conditions[0].Message = "the ping Job runs"
			return sp
		}, nil, "provider vc is not Ready: Pending: the ping Job runs"},
		{"old generation", func() *migrationv1alpha1.SourceProvider {
			sp := readyProvider()
			sp.Generation = 2
			return sp
		}, nil, "provider vc has not been checked at its generation 2 yet"},
		{"no condition", func() *migrationv1alpha1.SourceProvider {
			sp := readyProvider()
			sp.Status.Conditions = nil
			return sp
		}, nil, "provider vc has not been checked at its generation 1 yet"},
		{"being deleted", func() *migrationv1alpha1.SourceProvider {
			sp := readyProvider()
			sp.DeletionTimestamp, sp.Finalizers = &deleted, []string{"migration.openova.io/test"}
			return sp
		}, nil, "provider vc is being deleted"},
		{"image", func() *migrationv1alpha1.SourceProvider {
			sp := readyProvider()
			sp.Spec.Type = migrationv1alpha1.SourceProviderTypeImage
			return sp
		}, func(networks bool) string {
			if networks {
				return migrationv1alpha1.ReasonSourceNetworkNotFound
			}
			return migrationv1alpha1.ReasonDatastoreNotFound
		}, "provider vc is of type image: it has no vSphere %s to look up"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			objs := []client.Object{networkMap(), storageMap(), storageClass("fast"), storageClass("slow")}
			if c.provider != nil {
				objs = append(objs, c.provider())
			}
			e := newEnv(t, objs...)
			reason := func(networks bool) string { return migrationv1alpha1.ReasonProviderNotReady }
			if c.reason != nil {
				reason = c.reason
			}
			message := func(what string) string {
				if strings.Contains(c.message, "%s") {
					return fmt.Sprintf(c.message, what)
				}
				return c.message
			}
			e.reconcile(e.nr, "nm")
			e.wantWrites("status NetworkMap")
			nm := e.networkMap()
			checkReady(t, nm.Status.Conditions, 1, t0, want{metav1.ConditionFalse, reason(true), message("networks")})
			if nm.Status.Resolved != nil || nm.Status.ObservedGeneration != 1 {
				t.Errorf("resolved %+v, observed generation %d; want none and 1", nm.Status.Resolved, nm.Status.ObservedGeneration)
			}
			e.reconcile(e.sr, "sm")
			e.wantWrites("status StorageMap")
			checkReady(t, e.storageMap().Status.Conditions, 1, t0, want{metav1.ConditionFalse, reason(false), message("datastores")})
			if names := e.jobNames(); len(names) != 0 {
				t.Errorf("jobs %v; a provider that is not Ready runs none", names)
			}
		})
	}
}

func TestFailedReadsAreErrorsNotVerdicts(t *testing.T) {
	unavailable := apierrors.NewServiceUnavailable("etcd is down")
	// failOn fails every call on an object of the type of sample.
	failOn := func(sample client.Object) func(obj client.Object) error {
		return func(obj client.Object) error {
			if reflect.TypeOf(obj) == reflect.TypeOf(sample) {
				return unavailable
			}
			return nil
		}
	}
	cases := []struct {
		name string
		// started reconciles each map once before the failure: its Job exists.
		started bool
		arm     func(e *env)
		// writes are the writes made before the failure, kind the map's kind.
		writes func(kind string) []string
	}{
		{"provider", false, func(e *env) { e.get = failOn(&migrationv1alpha1.SourceProvider{}) }, nil},
		{"job", false, func(e *env) { e.get = failOn(&batchv1.Job{}) }, nil},
		{"job create", false, func(e *env) { e.create = failOn(&batchv1.Job{}) },
			func(string) []string { return []string{"create Job"} }},
		{"pods of the job", true, func(e *env) {
			e.list = func(list client.ObjectList) error {
				if _, ok := list.(*corev1.PodList); ok {
					return unavailable
				}
				return nil
			}
		}, nil},
		{"status", false, func(e *env) { e.status = func(client.Object) error { return unavailable } },
			func(kind string) []string { return []string{"create Job", "status " + kind} }},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e := newEnv(t, readyProvider(), networkMap(), storageMap(), storageClass("fast"), storageClass("slow"))
			maps := []struct {
				name, kind string
				r          reconcile.Reconciler
			}{{"nm", "NetworkMap", e.nr}, {"sm", "StorageMap", e.sr}}
			if c.started {
				for _, m := range maps {
					e.reconcile(m.r, m.name)
				}
			}
			c.arm(e)
			for _, m := range maps {
				if err := e.run(m.r, testNS, m.name); !errors.Is(err, unavailable) {
					t.Errorf("%s: Reconcile error %v; want %v", m.name, err, unavailable)
				}
				var want []string
				if c.writes != nil {
					want = c.writes(m.kind)
				}
				e.wantWrites(want...)
			}
		})
	}
}

func TestAJobAnotherReconcileStartedIsNotAnError(t *testing.T) {
	// The cache has not seen the Job yet that a reconcile before this one
	// created: the create answers AlreadyExists and the Job counts as started.
	e := newEnv(t, readyProvider(), networkMap())
	e.reconcile(e.nr, "nm")
	before := e.job(nmJob)
	e.get = func(obj client.Object) error {
		if _, ok := obj.(*batchv1.Job); ok {
			return apierrors.NewNotFound(batchv1.Resource("jobs"), nmJob)
		}
		return nil
	}
	e.now = t0.Add(time.Minute)
	if err := e.run(e.nr, testNS, "nm"); err != nil {
		t.Fatalf("Reconcile: %v; want no error when the Job exists already", err)
	}
	e.wantWrites("create Job")
	checkReady(t, e.networkMap().Status.Conditions, 1, t0, want{metav1.ConditionUnknown, ReasonPending, "the describe-refs Job " + nmJob + " was started"})
	e.get = nil
	if after := e.job(nmJob); after.UID != before.UID || !reflect.DeepEqual(e.jobNames(), []string{nmJob}) {
		t.Errorf("job %s (uid %s), jobs %v; want the first Job %s only", after.Name, after.UID, e.jobNames(), before.UID)
	}
}

func TestMapsOutsideTheNamespaceAreLeftAlone(t *testing.T) {
	nm, sm := networkMap(), storageMap()
	nm.Namespace, sm.Namespace = "elsewhere", "elsewhere"
	e := newEnv(t, readyProvider(), nm, sm, storageClass("fast"), storageClass("slow"))
	for kind, r := range map[string]reconcile.Reconciler{"nm": e.nr, "sm": e.sr} {
		if err := e.run(r, "elsewhere", kind); err != nil {
			t.Fatal(err)
		}
		e.wantWrites()
		if err := e.run(r, testNS, "gone"); err != nil {
			t.Errorf("a map that is gone: %v", err)
		}
		e.wantWrites()
	}
	if names := e.jobNames(); len(names) != 0 {
		t.Errorf("jobs %v; want none", names)
	}
}

func TestIndexesAndWatchesFindTheMapsThatNameAnObject(t *testing.T) {
	other := networkMap()
	other.Name, other.Spec.Provider = "nm-other", "vc-2"
	elsewhere := networkMap()
	elsewhere.Namespace = "elsewhere"
	fastOnly := storageMap()
	fastOnly.Name = "sm-fast"
	fastOnly.Spec.Map = fastOnly.Spec.Map[:1]
	e := newEnv(t, networkMap(), other, elsewhere, storageMap(), fastOnly)
	ctx := context.Background()
	names := func(reqs []reconcile.Request) []string {
		var out []string
		for _, r := range reqs {
			out = append(out, r.Namespace+"/"+r.Name)
		}
		sort.Strings(out)
		return out
	}
	sp := readyProvider()
	spElsewhere := readyProvider()
	spElsewhere.Namespace = "elsewhere"
	for _, c := range []struct {
		name string
		got  []reconcile.Request
		want []string
	}{
		{"network maps of vc", e.nr.forProvider(ctx, sp), []string{testNS + "/nm"}},
		{"network maps of a provider elsewhere", e.nr.forProvider(ctx, spElsewhere), nil},
		{"storage maps of vc", e.sr.forProvider(ctx, sp), []string{testNS + "/sm", testNS + "/sm-fast"}},
		{"storage maps of class fast", e.sr.forStorageClass(ctx, storageClass("fast")), []string{testNS + "/sm", testNS + "/sm-fast"}},
		{"storage maps of class slow", e.sr.forStorageClass(ctx, storageClass("slow")), []string{testNS + "/sm"}},
		{"storage maps of class gold", e.sr.forStorageClass(ctx, storageClass("gold")), nil},
	} {
		if got := names(c.got); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: %v; want %v", c.name, got, c.want)
		}
	}
	// A list that fails finds no map and says why in the log.
	var logged []string
	lctx := ctrl.LoggerInto(ctx, funcr.New(func(_, args string) { logged = append(logged, args) }, funcr.Options{}))
	e.list = func(client.ObjectList) error { return apierrors.NewServiceUnavailable("etcd is down") }
	for name, got := range map[string][]reconcile.Request{
		"network maps of vc":         e.nr.forProvider(lctx, sp),
		"storage maps of vc":         e.sr.forProvider(lctx, sp),
		"storage maps of class fast": e.sr.forStorageClass(lctx, storageClass("fast")),
	} {
		if got != nil {
			t.Errorf("%s when the list fails: %v; want none", name, names(got))
		}
	}
	e.list = nil
	if len(logged) != 3 {
		t.Errorf("logged %q; want the three failed lists", logged)
	}
	for _, l := range logged {
		if !strings.Contains(l, "the maps that name an object could not be listed") || !strings.Contains(l, "etcd is down") {
			t.Errorf("logged %q; want the failed list and its error", l)
		}
	}
	for _, c := range []struct {
		name string
		got  []string
		want []string
	}{
		{"provider of a network map", mapProvider(other), []string{"vc-2"}},
		{"provider of a storage map", mapProvider(storageMap()), []string{"vc"}},
		{"provider of a StorageClass", mapProvider(storageClass("fast")), nil},
		{"classes of a storage map", storageClasses(storageMap()), []string{"fast", "slow"}},
		{"classes of a network map", storageClasses(networkMap()), nil},
	} {
		if !reflect.DeepEqual(c.got, c.want) {
			t.Errorf("%s: %v; want %v", c.name, c.got, c.want)
		}
	}
}

func TestAJobTheMapDoesNotControlGivesNoVerdict(t *testing.T) {
	e := newEnv(t, readyProvider(), networkMap())
	stray := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{Namespace: testNS, Name: nmJob}}
	if err := e.c.Create(context.Background(), stray); err != nil {
		t.Fatal(err)
	}
	e.finish(nmJob, refsResult(`{"networks":{"network-1":0,"dvportgroup-7":0},"datastores":{}}`))
	e.reconcile(e.nr, "nm")
	e.wantWrites("status NetworkMap")
	nm := e.networkMap()
	checkReady(t, nm.Status.Conditions, 1, t0, want{metav1.ConditionUnknown, ReasonSourceUnreadable, "the Job " + nmJob + " is not controlled by this map"})
	if nm.Status.Resolved != nil {
		t.Errorf("resolved %+v; want none", nm.Status.Resolved)
	}
}

// podReader is an API reader that knows only pods.
type podReader struct{ pods []corev1.Pod }

func (p podReader) Get(context.Context, client.ObjectKey, client.Object, ...client.GetOption) error {
	return errors.New("the pod reader reads no single object")
}

func (p podReader) List(_ context.Context, list client.ObjectList, opts ...client.ListOption) error {
	o := (&client.ListOptions{}).ApplyOptions(opts)
	pods, ok := list.(*corev1.PodList)
	if !ok {
		return fmt.Errorf("the pod reader lists no %T", list)
	}
	for _, pod := range p.pods {
		if o.Namespace == pod.Namespace && o.LabelSelector.Matches(labels.Set(pod.Labels)) {
			pods.Items = append(pods.Items, pod)
		}
	}
	return nil
}

func TestTheResultIsReadThroughThePodReader(t *testing.T) {
	e := newEnv(t, readyProvider(), networkMap())
	e.reconcile(e.nr, "nm")
	e.nr.Pods = podReader{pods: []corev1.Pod{*e.resultPod(nmJob, refsResult(`{"networks":{"network-1":0,"dvportgroup-7":0},"datastores":{}}`))}}
	e.reconcile(e.nr, "nm")
	checkReady(t, e.networkMap().Status.Conditions, 1, t0, want{metav1.ConditionTrue, ReasonReady, answered(nmJob) + "every source network exists"})
}

func TestLongMessageIsCutOnARuneBoundary(t *testing.T) {
	sp := readyProvider()
	sp.Status.Conditions[0].Status, sp.Status.Conditions[0].Reason = metav1.ConditionFalse, "LoginFailed"
	sp.Status.Conditions[0].Message = strings.Repeat("é", 600)
	e := newEnv(t, sp, networkMap())
	e.reconcile(e.nr, "nm")
	full := "provider vc is not Ready: LoginFailed: " + sp.Status.Conditions[0].Message
	got := meta.FindStatusCondition(e.networkMap().Status.Conditions, ConditionReady).Message
	if len(got) != 999 || !utf8.ValidString(got) || !strings.HasPrefix(full, got) {
		t.Errorf("message of %d bytes (valid UTF-8 %v); want the first 999 bytes of the full message", len(got), utf8.ValidString(got))
	}
}
