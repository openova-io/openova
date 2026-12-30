package provider

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/yaml"

	migrationv1alpha1 "github.com/openova-io/openova/products/vm-migration/api/v1alpha1"
)

const (
	testNS      = "vm-migration-system"
	testURL     = "https://vc.example.test/sdk"
	testThumb   = "AA:BB:CC:DD:EE:FF:00:11:22:33:44:55:66:77:88:99:AA:BB:CC:DD"
	testLibrary = "registry.example.test/vm-migration/disk-library@" + testDigest
	testWorker  = "registry.example.test/vm-migration/vmcopy@sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	// The ping Job names of generations 1 and 2 of provider vc: the first
	// 10 hex digits of the SHA-256 of "vc/1" and "vc/2" (sha256sum).
	pingJobGen1 = "mig-8953356dc9-ping"
	pingJobGen2 = "mig-84df268826-ping"

	okResult = `{"schema":"openova.io/vmcopy-result/v1","command":"ping","ok":true,"seconds":1.5,"disks":[],` +
		`"data":{"product":"VMware vCenter Server 8.0.3 build-24322831","instanceUUID":"4c4c4544-0000-1000-8000-000000000001"}}`
)

var t0 = time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)

func failResult(reason, message string) string {
	b, _ := json.Marshal(map[string]interface{}{
		"schema": "openova.io/vmcopy-result/v1", "command": "ping", "ok": false, "seconds": 0.4, "disks": []interface{}{},
		"error": map[string]string{"reason": reason, "message": message},
	})
	return string(b)
}

type stubLibrary struct {
	present bool
	err     error
	calls   []Reference
}

func (s *stubLibrary) Present(_ context.Context, ref Reference) (bool, error) {
	s.calls = append(s.calls, ref)
	return s.present, s.err
}

type env struct {
	t            *testing.T
	c            client.Client
	r            *Reconciler
	lib          *stubLibrary
	now          time.Time
	statusWrites int
	uids         int
	// get, when set, answers a Get before the fake client does; it returns
	// nil to let the fake client answer.
	get func(obj client.Object) error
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
	e := &env{t: t, lib: &stubLibrary{present: true}, now: t0}
	e.c = fake.NewClientBuilder().
		WithScheme(s).
		WithObjects(objs...).
		WithStatusSubresource(&migrationv1alpha1.SourceProvider{}).
		WithInterceptorFuncs(interceptor.Funcs{
			// The fake client assigns no UID; the API server does, and the
			// reconciler matches a ping pod to its Job by the Job's UID.
			Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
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
			SubResourceUpdate: func(ctx context.Context, c client.Client, sub string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
				if _, ok := obj.(*migrationv1alpha1.SourceProvider); ok {
					e.statusWrites++
				}
				return c.SubResource(sub).Update(ctx, obj, opts...)
			},
		}).
		Build()
	e.r = &Reconciler{
		Client:  e.c,
		Config:  Config{Namespace: testNS, RegistryHost: "registry.example.test", WorkerImage: testWorker, WorkerPool: "migration"},
		Library: e.lib,
		Now:     func() time.Time { return e.now },
	}
	return e
}

func vsphereProvider() *migrationv1alpha1.SourceProvider {
	return &migrationv1alpha1.SourceProvider{
		ObjectMeta: metav1.ObjectMeta{Namespace: testNS, Name: "vc", Generation: 1, CreationTimestamp: metav1.NewTime(t0.Add(-time.Hour))},
		Spec: migrationv1alpha1.SourceProviderSpec{
			Type:         migrationv1alpha1.SourceProviderTypeVSphere,
			URL:          testURL,
			Thumbprint:   testThumb,
			Credentials:  &migrationv1alpha1.SourceCredentials{Name: "vc", Epoch: 3},
			DiskLibrary:  &migrationv1alpha1.DiskLibrary{Image: testLibrary},
			NetworkCIDRs: []string{"10.1.0.0/24"},
		},
	}
}

func (e *env) reconcileNamed(ns, name string) ctrl.Result {
	e.t.Helper()
	res, err := e.r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: ns, Name: name}})
	if err != nil {
		e.t.Fatalf("Reconcile: %v", err)
	}
	return res
}

func (e *env) reconcile() ctrl.Result {
	e.t.Helper()
	return e.reconcileNamed(testNS, "vc")
}

func (e *env) provider() *migrationv1alpha1.SourceProvider {
	e.t.Helper()
	sp := &migrationv1alpha1.SourceProvider{}
	if err := e.c.Get(context.Background(), client.ObjectKey{Namespace: testNS, Name: "vc"}, sp); err != nil {
		e.t.Fatal(err)
	}
	return sp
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

// addPod plays the job controller: it starts a pod of the Job with the given
// container state, labelled with the Job's name and UID as the job controller
// labels it. An option changes the pod before it is stored.
func (e *env) addPod(jobName, podName, label string, created time.Time, state corev1.ContainerState, opts ...func(*corev1.Pod)) {
	e.t.Helper()
	uidLabel := controllerUIDLabel
	if label == legacyJobNameLabel {
		uidLabel = legacyControllerUIDLabel
	}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
		Namespace: testNS, Name: podName,
		Labels:            map[string]string{label: jobName, uidLabel: string(e.job(jobName).UID)},
		CreationTimestamp: metav1.NewTime(created),
	}}
	pod.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: "vmcopy", State: state}}
	for _, opt := range opts {
		opt(pod)
	}
	status := pod.Status
	ctx := context.Background()
	if err := e.c.Create(ctx, pod); err != nil {
		e.t.Fatal(err)
	}
	pod.Status = status
	if err := e.c.Status().Update(ctx, pod); err != nil {
		e.t.Fatal(err)
	}
}

func terminated(message string) corev1.ContainerState {
	code := int32(0)
	if !strings.Contains(message, `"ok":true`) {
		code = 1
	}
	return corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: code, Message: message}}
}

var waitingMount = corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "ContainerCreating"}}

func (e *env) failJob(name string) {
	e.t.Helper()
	job := e.job(name)
	job.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobFailed, Status: corev1.ConditionTrue, Reason: "DeadlineExceeded"}}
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

type cond struct {
	status metav1.ConditionStatus
	reason string
}

func (e *env) wantConditions(want map[string]cond) *migrationv1alpha1.SourceProvider {
	e.t.Helper()
	sp := e.provider()
	if len(sp.Status.Conditions) != len(want) {
		e.t.Errorf("conditions %+v; want %d", sp.Status.Conditions, len(want))
	}
	for typ, w := range want {
		c := meta.FindStatusCondition(sp.Status.Conditions, typ)
		if c == nil {
			e.t.Errorf("condition %s is missing", typ)
			continue
		}
		if c.Status != w.status || c.Reason != w.reason {
			e.t.Errorf("condition %s = %s/%s (%q); want %s/%s", typ, c.Status, c.Reason, c.Message, w.status, w.reason)
		}
		if c.ObservedGeneration != sp.Generation {
			e.t.Errorf("condition %s observed generation %d; want %d", typ, c.ObservedGeneration, sp.Generation)
		}
	}
	if sp.Status.ObservedGeneration != sp.Generation {
		e.t.Errorf("status.observedGeneration %d; want %d", sp.Status.ObservedGeneration, sp.Generation)
	}
	return sp
}

func message(sp *migrationv1alpha1.SourceProvider, typ string) string {
	if c := meta.FindStatusCondition(sp.Status.Conditions, typ); c != nil {
		return c.Message
	}
	return ""
}

func TestVSphereProviderBecomesReadyThroughThePingJob(t *testing.T) {
	e := newEnv(t, vsphereProvider())

	if res := e.reconcile(); res.RequeueAfter != time.Minute {
		t.Errorf("first pass requeue %s; want 1m while the ping runs", res.RequeueAfter)
	}
	if got := e.jobNames(); !reflect.DeepEqual(got, []string{pingJobGen1}) {
		t.Fatalf("jobs %v; want [%s]", got, pingJobGen1)
	}
	job := e.job(pingJobGen1)
	pod := job.Spec.Template.Spec
	if got := pod.Containers[0].Args; !reflect.DeepEqual(got, []string{"ping", "--provider-url", testURL, "--thumbprint", testThumb}) {
		t.Errorf("args %q", got)
	}
	if pod.Containers[0].Image != testWorker || pod.ServiceAccountName != "vm-migration-worker" {
		t.Errorf("image %q service account %q", pod.Containers[0].Image, pod.ServiceAccountName)
	}
	if l := job.Spec.Template.Labels; l["migration.openova.io/role"] != "source" || l["migration.openova.io/provider"] != "vc" {
		t.Errorf("pod labels %v; want role source and provider vc", l)
	}
	if job.Spec.ActiveDeadlineSeconds == nil || *job.Spec.ActiveDeadlineSeconds != 600 {
		t.Errorf("activeDeadlineSeconds %v; want 600", job.Spec.ActiveDeadlineSeconds)
	}
	if owner := metav1.GetControllerOf(job); owner == nil || owner.Kind != "SourceProvider" || owner.Name != "vc" {
		t.Errorf("controller of the Job %+v; want SourceProvider vc", owner)
	}
	e.wantConditions(map[string]cond{
		migrationv1alpha1.ConditionConnected:      {metav1.ConditionUnknown, "Pending"},
		migrationv1alpha1.ConditionLibraryPresent: {metav1.ConditionTrue, "ImageFound"},
		"Ready": {metav1.ConditionUnknown, "Pending"},
	})
	if want := []Reference{{"registry.example.test", "vm-migration/disk-library", testDigest}}; !reflect.DeepEqual(e.lib.calls, want) {
		t.Errorf("library checks %+v; want %+v", e.lib.calls, want)
	}

	e.addPod(pingJobGen1, "ping-pod", "batch.kubernetes.io/job-name", t0, terminated(okResult))
	if res := e.reconcile(); res.RequeueAfter != 0 {
		t.Errorf("requeue %s after the verdict; want none", res.RequeueAfter)
	}
	sp := e.wantConditions(map[string]cond{
		migrationv1alpha1.ConditionConnected:      {metav1.ConditionTrue, "SignedIn"},
		migrationv1alpha1.ConditionLibraryPresent: {metav1.ConditionTrue, "ImageFound"},
		"Ready": {metav1.ConditionTrue, "Ready"},
	})
	if sp.Status.Product != "VMware vCenter Server 8.0.3 build-24322831" || sp.Status.InstanceUUID != "4c4c4544-0000-1000-8000-000000000001" {
		t.Errorf("product %q instance %q", sp.Status.Product, sp.Status.InstanceUUID)
	}
	if len(e.lib.calls) != 1 {
		t.Errorf("the library was checked %d times; a found image is not checked again in the same generation", len(e.lib.calls))
	}

	// The Job expires: the verdict stays and no new ping starts.
	e.expire(pingJobGen1)
	writes := e.statusWrites
	e.reconcile()
	if got := e.jobNames(); len(got) != 0 {
		t.Errorf("jobs %v after the verdict; want none", got)
	}
	e.wantConditions(map[string]cond{
		migrationv1alpha1.ConditionConnected:      {metav1.ConditionTrue, "SignedIn"},
		migrationv1alpha1.ConditionLibraryPresent: {metav1.ConditionTrue, "ImageFound"},
		"Ready": {metav1.ConditionTrue, "Ready"},
	})
	if e.statusWrites != writes {
		t.Errorf("%d status writes on a pass that changed nothing", e.statusWrites-writes)
	}

	// A new generation pings again: until it signs in, the product and
	// instance UUID of the earlier generation are gone.
	sp = e.provider()
	sp.Spec.URL = "https://vc2.example.test/sdk"
	sp.Generation = 2
	if err := e.c.Update(context.Background(), sp); err != nil {
		t.Fatal(err)
	}
	e.reconcile()
	sp = e.wantConditions(map[string]cond{
		migrationv1alpha1.ConditionConnected:      {metav1.ConditionUnknown, "Pending"},
		migrationv1alpha1.ConditionLibraryPresent: {metav1.ConditionTrue, "ImageFound"},
		"Ready": {metav1.ConditionUnknown, "Pending"},
	})
	if sp.Status.Product != "" || sp.Status.InstanceUUID != "" {
		t.Errorf("product %q instance %q while generation 2 is pinged", sp.Status.Product, sp.Status.InstanceUUID)
	}
}

func TestPingVerdicts(t *testing.T) {
	for _, c := range []struct {
		name       string
		message    string
		wantReason string
		wantText   string
	}{
		{"thumbprint", failResult("ThumbprintMismatch", "the server certificate has thumbprint 11:22"), "ThumbprintMismatch", "the server certificate has thumbprint 11:22"},
		{"login", failResult("LoginFailed", "Cannot complete login due to an incorrect user name or password."), "LoginFailed", "Cannot complete login due to an incorrect user name or password."},
		{"certificate", failResult("CertificateNotTrusted", "x509: certificate signed by unknown authority"), "CertificateNotTrusted", "x509: certificate signed by unknown authority"},
		{"other reason", failResult("ReadFailed", "dial tcp 10.1.0.5:443: i/o timeout"), "Unreachable", "dial tcp 10.1.0.5:443: i/o timeout"},
		{"ok without data", `{"schema":"openova.io/vmcopy-result/v1","command":"ping","ok":true,"seconds":1,"disks":[],"data":"vCenter"}`, "Unreachable", "the ping result carries no product"},
		{"not a result", "panic: runtime error", "Unreachable", "left no result"},
		{"other schema", `{"schema":"openova.io/vmcopy-result/v0","ok":true}`, "Unreachable", "left no result"},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newEnv(t, vsphereProvider())
			e.reconcile()
			e.staleProduct()
			e.addPod(pingJobGen1, "ping-pod", "batch.kubernetes.io/job-name", t0, terminated(c.message))
			if res := e.reconcile(); res.RequeueAfter != 0 {
				t.Errorf("requeue %s; want none", res.RequeueAfter)
			}
			sp := e.wantConditions(map[string]cond{
				migrationv1alpha1.ConditionConnected:      {metav1.ConditionFalse, c.wantReason},
				migrationv1alpha1.ConditionLibraryPresent: {metav1.ConditionTrue, "ImageFound"},
				"Ready": {metav1.ConditionFalse, c.wantReason},
			})
			for _, typ := range []string{migrationv1alpha1.ConditionConnected, "Ready"} {
				if got := message(sp, typ); !strings.Contains(got, c.wantText) {
					t.Errorf("%s message %q; want it to contain %q", typ, got, c.wantText)
				}
			}
			if sp.Status.Product != "" || sp.Status.InstanceUUID != "" {
				t.Errorf("product %q instance %q on a failed ping", sp.Status.Product, sp.Status.InstanceUUID)
			}
		})
	}

	t.Run("refused login and absent library", func(t *testing.T) {
		e := newEnv(t, vsphereProvider())
		e.lib.present = false
		e.reconcile()
		e.addPod(pingJobGen1, "ping-pod", "batch.kubernetes.io/job-name", t0, terminated(failResult("LoginFailed", "refused")))
		e.reconcile()
		e.wantConditions(map[string]cond{
			migrationv1alpha1.ConditionConnected:      {metav1.ConditionFalse, "LoginFailed"},
			migrationv1alpha1.ConditionLibraryPresent: {metav1.ConditionFalse, "LibraryImageMissing"},
			"Ready": {metav1.ConditionFalse, "LoginFailed"},
		})
	})

	t.Run("long message", func(t *testing.T) {
		// 999 bytes, then a rune of two bytes across the cap of 1000.
		long := strings.Repeat("a", 999) + "é" + strings.Repeat("b", 100)
		e := newEnv(t, vsphereProvider())
		e.reconcile()
		e.addPod(pingJobGen1, "ping-pod", "batch.kubernetes.io/job-name", t0, terminated(failResult("LoginFailed", long)))
		e.reconcile()
		sp := e.provider()
		for _, typ := range []string{migrationv1alpha1.ConditionConnected, "Ready"} {
			got := message(sp, typ)
			if got != strings.Repeat("a", 999) {
				t.Errorf("%s message of %d bytes (valid UTF-8 %v); want the 999 bytes before the rune the cap would split",
					typ, len(got), utf8.ValidString(got))
			}
		}
	})
}

// staleProduct leaves a product and instance UUID in the status, as an
// earlier pass that signed in would have.
func (e *env) staleProduct() {
	e.t.Helper()
	sp := e.provider()
	sp.Status.Product, sp.Status.InstanceUUID = "VMware vCenter Server 7.0.3", "4c4c4544-0000-1000-8000-000000000009"
	if err := e.c.Status().Update(context.Background(), sp); err != nil {
		e.t.Fatal(err)
	}
}

func TestRefusedLoginWaitsForANewGeneration(t *testing.T) {
	e := newEnv(t, vsphereProvider())
	e.reconcile()
	e.addPod(pingJobGen1, "ping-pod", "batch.kubernetes.io/job-name", t0, terminated(failResult("ThumbprintMismatch", "thumbprint differs")))
	e.reconcile()
	e.expire(pingJobGen1)
	e.reconcile()
	if got := e.jobNames(); len(got) != 0 {
		t.Fatalf("jobs %v; a refused login is not tried again in the same generation", got)
	}

	sp := e.provider()
	sp.Spec.Thumbprint = "11:22:33:44:55:66:77:88:99:00:AA:BB:CC:DD:EE:FF:11:22:33:44"
	sp.Generation = 2
	if err := e.c.Update(context.Background(), sp); err != nil {
		t.Fatal(err)
	}
	if res := e.reconcile(); res.RequeueAfter != time.Minute {
		t.Errorf("requeue %s; want 1m", res.RequeueAfter)
	}
	if got := e.jobNames(); !reflect.DeepEqual(got, []string{pingJobGen2}) {
		t.Fatalf("jobs %v; want [%s]", got, pingJobGen2)
	}
	if got := e.job(pingJobGen2).Spec.Template.Spec.Containers[0].Args[4]; got != sp.Spec.Thumbprint {
		t.Errorf("the new ping checks thumbprint %q; want %q", got, sp.Spec.Thumbprint)
	}
	e.wantConditions(map[string]cond{
		migrationv1alpha1.ConditionConnected:      {metav1.ConditionUnknown, "Pending"},
		migrationv1alpha1.ConditionLibraryPresent: {metav1.ConditionTrue, "ImageFound"},
		"Ready": {metav1.ConditionUnknown, "Pending"},
	})
}

func TestUnreachableIsPingedAgainWhenTheJobExpires(t *testing.T) {
	e := newEnv(t, vsphereProvider())
	e.reconcile()
	e.addPod(pingJobGen1, "ping-pod", "batch.kubernetes.io/job-name", t0, terminated(""))
	e.failJob(pingJobGen1)
	e.reconcile()
	sp := e.wantConditions(map[string]cond{
		migrationv1alpha1.ConditionConnected:      {metav1.ConditionFalse, "Unreachable"},
		migrationv1alpha1.ConditionLibraryPresent: {metav1.ConditionTrue, "ImageFound"},
		"Ready": {metav1.ConditionFalse, "Unreachable"},
	})
	if got := message(sp, migrationv1alpha1.ConditionConnected); got != "the ping Job "+pingJobGen1+" finished without a result" {
		t.Errorf("message %q", got)
	}

	e.expire(pingJobGen1)
	e.reconcile()
	if got := e.jobNames(); !reflect.DeepEqual(got, []string{pingJobGen1}) {
		t.Fatalf("jobs %v; an unreachable source is pinged again", got)
	}
	e.wantConditions(map[string]cond{
		migrationv1alpha1.ConditionConnected:      {metav1.ConditionUnknown, "Pending"},
		migrationv1alpha1.ConditionLibraryPresent: {metav1.ConditionTrue, "ImageFound"},
		"Ready": {metav1.ConditionUnknown, "Pending"},
	})
}

func TestLoginNotMounted(t *testing.T) {
	e := newEnv(t, vsphereProvider())
	e.reconcile()
	e.addPod(pingJobGen1, "ping-pod", "batch.kubernetes.io/job-name", t0, waitingMount)

	e.now = t0.Add(30 * time.Second)
	if res := e.reconcile(); res.RequeueAfter != time.Minute {
		t.Errorf("requeue %s; want 1m", res.RequeueAfter)
	}
	e.wantConditions(map[string]cond{
		migrationv1alpha1.ConditionConnected:      {metav1.ConditionUnknown, "Pending"},
		migrationv1alpha1.ConditionLibraryPresent: {metav1.ConditionTrue, "ImageFound"},
		"Ready": {metav1.ConditionUnknown, "Pending"},
	})

	e.now = t0.Add(2 * time.Minute)
	if res := e.reconcile(); res.RequeueAfter != time.Minute {
		t.Errorf("requeue %s; want 1m", res.RequeueAfter)
	}
	sp := e.wantConditions(map[string]cond{
		migrationv1alpha1.ConditionConnected:      {metav1.ConditionFalse, "CredentialNotMounted"},
		migrationv1alpha1.ConditionLibraryPresent: {metav1.ConditionTrue, "ImageFound"},
		"Ready": {metav1.ConditionFalse, "CredentialNotMounted"},
	})
	if got := message(sp, "Ready"); !strings.Contains(got, "the login vc epoch 3 is not mounted from OpenBao") {
		t.Errorf("message %q does not name the login", got)
	}

	// The Job runs out of time with the pod still waiting: the reason stays.
	e.failJob(pingJobGen1)
	e.now = t0.Add(10 * time.Minute)
	if res := e.reconcile(); res.RequeueAfter != 0 {
		t.Errorf("requeue %s after the Job failed; want none", res.RequeueAfter)
	}
	e.wantConditions(map[string]cond{
		migrationv1alpha1.ConditionConnected:      {metav1.ConditionFalse, "CredentialNotMounted"},
		migrationv1alpha1.ConditionLibraryPresent: {metav1.ConditionTrue, "ImageFound"},
		"Ready": {metav1.ConditionFalse, "CredentialNotMounted"},
	})

	// When the Job expires the login is tried again, and a mounted login
	// signs in.
	e.expire(pingJobGen1)
	e.reconcile()
	if got := e.jobNames(); !reflect.DeepEqual(got, []string{pingJobGen1}) {
		t.Fatalf("jobs %v; a login not mounted is tried again", got)
	}
	e.addPod(pingJobGen1, "ping-pod-2", "batch.kubernetes.io/job-name", e.now, terminated(okResult))
	e.reconcile()
	e.wantConditions(map[string]cond{
		migrationv1alpha1.ConditionConnected:      {metav1.ConditionTrue, "SignedIn"},
		migrationv1alpha1.ConditionLibraryPresent: {metav1.ConditionTrue, "ImageFound"},
		"Ready": {metav1.ConditionTrue, "Ready"},
	})
}

func TestNewestPodOfTheJobGivesTheVerdict(t *testing.T) {
	// The client lists pods by name: the newest pod comes first in one case
	// and last in the other, so only the order of creation picks it.
	for _, c := range []struct{ name, newest, oldest string }{
		{"newest listed first", "ping-a-new", "ping-b-old"},
		{"newest listed last", "ping-b-new", "ping-a-old"},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newEnv(t, vsphereProvider())
			e.reconcile()
			e.addPod(pingJobGen1, c.newest, "job-name", t0.Add(time.Minute), terminated(okResult))
			e.addPod(pingJobGen1, c.oldest, "job-name", t0, terminated(failResult("LoginFailed", "refused")))
			e.reconcile()
			e.wantConditions(map[string]cond{
				migrationv1alpha1.ConditionConnected:      {metav1.ConditionTrue, "SignedIn"},
				migrationv1alpha1.ConditionLibraryPresent: {metav1.ConditionTrue, "ImageFound"},
				"Ready": {metav1.ConditionTrue, "Ready"},
			})
		})
	}
}

func TestPodOfAnExpiredJobOfTheSameNameGivesNoVerdict(t *testing.T) {
	// A Job's name is the same for every Job of a generation: a pod an
	// expired Job left carries that name and another Job's UID.
	for _, c := range []struct{ name, uidLabel string }{
		{jobNameLabel, controllerUIDLabel},
		{legacyJobNameLabel, legacyControllerUIDLabel},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newEnv(t, vsphereProvider())
			e.reconcile()
			e.addPod(pingJobGen1, "ping-of-the-expired-job", c.name, t0.Add(time.Minute), terminated(failResult("LoginFailed", "refused")),
				func(p *corev1.Pod) { p.Labels[c.uidLabel] = "uid-of-the-expired-job" })
			e.reconcile()
			e.wantConditions(map[string]cond{
				migrationv1alpha1.ConditionConnected:      {metav1.ConditionUnknown, "Pending"},
				migrationv1alpha1.ConditionLibraryPresent: {metav1.ConditionTrue, "ImageFound"},
				"Ready": {metav1.ConditionUnknown, "Pending"},
			})
			e.addPod(pingJobGen1, "ping-pod", c.name, t0, terminated(okResult))
			e.reconcile()
			e.wantConditions(map[string]cond{
				migrationv1alpha1.ConditionConnected:      {metav1.ConditionTrue, "SignedIn"},
				migrationv1alpha1.ConditionLibraryPresent: {metav1.ConditionTrue, "ImageFound"},
				"Ready": {metav1.ConditionTrue, "Ready"},
			})
		})
	}
}

func TestLoginClockStartsWhenThePodIsScheduled(t *testing.T) {
	scheduled := func(at time.Time) func(*corev1.Pod) {
		return func(p *corev1.Pod) {
			p.Status.Conditions = append(p.Status.Conditions, corev1.PodCondition{
				Type: corev1.PodScheduled, Status: corev1.ConditionTrue, LastTransitionTime: metav1.NewTime(at)})
		}
	}
	readyToStart := func(p *corev1.Pod) {
		p.Status.Conditions = append(p.Status.Conditions, corev1.PodCondition{
			Type: corev1.PodReadyToStartContainers, Status: corev1.ConditionTrue, LastTransitionTime: metav1.NewTime(t0.Add(time.Minute))})
	}
	// The pod was created at t0 and is read at t0+3m, past the two-minute
	// grace when counted from creation.
	for _, c := range []struct {
		name string
		opts []func(*corev1.Pod)
		want cond
		msg  string
	}{
		{"waited 90s for a node", []func(*corev1.Pod){scheduled(t0.Add(90 * time.Second))},
			cond{metav1.ConditionUnknown, "Pending"}, "is running"},
		{"scheduled at once", []func(*corev1.Pod){scheduled(t0.Add(30 * time.Second))},
			cond{metav1.ConditionFalse, "CredentialNotMounted"}, "after it was scheduled at 2026-12-01T10:00:30Z"},
		{"volumes mounted, image pulling", []func(*corev1.Pod){scheduled(t0), readyToStart},
			cond{metav1.ConditionUnknown, "Pending"}, "is running"},
		{"no conditions", nil,
			cond{metav1.ConditionFalse, "CredentialNotMounted"}, "after it was created at 2026-12-01T10:00:00Z"},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newEnv(t, vsphereProvider())
			e.reconcile()
			e.addPod(pingJobGen1, "ping-pod", jobNameLabel, t0, waitingMount, c.opts...)
			e.now = t0.Add(3 * time.Minute)
			e.reconcile()
			sp := e.wantConditions(map[string]cond{
				migrationv1alpha1.ConditionConnected:      c.want,
				migrationv1alpha1.ConditionLibraryPresent: {metav1.ConditionTrue, "ImageFound"},
				"Ready": c.want,
			})
			if got := message(sp, migrationv1alpha1.ConditionConnected); !strings.Contains(got, c.msg) {
				t.Errorf("message %q; want it to hold %q", got, c.msg)
			}
		})
	}
}

func TestFirstPassWithAMissingLibraryIsNotReady(t *testing.T) {
	// The ping has not answered yet and the library is known missing: the
	// provider is not ready, whatever the ping says later.
	e := newEnv(t, vsphereProvider())
	e.lib.present = false
	e.reconcile()
	e.wantConditions(map[string]cond{
		migrationv1alpha1.ConditionConnected:      {metav1.ConditionUnknown, "Pending"},
		migrationv1alpha1.ConditionLibraryPresent: {metav1.ConditionFalse, "LibraryImageMissing"},
		"Ready": {metav1.ConditionFalse, "LibraryImageMissing"},
	})
}

func TestImageProviderWhereTheClusterHasNoSecretStore(t *testing.T) {
	// A provider of type image needs no login class: a cluster without the
	// secret-store CSI driver does not know the kind, and that is no error.
	sp := &migrationv1alpha1.SourceProvider{
		ObjectMeta: metav1.ObjectMeta{Namespace: testNS, Name: "vc", Generation: 1, CreationTimestamp: metav1.NewTime(t0)},
		Spec:       migrationv1alpha1.SourceProviderSpec{Type: migrationv1alpha1.SourceProviderTypeImage},
	}
	e := newEnv(t, sp)
	e.get = func(obj client.Object) error {
		if u, ok := obj.(*unstructured.Unstructured); ok && u.GroupVersionKind() == SecretProviderClassKind {
			return &meta.NoKindMatchError{GroupKind: SecretProviderClassKind.GroupKind(), SearchedVersions: []string{SecretProviderClassKind.Version}}
		}
		return nil
	}
	e.reconcile()
	e.wantConditions(map[string]cond{"Ready": {metav1.ConditionTrue, "Ready"}})
}

func TestApplyRefusesAnObjectItDoesNotControl(t *testing.T) {
	foreign := &unstructured.Unstructured{}
	foreign.SetGroupVersionKind(NetworkPolicyKind)
	foreign.SetNamespace(testNS)
	foreign.SetName("source-vc")
	foreign.SetLabels(map[string]string{"owner": "network-team"})
	e := newEnv(t, vsphereProvider(), foreign)
	_, err := e.r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: testNS, Name: "vc"}})
	if !errors.Is(err, errNotControlled) {
		t.Fatalf("Reconcile error %v; want %v", err, errNotControlled)
	}
	u, err := e.object(NetworkPolicyKind, "source-vc")
	if err != nil {
		t.Fatal(err)
	}
	if refs := u.GetOwnerReferences(); len(refs) != 0 {
		t.Errorf("the provider adopted the policy: owner references %v", refs)
	}
	if _, ok := u.Object["spec"]; ok {
		t.Errorf("the provider wrote the spec of a policy it does not control: %v", u.Object["spec"])
	}
	if got := u.GetLabels(); !reflect.DeepEqual(got, map[string]string{"owner": "network-team"}) {
		t.Errorf("labels %v; the provider changed a policy it does not control", got)
	}
}

func TestDiskLibraryStates(t *testing.T) {
	signedIn := metav1.Condition{
		Type: migrationv1alpha1.ConditionConnected, Status: metav1.ConditionTrue, ObservedGeneration: 1,
		Reason: "SignedIn", Message: "signed in", LastTransitionTime: metav1.NewTime(t0.Add(-time.Minute)),
	}
	for _, c := range []struct {
		name        string
		library     *migrationv1alpha1.DiskLibrary
		present     bool
		err         error
		wantChecked bool
		want        cond
		wantReady   cond
		wantRequeue time.Duration
	}{
		{"found", &migrationv1alpha1.DiskLibrary{Image: testLibrary}, true, nil, true,
			cond{metav1.ConditionTrue, "ImageFound"}, cond{metav1.ConditionTrue, "Ready"}, 0},
		{"absent", &migrationv1alpha1.DiskLibrary{Image: testLibrary}, false, nil, true,
			cond{metav1.ConditionFalse, "LibraryImageMissing"}, cond{metav1.ConditionFalse, "LibraryImageMissing"}, 5 * time.Minute},
		{"registry unreadable", &migrationv1alpha1.DiskLibrary{Image: testLibrary}, false, errors.New("connection refused"), true,
			cond{metav1.ConditionUnknown, "Unreachable"}, cond{metav1.ConditionUnknown, "Unreachable"}, time.Minute},
		{"other registry", &migrationv1alpha1.DiskLibrary{Image: "harbor.other.test/vm-migration/disk-library@" + testDigest}, true, nil, false,
			cond{metav1.ConditionFalse, "LibraryImageNotLocal"}, cond{metav1.ConditionFalse, "LibraryImageNotLocal"}, 0},
		{"tag only", &migrationv1alpha1.DiskLibrary{Image: "registry.example.test/vm-migration/disk-library:8.0.3"}, true, nil, false,
			cond{metav1.ConditionFalse, "LibraryImageMissing"}, cond{metav1.ConditionFalse, "LibraryImageMissing"}, 0},
		{"not set", nil, true, nil, false,
			cond{metav1.ConditionFalse, "LibraryImageMissing"}, cond{metav1.ConditionFalse, "LibraryImageMissing"}, 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			sp := vsphereProvider()
			sp.Spec.DiskLibrary = c.library
			sp.Status.Conditions = []metav1.Condition{signedIn}
			e := newEnv(t, sp)
			e.lib.present, e.lib.err = c.present, c.err
			if res := e.reconcile(); res.RequeueAfter != c.wantRequeue {
				t.Errorf("requeue %s; want %s", res.RequeueAfter, c.wantRequeue)
			}
			if got := len(e.lib.calls) == 1; got != c.wantChecked {
				t.Errorf("library checks %+v; want checked %v", e.lib.calls, c.wantChecked)
			}
			if got := e.jobNames(); len(got) != 0 {
				t.Errorf("jobs %v; the login is already proven", got)
			}
			e.wantConditions(map[string]cond{
				migrationv1alpha1.ConditionConnected:      {metav1.ConditionTrue, "SignedIn"},
				migrationv1alpha1.ConditionLibraryPresent: c.want,
				"Ready": c.wantReady,
			})
		})
	}
}

func TestMissingLibraryIsCheckedAgain(t *testing.T) {
	e := newEnv(t, vsphereProvider())
	e.lib.present = false
	e.reconcile()
	e.lib.present = true
	e.reconcile()
	if len(e.lib.calls) != 2 {
		t.Errorf("library checks %d; want 2", len(e.lib.calls))
	}
	e.wantConditions(map[string]cond{
		migrationv1alpha1.ConditionConnected:      {metav1.ConditionUnknown, "Pending"},
		migrationv1alpha1.ConditionLibraryPresent: {metav1.ConditionTrue, "ImageFound"},
		"Ready": {metav1.ConditionUnknown, "Pending"},
	})
}

func (e *env) object(gvk schema.GroupVersionKind, name string) (*unstructured.Unstructured, error) {
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(gvk)
	err := e.c.Get(context.Background(), client.ObjectKey{Namespace: testNS, Name: name}, u)
	return u, err
}

func (e *env) wantOwned(u *unstructured.Unstructured) {
	e.t.Helper()
	if got := u.GetLabels()["migration.openova.io/provider"]; got != "vc" {
		e.t.Errorf("%s %s provider label %q; want vc", u.GetKind(), u.GetName(), got)
	}
	refs := u.GetOwnerReferences()
	if len(refs) != 1 || refs[0].Kind != "SourceProvider" || refs[0].Name != "vc" || refs[0].Controller == nil || !*refs[0].Controller {
		e.t.Errorf("%s %s owners %+v; want controller SourceProvider vc", u.GetKind(), u.GetName(), refs)
	}
}

// wantJSON compares v with the JSON document want.
func wantJSON(t *testing.T, what string, v interface{}, want string) {
	t.Helper()
	var w interface{}
	if err := json.Unmarshal([]byte(want), &w); err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	var g interface{}
	if err := json.Unmarshal(b, &g); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(g, w) {
		t.Errorf("%s =\n%s\nwant\n%s", what, b, want)
	}
}

func TestLoginClassMountsTheWorkersOwnPathAndMakesNoSecret(t *testing.T) {
	for _, c := range []struct {
		address string
		want    string
	}{
		// The class carries the address the caller gives; the controller's
		// default is empty and the class then names none, so the CSI provider
		// dials the listener of the stage (SEC-330, cmd/controller config.go).
		{DefaultOpenBaoAddress, ""},
		{"https://openbao.example.test:8200", "https://openbao.example.test:8200"},
	} {
		e := newEnv(t, vsphereProvider())
		e.r.Config.OpenBaoAddress = c.address
		e.reconcile()
		u, err := e.object(SecretProviderClassKind, "source-vc")
		if err != nil {
			t.Fatal(err)
		}
		e.wantOwned(u)
		spec, _ := u.Object["spec"].(map[string]interface{})
		if _, ok := spec["secretObjects"]; ok {
			t.Errorf("the class sets secretObjects: the login would become a Secret")
		}
		params, _ := spec["parameters"].(map[string]interface{})
		objects, _ := params["objects"].(string)
		var got []map[string]string
		if err := yaml.Unmarshal([]byte(objects), &got); err != nil {
			t.Fatalf("objects %q: %v", objects, err)
		}
		path := "mounted/data/vm-migration-system/sa/vm-migration-worker/source-vc/e3"
		want := []map[string]string{
			{"objectName": "username", "secretPath": path, "secretKey": "username"},
			{"objectName": "password", "secretPath": path, "secretKey": "password"},
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("objects %v; want %v", got, want)
		}
		delete(params, "objects")
		address := ""
		if c.want != "" {
			address = `"openbaoAddress":"` + c.want + `",`
		}
		wantJSON(t, "spec", spec, `{"provider":"openbao","parameters":{`+address+`"roleName":"workload","audience":"openbao"}}`)
	}
}

const sourcePolicyJSON = `{
  "endpointSelector": {
    "matchLabels": {"migration.openova.io/provider": "vc"},
    "matchExpressions": [{"key": "migration.openova.io/role", "operator": "In", "values": ["copy", "source"]}]
  },
  "egress": [
    {"toCIDR": [CIDRS], "toPorts": [{"ports": [{"port": "443", "protocol": "TCP"}, {"port": "902", "protocol": "TCP"}]}]},
    {"toEndpoints": [{"matchLabels": {"k8s:io.kubernetes.pod.namespace": "kube-system", "k8s-app": "kube-dns"}}],
     "toPorts": [{"ports": [{"port": "53", "protocol": "UDP"}, {"port": "53", "protocol": "TCP"}], "rules": {"dns": [{"matchPattern": "*"}]}}]}
  ]
}`

func TestSourcePolicyFollowsTheProviderAddresses(t *testing.T) {
	e := newEnv(t, vsphereProvider())
	e.reconcile()
	u, err := e.object(NetworkPolicyKind, "source-vc")
	if err != nil {
		t.Fatal(err)
	}
	e.wantOwned(u)
	wantJSON(t, "source policy", u.Object["spec"], strings.Replace(sourcePolicyJSON, "CIDRS", `"10.1.0.0/24"`, 1))

	sp := e.provider()
	sp.Spec.NetworkCIDRs = []string{"10.1.0.0/24", "10.2.0.10/32"}
	sp.Generation = 2
	if err := e.c.Update(context.Background(), sp); err != nil {
		t.Fatal(err)
	}
	e.reconcile()
	u, err = e.object(NetworkPolicyKind, "source-vc")
	if err != nil {
		t.Fatal(err)
	}
	wantJSON(t, "source policy after the change", u.Object["spec"], strings.Replace(sourcePolicyJSON, "CIDRS", `"10.1.0.0/24", "10.2.0.10/32"`, 1))
}

// TestRefusedNetworkRangeRendersNoSourcePolicy: one refused item among
// accepted ones leaves the provider with no source policy at all, Ready false
// with the reason and no ping Job; a provider that had a policy loses it when
// an item it gains is refused.
func TestRefusedNetworkRangeRendersNoSourcePolicy(t *testing.T) {
	sp := vsphereProvider()
	sp.Spec.NetworkCIDRs = []string{"10.1.0.0/24", "169.254.169.254/32", "10.2.0.10/32"}
	e := newEnv(t, sp)
	e.reconcile()
	if _, err := e.object(NetworkPolicyKind, "source-vc"); !apierrors.IsNotFound(err) {
		t.Fatalf("source policy of a provider with a refused range: %v", err)
	}
	got := e.wantConditions(map[string]cond{ConditionReady: {metav1.ConditionFalse, migrationv1alpha1.ReasonNetworkCIDRRefused}})
	if m := message(got, ConditionReady); !strings.Contains(m, `"169.254.169.254/32" overlaps 169.254.0.0/16`) {
		t.Errorf("Ready message %q does not name the refused item", m)
	}
	if names := e.jobNames(); len(names) != 0 {
		t.Errorf("ping Jobs of a provider with a refused range: %v", names)
	}

	e = newEnv(t, vsphereProvider())
	e.reconcile()
	if _, err := e.object(NetworkPolicyKind, "source-vc"); err != nil {
		t.Fatalf("source policy of the accepted generation: %v", err)
	}
	e.staleProduct()
	sp = e.provider()
	sp.Spec.NetworkCIDRs = append(sp.Spec.NetworkCIDRs, "10.0.0.0/7")
	sp.Generation = 2
	if err := e.c.Update(context.Background(), sp); err != nil {
		t.Fatal(err)
	}
	e.reconcile()
	if _, err := e.object(NetworkPolicyKind, "source-vc"); !apierrors.IsNotFound(err) {
		t.Fatalf("source policy after a refused range was added: %v", err)
	}
	got = e.wantConditions(map[string]cond{ConditionReady: {metav1.ConditionFalse, migrationv1alpha1.ReasonNetworkCIDRRefused}})
	if got.Status.Product != "" || got.Status.InstanceUUID != "" {
		t.Errorf("product %q and instance UUID %q kept on a refused provider", got.Status.Product, got.Status.InstanceUUID)
	}
}

func TestImageProviderIsReadyWithoutALogin(t *testing.T) {
	// The status still holds what a vsphere generation left: the image
	// generation removes it.
	old := metav1.NewTime(t0.Add(-time.Hour))
	sp := &migrationv1alpha1.SourceProvider{
		ObjectMeta: metav1.ObjectMeta{Namespace: testNS, Name: "vc", Generation: 4, CreationTimestamp: metav1.NewTime(t0)},
		Spec:       migrationv1alpha1.SourceProviderSpec{Type: migrationv1alpha1.SourceProviderTypeImage},
		Status: migrationv1alpha1.SourceProviderStatus{
			ObservedGeneration: 3,
			Product:            "VMware vCenter Server 8.0.3 build-24322831",
			InstanceUUID:       "4c4c4544-0000-1000-8000-000000000001",
			Conditions: []metav1.Condition{
				{Type: migrationv1alpha1.ConditionConnected, Status: metav1.ConditionTrue, ObservedGeneration: 3, Reason: "SignedIn", Message: "signed in", LastTransitionTime: old},
				{Type: migrationv1alpha1.ConditionLibraryPresent, Status: metav1.ConditionTrue, ObservedGeneration: 3, Reason: "ImageFound", Message: "found", LastTransitionTime: old},
				{Type: "Ready", Status: metav1.ConditionTrue, ObservedGeneration: 3, Reason: "Ready", Message: "ready", LastTransitionTime: old},
			},
		},
	}
	e := newEnv(t, sp)
	if res := e.reconcile(); res.RequeueAfter != 0 {
		t.Errorf("requeue %s; want none", res.RequeueAfter)
	}
	if got := e.wantConditions(map[string]cond{"Ready": {metav1.ConditionTrue, "Ready"}}); got.Status.Product != "" || got.Status.InstanceUUID != "" {
		t.Errorf("product %q instance %q on a provider of type image", got.Status.Product, got.Status.InstanceUUID)
	}
	u, err := e.object(NetworkPolicyKind, "fetch-vc")
	if err != nil {
		t.Fatal(err)
	}
	e.wantOwned(u)
	wantJSON(t, "fetch policy", u.Object["spec"], `{
  "endpointSelector": {"matchLabels": {"migration.openova.io/provider": "vc", "migration.openova.io/role": "copy"}},
  "egress": [
    {"toEntities": ["world"], "toPorts": [{"ports": [{"port": "443", "protocol": "TCP"}]}]},
    {"toEndpoints": [{"matchLabels": {"k8s:io.kubernetes.pod.namespace": "kube-system", "k8s-app": "kube-dns"}}],
     "toPorts": [{"ports": [{"port": "53", "protocol": "UDP"}, {"port": "53", "protocol": "TCP"}], "rules": {"dns": [{"matchPattern": "*"}]}}]}
  ]
}`)
	if _, err := e.object(SecretProviderClassKind, "source-vc"); !apierrors.IsNotFound(err) {
		t.Errorf("a provider of type image got a login class: %v", err)
	}
	if got := e.jobNames(); len(got) != 0 {
		t.Errorf("jobs %v; a provider of type image is not pinged", got)
	}
	if len(e.lib.calls) != 0 {
		t.Errorf("library checks %+v on a provider of type image", e.lib.calls)
	}

	t.Run("type changes", func(t *testing.T) {
		e := newEnv(t, vsphereProvider())
		e.reconcile()
		for _, kind := range []schema.GroupVersionKind{SecretProviderClassKind, NetworkPolicyKind} {
			if _, err := e.object(kind, "source-vc"); err != nil {
				t.Fatalf("%s source-vc of the vsphere generation: %v", kind.Kind, err)
			}
		}

		// vsphere to image: the login mount and the source policy go.
		e.retype(migrationv1alpha1.SourceProviderTypeImage, 2)
		e.reconcile()
		if _, err := e.object(SecretProviderClassKind, "source-vc"); !apierrors.IsNotFound(err) {
			t.Errorf("the login class stays after the change to type image: %v", err)
		}
		if _, err := e.object(NetworkPolicyKind, "source-vc"); !apierrors.IsNotFound(err) {
			t.Errorf("the source policy stays after the change to type image: %v", err)
		}
		if _, err := e.object(NetworkPolicyKind, "fetch-vc"); err != nil {
			t.Errorf("fetch policy after the change to type image: %v", err)
		}
		e.wantConditions(map[string]cond{"Ready": {metav1.ConditionTrue, "Ready"}})

		// image to vsphere: the open egress of the fetch policy goes.
		e.retype(migrationv1alpha1.SourceProviderTypeVSphere, 3)
		e.reconcile()
		if _, err := e.object(NetworkPolicyKind, "fetch-vc"); !apierrors.IsNotFound(err) {
			t.Errorf("the fetch policy stays after the change to type vsphere: %v", err)
		}
		for _, kind := range []schema.GroupVersionKind{SecretProviderClassKind, NetworkPolicyKind} {
			if _, err := e.object(kind, "source-vc"); err != nil {
				t.Errorf("%s source-vc after the change to type vsphere: %v", kind.Kind, err)
			}
		}
		e.wantConditions(map[string]cond{
			migrationv1alpha1.ConditionConnected:      {metav1.ConditionUnknown, "Pending"},
			migrationv1alpha1.ConditionLibraryPresent: {metav1.ConditionTrue, "ImageFound"},
			"Ready": {metav1.ConditionUnknown, "Pending"},
		})
	})

	t.Run("an object of the name the provider does not control", func(t *testing.T) {
		foreign := &unstructured.Unstructured{}
		foreign.SetGroupVersionKind(NetworkPolicyKind)
		foreign.SetNamespace(testNS)
		foreign.SetName("fetch-vc")
		e := newEnv(t, vsphereProvider(), foreign)
		e.reconcile()
		if _, err := e.object(NetworkPolicyKind, "fetch-vc"); err != nil {
			t.Errorf("a policy fetch-vc the provider does not control was deleted: %v", err)
		}
	})
}

// retype changes the type of provider vc and moves it to generation gen.
func (e *env) retype(typ migrationv1alpha1.SourceProviderType, gen int64) {
	e.t.Helper()
	sp := e.provider()
	sp.Spec.Type = typ
	sp.Generation = gen
	if err := e.c.Update(context.Background(), sp); err != nil {
		e.t.Fatal(err)
	}
}

func TestProvidersOutsideTheNamespaceAreLeftAlone(t *testing.T) {
	sp := vsphereProvider()
	sp.Namespace = "default"
	e := newEnv(t, sp)
	e.reconcileNamed("default", "vc")
	got := &migrationv1alpha1.SourceProvider{}
	if err := e.c.Get(context.Background(), client.ObjectKey{Namespace: "default", Name: "vc"}, got); err != nil {
		t.Fatal(err)
	}
	if len(got.Status.Conditions) != 0 || len(e.jobNames()) != 0 || e.statusWrites != 0 {
		t.Errorf("a provider in another namespace was reconciled: conditions %+v, jobs %v", got.Status.Conditions, e.jobNames())
	}
}

func TestDeletedProviderIsNotAnError(t *testing.T) {
	e := newEnv(t)
	if res := e.reconcile(); res.RequeueAfter != 0 {
		t.Errorf("requeue %s for a provider that is gone", res.RequeueAfter)
	}

	t.Run("being deleted", func(t *testing.T) {
		sp := vsphereProvider()
		sp.DeletionTimestamp = &metav1.Time{Time: t0}
		sp.Finalizers = []string{"example.test/hold"}
		e := newEnv(t, sp)
		if res := e.reconcile(); res.RequeueAfter != 0 {
			t.Errorf("requeue %s for a provider being deleted", res.RequeueAfter)
		}
		if names := e.jobNames(); len(names) != 0 {
			t.Errorf("jobs %v started for a provider being deleted", names)
		}
		if e.statusWrites != 0 {
			t.Errorf("%d status writes for a provider being deleted", e.statusWrites)
		}
		if _, err := e.object(SecretProviderClassKind, "source-vc"); !apierrors.IsNotFound(err) {
			t.Errorf("login class made for a provider being deleted: %v", err)
		}
	})
}

func TestVSphereWithoutCredentialsIsAnError(t *testing.T) {
	sp := vsphereProvider()
	sp.Spec.Credentials = nil
	e := newEnv(t, sp)
	if _, err := e.r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: testNS, Name: "vc"}}); err == nil {
		t.Fatal("no error for a vsphere provider without credentials")
	}
	if len(e.jobNames()) != 0 {
		t.Error("a ping started without a login")
	}
}

func TestShortest(t *testing.T) {
	for _, c := range []struct{ a, b, want time.Duration }{
		{0, 0, 0},
		{0, time.Minute, time.Minute},
		{time.Minute, 0, time.Minute},
		{time.Minute, 5 * time.Minute, time.Minute},
		{5 * time.Minute, time.Minute, time.Minute},
	} {
		if got := shortest(c.a, c.b); got != c.want {
			t.Errorf("shortest(%s, %s) = %s; want %s", c.a, c.b, got, c.want)
		}
	}
}
