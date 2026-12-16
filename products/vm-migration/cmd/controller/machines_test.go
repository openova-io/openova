package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	migrationv1alpha1 "github.com/openova-io/openova/products/vm-migration/api/v1alpha1"
	"github.com/openova-io/openova/products/vm-migration/internal/controller/plan"
	"github.com/openova-io/openova/products/vm-migration/internal/jobs"
	"github.com/openova-io/openova/products/vm-migration/internal/validate"
)

const (
	listNS    = "vm-migration-system"
	listURL   = "https://vc.example.test/sdk"
	listThumb = "AA:BB:CC:DD:EE:FF:00:11:22:33:44:55:66:77:88:99:AA:BB:CC:DD"
)

// listT0 starts a bucket of listBucket.
var listT0 = time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)

// listResult is a list-machines result of the given data.
func listResult(data string) string {
	return `{"schema":"openova.io/vmcopy-result/v1","command":"list-machines","ok":true,"seconds":0.5,"disks":[],"data":` + data + `}`
}

const listFailed = `{"schema":"openova.io/vmcopy-result/v1","command":"list-machines","ok":false,"seconds":0.4,"disks":[],"error":{"reason":"SourceUnreachable","message":"dial refused"}}`

// listLogs answers every log read with log or err and records the reads.
type listLogs struct {
	log   []byte
	err   error
	reads []string
}

func (l *listLogs) Log(_ context.Context, namespace, pod, container string) ([]byte, error) {
	l.reads = append(l.reads, namespace+"/"+pod+"/"+container)
	return l.log, l.err
}

type listEnv struct {
	t      *testing.T
	c      client.Client
	h      machinesHandler
	logs   *listLogs
	now    time.Time
	uids   int
	sleeps int
	// get, when set, answers a Get before the fake client.
	get func(obj client.Object) error
	// onSleep, when set, plays what happens during the n-th wait.
	onSleep func(n int) error
}

func newListEnv(t *testing.T, objs ...client.Object) *listEnv {
	t.Helper()
	s, err := newScheme()
	if err != nil {
		t.Fatal(err)
	}
	e := &listEnv{t: t, now: listT0, logs: &listLogs{}}
	e.c = fake.NewClientBuilder().WithScheme(s).WithObjects(objs...).
		WithStatusSubresource(&batchv1.Job{}, &corev1.Pod{}).
		WithInterceptorFuncs(interceptor.Funcs{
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
		}).Build()
	e.h = machinesHandler{
		Client: e.c,
		Asker:  plan.Asker{Client: e.c, Pods: e.c, Logs: e.logs, Config: plan.Config{Namespace: listNS, WorkerImage: testWorker, WorkerPool: "migration"}},
		Log:    quiet(),
		Now:    func() time.Time { return e.now },
		Sleep: func(_ context.Context, d time.Duration) error {
			e.sleeps++
			if d != listPoll {
				t.Errorf("waited %v; want %v", d, listPoll)
			}
			if e.onSleep != nil {
				return e.onSleep(e.sleeps)
			}
			return nil
		},
	}
	return e
}

func listProvider() *migrationv1alpha1.SourceProvider {
	return &migrationv1alpha1.SourceProvider{
		ObjectMeta: metav1.ObjectMeta{Namespace: listNS, Name: "vc", UID: "sp-uid", Generation: 1},
		Spec:       migrationv1alpha1.SourceProviderSpec{Type: migrationv1alpha1.SourceProviderTypeVSphere, URL: listURL, Thumbprint: listThumb},
		Status: migrationv1alpha1.SourceProviderStatus{Conditions: []metav1.Condition{{Type: migrationv1alpha1.ConditionReady,
			Status: metav1.ConditionTrue, ObservedGeneration: 1, Reason: "Ready", Message: "ok", LastTransitionTime: metav1.NewTime(listT0)}}},
	}
}

// serve asks for the machines of provider vc with query and returns the
// status, the content type and the body.
func (e *listEnv) serve(query string) (int, string, string) {
	e.t.Helper()
	e.sleeps = 0
	mux := http.NewServeMux()
	mux.Handle("GET /internal/v1/providers/{name}/machines", e.h)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/internal/v1/providers/vc/machines"+query, nil))
	return rec.Code, rec.Header().Get("Content-Type"), strings.TrimSpace(rec.Body.String())
}

// wantError serves query and checks the status, the code and the message,
// which is a prefix.
func (e *listEnv) wantError(query string, status int, code, message string) {
	e.t.Helper()
	got, ctype, body := e.serve(query)
	var eb errorBody
	if err := json.Unmarshal([]byte(body), &eb); err != nil || got != status || ctype != "application/json" ||
		eb.Error != code || !strings.HasPrefix(eb.Message, message) || (message == "" && eb.Message != "") {
		e.t.Errorf("%q answered %d %s %s; want %d %s %q", query, got, ctype, body, status, code, message)
	}
}

func (e *listEnv) jobs() []batchv1.Job {
	e.t.Helper()
	list := &batchv1.JobList{}
	if err := e.c.List(context.Background(), list, client.InNamespace(listNS)); err != nil {
		e.t.Fatal(err)
	}
	return list.Items
}

func (e *listEnv) onlyJob() batchv1.Job {
	e.t.Helper()
	items := e.jobs()
	if len(items) != 1 {
		e.t.Fatalf("%d jobs; want one", len(items))
	}
	return items[0]
}

// finish stores the pod of the one Job, whose vmcopy container ended with
// message.
func (e *listEnv) finish(message string) {
	e.t.Helper()
	job := e.onlyJob()
	ctx := context.Background()
	p := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: listNS, Name: job.Name + "-pod", Labels: map[string]string{
		"batch.kubernetes.io/job-name": job.Name, "batch.kubernetes.io/controller-uid": string(job.UID)}}}
	if err := e.c.Create(ctx, p); err != nil {
		e.t.Fatal(err)
	}
	p.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: jobs.Container, State: corev1.ContainerState{
		Terminated: &corev1.ContainerStateTerminated{Message: message}}}}
	if err := e.c.Status().Update(ctx, p); err != nil {
		e.t.Fatal(err)
	}
}

// line is a log ending in the answer line of v.
func (e *listEnv) line(v any) []byte {
	e.t.Helper()
	l, err := validate.EncodeLine(v)
	if err != nil {
		e.t.Fatal(err)
	}
	return []byte("listing\n" + l + "\n")
}

// finishOnFirstWait ends the Job with message while the request waits.
func (e *listEnv) finishOnFirstWait(message string) {
	e.onSleep = func(int) error {
		e.finish(message)
		e.onSleep = nil
		return nil
	}
}

func TestMachinesRefusesABadQuery(t *testing.T) {
	e := newListEnv(t)
	for _, q := range []string{"?limit=0", "?limit=501", "?limit=x", "?limit=-1"} {
		e.wantError(q, http.StatusBadRequest, "bad-request", "limit must be 1 to 500")
	}
	e.wantError("?name="+strings.Repeat("a", 81), http.StatusBadRequest, "bad-request", "name is longer than 80 bytes")
	// The widest query passes, to the provider that does not exist.
	e.wantError("?limit=500&name="+strings.Repeat("a", 80), http.StatusNotFound, "provider-not-found", "")
	e.wantError("?limit=1", http.StatusNotFound, "provider-not-found", "")
	if n := len(e.jobs()); n != 0 {
		t.Errorf("%d jobs; want none", n)
	}
}

func TestMachinesOfAProviderThatCannotBeListed(t *testing.T) {
	unchecked := listProvider()
	unchecked.Generation = 2
	notReady := listProvider()
	notReady.Status.Conditions[0].Status = metav1.ConditionFalse
	notReady.Status.Conditions[0].Reason = "SourceUnreachable"
	notReady.Status.Conditions[0].Message = "dial refused"
	image := listProvider()
	image.Spec.Type = migrationv1alpha1.SourceProviderTypeImage
	for _, tc := range []struct {
		name     string
		sp       *migrationv1alpha1.SourceProvider
		get      error
		status   int
		code     string
		message  string
		provider bool
	}{
		{name: "unread", sp: listProvider(), get: errors.New("etcd down"), status: http.StatusInternalServerError, code: "internal-error"},
		{name: "unchecked", sp: unchecked, status: http.StatusConflict, code: "provider-not-ready",
			message: "provider vc has not been checked at its generation 2 yet"},
		{name: "not ready", sp: notReady, status: http.StatusConflict, code: "provider-not-ready",
			message: "provider vc is not Ready: SourceUnreachable: dial refused"},
		{name: "image", sp: image, status: http.StatusConflict, code: "provider-not-listable",
			message: "provider vc is of type image, whose machines are not listed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newListEnv(t, tc.sp)
			e.get = func(obj client.Object) error {
				if _, ok := obj.(*migrationv1alpha1.SourceProvider); ok {
					return tc.get
				}
				return nil
			}
			e.wantError("", tc.status, tc.code, tc.message)
			if n := len(e.jobs()); n != 0 {
				t.Errorf("%d jobs; want none", n)
			}
		})
	}
}

func TestMachinesWaitsForItsJobThenTimesOut(t *testing.T) {
	e := newListEnv(t, listProvider())
	e.wantError("?name=app", http.StatusGatewayTimeout, "source-timeout", "the list-machines Job ")
	job := e.onlyJob()
	_, _, body := e.serve("?name=app")
	if want := "the list-machines Job " + job.Name + " is running"; !strings.Contains(body, want) {
		t.Errorf("body %s; want %q", body, want)
	}
	if e.sleeps != listPolls-1 {
		t.Errorf("waited %d times; want %d", e.sleeps, listPolls-1)
	}
	want := []string{"list-machines", "--provider-url", listURL, "--thumbprint", listThumb, "--name", "app", "--limit", "50"}
	pod := job.Spec.Template
	if len(pod.Spec.Containers) != 1 || pod.Spec.Containers[0].Name != jobs.Container {
		t.Fatalf("containers %+v; want the one vmcopy container", pod.Spec.Containers)
	}
	c := pod.Spec.Containers[0]
	if !reflect.DeepEqual(c.Args, want) {
		t.Errorf("args %q; want %q", c.Args, want)
	}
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
	if len(job.OwnerReferences) != 0 || job.Spec.ActiveDeadlineSeconds == nil || job.Spec.TTLSecondsAfterFinished == nil {
		t.Fatalf("owners %+v deadline %v TTL %v; want none, a deadline and a TTL", job.OwnerReferences, job.Spec.ActiveDeadlineSeconds, job.Spec.TTLSecondsAfterFinished)
	}
	gotJob := []any{pod.Labels[jobs.LabelRole], pod.Labels[jobs.LabelProvider], class, mount, c.Image, pod.Spec.NodeSelector["catalyst.openova.io/pool"],
		*job.Spec.ActiveDeadlineSeconds, *job.Spec.TTLSecondsAfterFinished}
	wantJob := []any{"source", "vc", "secrets-store.csi.k8s.io source-vc", "/var/run/secrets/openova", testWorker, "migration", int64(120), int32(3600)}
	if !reflect.DeepEqual(gotJob, wantJob) {
		t.Errorf("list Job (role, provider, login, mount, image, pool, deadline, TTL) = %v; want %v", gotJob, wantJob)
	}
}

// TestMachinesAnswersATimeoutWhenTheRequestEndsDuringARead: a request that
// ends while the provider or its Job is read is a timeout, not an internal
// error.
func TestMachinesAnswersATimeoutWhenTheRequestEndsDuringARead(t *testing.T) {
	for _, tc := range []struct {
		name string
		// ends reports whether the request ends when obj is read.
		ends func(obj client.Object) bool
	}{
		{"reading the provider", func(obj client.Object) bool {
			_, ok := obj.(*migrationv1alpha1.SourceProvider)
			return ok
		}},
		{"reading the Job", func(obj client.Object) bool {
			_, ok := obj.(*batchv1.Job)
			return ok
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newListEnv(t, listProvider())
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			e.get = func(obj client.Object) error {
				if tc.ends(obj) {
					cancel()
					return context.Canceled
				}
				return nil
			}
			mux := http.NewServeMux()
			mux.Handle("GET /internal/v1/providers/{name}/machines", e.h)
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/internal/v1/providers/vc/machines", nil).WithContext(ctx))
			want := `{"error":"source-timeout","message":"the request ended before the source answered"}`
			if body := strings.TrimSpace(rec.Body.String()); rec.Code != http.StatusGatewayTimeout || body != want {
				t.Errorf("answered %d %s; want 504 %s", rec.Code, body, want)
			}
			if n := len(e.jobs()); n != 0 {
				t.Errorf("%d jobs; want none", n)
			}
		})
	}
	// A read that fails while the request goes on is still an internal error.
	e := newListEnv(t, listProvider())
	e.get = func(obj client.Object) error {
		if _, ok := obj.(*batchv1.Job); ok {
			return context.Canceled
		}
		return nil
	}
	e.wantError("", http.StatusInternalServerError, "internal-error", "")
}

func TestMachinesStopsWaitingWhenTheRequestEnds(t *testing.T) {
	e := newListEnv(t, listProvider())
	e.onSleep = func(int) error { return context.Canceled }
	status, _, body := e.serve("")
	want := `{"error":"source-timeout","message":"the list-machines Job ` + e.onlyJob().Name + ` was started"}`
	if status != http.StatusGatewayTimeout || body != want || e.sleeps != 1 {
		t.Errorf("answered %d %s after %d waits; want 504 %s after 1", status, body, e.sleeps, want)
	}
}

func TestMachinesListsTheAnswerOfTheJob(t *testing.T) {
	e := newListEnv(t, listProvider())
	type machine struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	}
	e.logs.log = e.line([]machine{{ID: "vm-1", Name: "app01"}, {ID: "vm-2", Name: "app02"}})
	e.finishOnFirstWait(listResult(`{"machines":2}`))
	status, ctype, body := e.serve("?name=app&limit=2")
	if want := `{"machines":[{"id":"vm-1","name":"app01"},{"id":"vm-2","name":"app02"}]}`; status != http.StatusOK || ctype != "application/json" || body != want {
		t.Errorf("answered %d %s %s; want 200 %s", status, ctype, body, want)
	}
	job := e.onlyJob()
	if want := []string{listNS + "/" + job.Name + "-pod/" + jobs.Container}; e.sleeps != 1 || !reflect.DeepEqual(e.logs.reads, want) {
		t.Errorf("waited %d times, read logs %q; want 1 and %q", e.sleeps, e.logs.reads, want)
	}
}

func TestMachinesAnswersAnEmptyList(t *testing.T) {
	e := newListEnv(t, listProvider())
	e.logs.log = e.line(nil)
	e.finishOnFirstWait(listResult(`{"machines":0}`))
	if status, _, body := e.serve(""); status != http.StatusOK || body != `{"machines":[]}` {
		t.Errorf("answered %d %s; want 200 and an empty list", status, body)
	}
}

func TestMachinesRefusesAnAnswerItCannotRead(t *testing.T) {
	two := []string{`{"id":"vm-1"}`, `{"id":"vm-2"}`}
	raw := func(items []string) []json.RawMessage {
		var out []json.RawMessage
		for _, s := range items {
			out = append(out, json.RawMessage(s))
		}
		return out
	}
	for _, tc := range []struct {
		name    string
		result  string
		log     any
		noLine  bool
		message string
	}{
		{name: "failed", result: listFailed, log: raw(two), message: "the list-machines Job mig-"},
		{name: "no count", result: listResult(`{}`), log: raw(two), message: "the list-machines Job answered: the result counts no machines"},
		{name: "garbled data", result: listResult(`"two"`), log: raw(two), message: "the list-machines Job answered: json: "},
		{name: "no line", result: listResult(`{"machines":2}`), noLine: true, message: "the list-machines Job answered: " + validate.ErrNoLine.Error()},
		{name: "miscounted", result: listResult(`{"machines":3}`), log: raw(two),
			message: "the list-machines Job answered: the answer line holds 2 machines, the result counts 3"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newListEnv(t, listProvider())
			e.logs.log = []byte("listing\n")
			if !tc.noLine {
				e.logs.log = e.line(tc.log)
			}
			e.finishOnFirstWait(tc.result)
			e.wantError("", http.StatusServiceUnavailable, "source-unreachable", tc.message)
		})
	}
	e := newListEnv(t, listProvider())
	e.finishOnFirstWait(listFailed)
	_, _, body := e.serve("")
	if want := "could not read the source: SourceUnreachable: dial refused"; !strings.Contains(body, want) {
		t.Errorf("body %s; want %q", body, want)
	}
}

func TestMachinesAnswersAnInternalErrorWhenTheJobCannotBeRead(t *testing.T) {
	e := newListEnv(t, listProvider())
	e.get = func(obj client.Object) error {
		if _, ok := obj.(*batchv1.Job); ok {
			return errors.New("etcd down")
		}
		return nil
	}
	e.wantError("", http.StatusInternalServerError, "internal-error", "")

	e = newListEnv(t, listProvider())
	e.logs.err = errors.New("kubelet down")
	e.finishOnFirstWait(listResult(`{"machines":0}`))
	e.wantError("", http.StatusInternalServerError, "internal-error", "")
}

func TestMachinesReusesTheJobOfTheSameQuestion(t *testing.T) {
	e := newListEnv(t, listProvider())
	e.onSleep = func(int) error { return context.Canceled }
	jobsAfter := func(query string, want int) {
		t.Helper()
		e.serve(query)
		if n := len(e.jobs()); n != want {
			t.Errorf("after %q at %s: %d jobs; want %d", query, e.now.Format(time.TimeOnly), n, want)
		}
	}
	jobsAfter("?name=a&limit=9", 1)
	jobsAfter("?limit=9&name=a", 1)
	e.now = listT0.Add(listBucket - time.Second)
	jobsAfter("?name=a&limit=9", 1)
	e.now = listT0.Add(listBucket)
	jobsAfter("?name=a&limit=9", 2)
	jobsAfter("?name=a&limit=8", 3)
	jobsAfter("?name=b&limit=9", 4)
	jobsAfter("?limit=9", 5)
	jobsAfter("?limit=9&name=", 5)

	// A new generation of the provider is a new question.
	ctx := context.Background()
	sp := &migrationv1alpha1.SourceProvider{}
	if err := e.c.Get(ctx, client.ObjectKey{Namespace: listNS, Name: "vc"}, sp); err != nil {
		t.Fatal(err)
	}
	sp.Generation = 2
	sp.Status.Conditions[0].ObservedGeneration = 2
	if err := e.c.Update(ctx, sp); err != nil {
		t.Fatal(err)
	}
	jobsAfter("?limit=9", 6)
	// So is a provider of the same name and generation created again.
	if err := e.c.Delete(ctx, sp); err != nil {
		t.Fatal(err)
	}
	again := listProvider()
	again.UID = "sp-uid-2"
	again.Generation = 2
	again.Status.Conditions[0].ObservedGeneration = 2
	if err := e.c.Create(ctx, again); err != nil {
		t.Fatal(err)
	}
	jobsAfter("?limit=9", 7)
}

func TestSleepEndsWithTheRequest(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := sleep(ctx, time.Hour); !errors.Is(err, context.Canceled) {
		t.Errorf("sleep of an ended request: %v; want %v", err, context.Canceled)
	}
	if err := sleep(context.Background(), time.Nanosecond); err != nil {
		t.Errorf("sleep: %v", err)
	}
}
