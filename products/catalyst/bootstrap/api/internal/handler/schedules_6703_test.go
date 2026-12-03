package handler

// Epic #6703 P4b — ad-hoc CronJob schedules ("New schedule") from the console.
//
// The contract under test:
//   - POST clones the SOURCE CronJob's jobTemplate verbatim, carries the
//     source's release-attribution labels, marks itself
//     schedule-origin=console, and is committed to Git as one CronJob file
//     that Flux applies (CTL-224): the route writes nothing to the cluster;
//   - PATCH / DELETE work ONLY on console-origin schedules — a chart-declared
//     CronJob answers 409 not-console-schedule, because it changes in Git;
//   - a bad name / schedule / zone is a 400 with a readable reason, not an
//     apiserver Invalid.

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"sigs.k8s.io/yaml"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
	"github.com/openova-io/openova/core/controllers/pkg/gitwrite/fake"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/helmwatch"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/intent"
)

// cronSim stands in for Flux and the informer cache (CTL-224): it applies
// each committed schedule file to the fake cluster at once, unless off, and
// its cache reads that cluster.
type cronSim struct {
	*fake.Writer
	dyn *dynamicfake.FakeDynamicClient
	off bool
}

func (s *cronSim) Commit(ctx context.Context, c gitwrite.Change) (gitwrite.Result, error) {
	res, err := s.Writer.Commit(ctx, c)
	if err != nil || !res.Committed || s.off {
		return res, err
	}
	for _, fc := range c.Files {
		el := strings.Split(fc.Path, "/") // clusters/<fqdn>/intent/schedules/<ns>/<name>.yaml
		ri, name := s.dyn.Resource(helmwatch.CronJobGVR).Namespace(el[len(el)-2]), strings.TrimSuffix(el[len(el)-1], ".yaml")
		if fc.Op == gitwrite.OpDelete {
			_ = ri.Delete(ctx, name, metav1.DeleteOptions{})
			continue
		}
		j, err := yaml.YAMLToJSON(fc.Content)
		u := &unstructured.Unstructured{}
		if err == nil {
			err = u.UnmarshalJSON(j)
		}
		if cur, gerr := ri.Get(ctx, name, metav1.GetOptions{}); err == nil && gerr == nil {
			u.SetResourceVersion(cur.GetResourceVersion())
			_, err = ri.Update(ctx, u, metav1.UpdateOptions{})
		} else if err == nil {
			_, err = ri.Create(ctx, u, metav1.CreateOptions{})
		}
		if err != nil {
			return res, err
		}
	}
	return res, nil
}

func (s *cronSim) Get(_, _, namespace, name string) *unstructured.Unstructured {
	o, err := s.dyn.Resource(helmwatch.CronJobGVR).Namespace(namespace).Get(context.Background(), name, metav1.GetOptions{})
	if err != nil {
		return nil
	}
	return o
}

// Watch delivers nothing: cronSim applies a commit before Commit returns.
func (s *cronSim) Watch(string, string) (<-chan intent.CacheEvent, func()) {
	return make(chan intent.CacheEvent), func() {}
}

type scheduleRig struct {
	h   *Handler
	dyn *dynamicfake.FakeDynamicClient
	sim *cronSim
}

// newScheduleRig is a fake cluster "alpha" with batch/v1 CronJob registered,
// and the schedule routes wired to Git through a cronSim over it.
func newScheduleRig(t *testing.T, objs ...runtime.Object) *scheduleRig {
	t.Helper()
	scheme := runtime.NewScheme()
	scheme.AddKnownTypeWithName(schema.GroupVersionKind{Group: "batch", Version: "v1", Kind: "CronJobList"}, &unstructured.UnstructuredList{})
	scheme.AddKnownTypeWithName(schema.GroupVersionKind{Group: "batch", Version: "v1", Kind: "CronJob"}, &unstructured.Unstructured{})
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(scheme, map[schema.GroupVersionResource]string{helmwatch.CronJobGVR: "CronJobList"}, objs...)
	w := fake.New()
	t.Cleanup(w.Close)
	sim := &cronSim{Writer: w, dyn: dyn}
	h := NewWithPDM(quietK8sResourceLogger(), &fakePDM{})
	h.SetScheduleIntent(func(context.Context) (intent.Deps, error) {
		return intent.Deps{Git: sim, Cache: sim, ClusterID: "alpha", FQDN: "hw307.omani.works", SyncWait: 200 * time.Millisecond}, nil
	})
	return &scheduleRig{h: h, dyn: dyn, sim: sim}
}

// file is the schedule file of ns/name in Git; nil when absent.
func (rig *scheduleRig) file(t *testing.T, ns, name string) *unstructured.Unstructured {
	t.Helper()
	b, _, err := rig.sim.Read(context.Background(), gitwrite.FleetIntent("hw307.omani.works"), intent.OfferRepo,
		"clusters/hw307.omani.works/intent/schedules/"+ns+"/"+name+".yaml")
	if err != nil {
		return nil
	}
	var m map[string]any
	if err := yaml.Unmarshal(b, &m); err != nil {
		t.Fatalf("parse the file of %s/%s: %v", ns, name, err)
	}
	return &unstructured.Unstructured{Object: m}
}

func (rig *scheduleRig) router() chi.Router {
	rt := chi.NewRouter()
	rt.Post("/api/v1/sovereigns/{id}/schedules", rig.h.HandleScheduleCreate)
	rt.Patch("/api/v1/sovereigns/{id}/schedules/{ns}/{name}", rig.h.HandleScheduleUpdate)
	rt.Delete("/api/v1/sovereigns/{id}/schedules/{ns}/{name}", rig.h.HandleScheduleDelete)
	return rt
}

func jsonReq(method, url string, body any) *http.Request {
	b, _ := json.Marshal(body)
	req := httptest.NewRequest(method, url, bytes.NewReader(b))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-User-Email", "owner@hw307.omani.works")
	return req
}

// A Blueprint CronJob as the chart ships it (shape measured on hw307
// openbao/openbao-snapshot-save, 2026-11-05).
func chartCronJob(ns, name string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "batch/v1",
		"kind":       "CronJob",
		"metadata": map[string]any{
			"name":      name,
			"namespace": ns,
			"uid":       "uid-" + name,
			"labels": map[string]any{
				"app.kubernetes.io/managed-by":     "Helm",
				"catalyst.openova.io/blueprint":    "bp-openbao",
				"catalyst.openova.io/component":    "openbao-snapshot-replication",
				"helm.toolkit.fluxcd.io/name":      "bp-openbao",
				"helm.toolkit.fluxcd.io/namespace": "flux-system",
			},
			"annotations": map[string]any{
				"meta.helm.sh/release-name":      "bp-openbao",
				"meta.helm.sh/release-namespace": "openbao",
			},
		},
		"spec": map[string]any{
			"schedule":                   "*/10 * * * *",
			"concurrencyPolicy":          "Forbid",
			"startingDeadlineSeconds":    int64(120),
			"successfulJobsHistoryLimit": int64(3),
			"failedJobsHistoryLimit":     int64(3),
			"jobTemplate": map[string]any{
				"metadata": map[string]any{
					"labels": map[string]any{"app.kubernetes.io/managed-by": "flux", "catalyst.openova.io/blueprint": "bp-openbao"},
				},
				"spec": map[string]any{
					"template": map[string]any{
						"spec": map[string]any{
							"serviceAccountName": "openbao-snapshot",
							"restartPolicy":      "Never",
							"containers":         []any{map[string]any{"name": "snap", "image": "registry.hw307.omani.works/proxy/library/busybox:1.36"}},
						},
					},
				},
			},
		},
	}}
}

func TestScheduleCreate_CommitsTheCloneOfTheSourceTemplate_6703(t *testing.T) {
	rig := newScheduleRig(t, chartCronJob("openbao", "openbao-snapshot-save"))

	rec := httptest.NewRecorder()
	rig.router().ServeHTTP(rec, jsonReq(http.MethodPost, "/api/v1/sovereigns/alpha/schedules", map[string]any{
		"sourceNamespace": "openbao",
		"sourceName":      "openbao-snapshot-save",
		"name":            "openbao-snapshot-noon",
		"schedule":        "0 12 * * 1-5",
		"timeZone":        "Asia/Muscat",
	}))
	if rec.Code != http.StatusCreated {
		t.Fatalf("want 201, got %d; body=%s", rec.Code, rec.Body.String())
	}
	var resp scheduleResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if resp.Origin != "console" || resp.SourceName != "openbao-snapshot-save" || resp.SourceNamespace != "openbao" || resp.Schedule != "0 12 * * 1-5" || resp.TimeZone != "Asia/Muscat" {
		t.Fatalf("response = %+v", resp)
	}

	if _, err := rig.dyn.Resource(helmwatch.CronJobGVR).Namespace("openbao").Get(context.Background(), "openbao-snapshot-noon", metav1.GetOptions{}); err != nil {
		t.Fatalf("Flux did not apply the clone: %v", err)
	}
	got := rig.file(t, "openbao", "openbao-snapshot-noon")
	if got == nil {
		t.Fatal("no file clusters/hw307.omani.works/intent/schedules/openbao/openbao-snapshot-noon.yaml in Git")
	}
	lbl := got.GetLabels()
	// Flux applies it, so it says so (the label the flux-managed policy admits on).
	if lbl["app.kubernetes.io/managed-by"] != "flux" {
		t.Fatalf("managed-by = %q, want flux", lbl["app.kubernetes.io/managed-by"])
	}
	if lbl[scheduleOriginLabel] != scheduleOriginConsole || lbl[scheduleSourceLabel] != "openbao-snapshot-save" {
		t.Fatalf("origin/source labels missing: %v", lbl)
	}
	// Release attribution carried.
	if lbl["helm.toolkit.fluxcd.io/name"] != "bp-openbao" || lbl["catalyst.openova.io/blueprint"] != "bp-openbao" {
		t.Fatalf("attribution labels not carried: %v", lbl)
	}
	// Helm's adoption annotations are NOT carried — the clone is not Helm's.
	if _, leaked := got.GetAnnotations()["meta.helm.sh/release-name"]; leaked {
		t.Fatalf("meta.helm.sh/* must not be copied onto the clone: %v", got.GetAnnotations())
	}
	if got.GetAnnotations()[scheduleCreatedByAnnotation] != "owner@hw307.omani.works" {
		t.Fatalf("created-by audit annotation missing: %v", got.GetAnnotations())
	}
	// Template verbatim.
	sa, _, _ := unstructured.NestedString(got.Object, "spec", "jobTemplate", "spec", "template", "spec", "serviceAccountName")
	if sa != "openbao-snapshot" {
		t.Fatalf("jobTemplate not cloned verbatim: serviceAccountName = %q", sa)
	}
	cp, _, _ := unstructured.NestedString(got.Object, "spec", "concurrencyPolicy")
	if cp != "Forbid" {
		t.Fatalf("concurrencyPolicy not inherited: %q", cp)
	}
	sus, found, _ := unstructured.NestedBool(got.Object, "spec", "suspend")
	if sus || !found {
		t.Fatalf("suspend must be false, found=%v", found)
	}
	// No ownerReference: a UID is the cluster's, not Git's.
	if refs, ok := got.Object["metadata"].(map[string]any)["ownerReferences"]; ok {
		t.Fatalf("the file carries ownerReferences %v", refs)
	}
}

// The route writes nothing to the cluster: while Flux has not applied the
// commit the answer is 202 committed and the cluster holds no clone (CTL-224).
func TestScheduleCreate_CommitsAndWritesNothingToTheCluster(t *testing.T) {
	rig := newScheduleRig(t, chartCronJob("openbao", "openbao-snapshot-save"))
	rig.sim.off = true
	rec := httptest.NewRecorder()
	rig.router().ServeHTTP(rec, jsonReq(http.MethodPost, "/api/v1/sovereigns/alpha/schedules", map[string]any{
		"sourceNamespace": "openbao", "sourceName": "openbao-snapshot-save", "name": "snap-noon", "schedule": "0 12 * * *",
	}))
	if rec.Code != http.StatusAccepted || !strings.Contains(rec.Body.String(), `"state":"committed"`) {
		t.Fatalf("want 202 committed, got %d %s", rec.Code, rec.Body.String())
	}
	if rig.file(t, "openbao", "snap-noon") == nil {
		t.Fatal("no file of the schedule in Git")
	}
	for _, a := range rig.dyn.Actions() {
		if a.GetVerb() != "get" {
			t.Fatalf("the route wrote to the cluster: %s %s", a.GetVerb(), a.GetResource().Resource)
		}
	}
}

// A route that names a cluster the fleet intent is not applied to commits nothing.
func TestScheduleCreate_OtherClusterIs409(t *testing.T) {
	rig := newScheduleRig(t, chartCronJob("openbao", "openbao-snapshot-save"))
	rec := httptest.NewRecorder()
	rig.router().ServeHTTP(rec, jsonReq(http.MethodPost, "/api/v1/sovereigns/beta/schedules", map[string]any{
		"sourceNamespace": "openbao", "sourceName": "openbao-snapshot-save", "name": "snap-noon", "schedule": "0 12 * * *",
	}))
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "not-intent-cluster") || len(rig.sim.Commits()) != 0 {
		t.Fatalf("want 409 not-intent-cluster and no commit, got %d %s, %d commits", rec.Code, rec.Body.String(), len(rig.sim.Commits()))
	}
}

func TestScheduleCreate_RejectsBadInputWithReadableReasons_6703(t *testing.T) {
	rig := newScheduleRig(t, chartCronJob("openbao", "openbao-snapshot-save"))
	base := map[string]any{"sourceNamespace": "openbao", "sourceName": "openbao-snapshot-save"}
	cases := []struct {
		name     string
		over     map[string]any
		wantCode int
		wantErr  string
	}{
		{"bad cron field count", map[string]any{"name": "x", "schedule": "0 12 * *"}, 400, "invalid-schedule"},
		{"out of range", map[string]any{"name": "x", "schedule": "0 25 * * *"}, 400, "invalid-schedule"},
		{"reboot macro", map[string]any{"name": "x", "schedule": "@reboot"}, 400, "invalid-schedule"},
		{"uppercase name", map[string]any{"name": "Noon", "schedule": "0 12 * * *"}, 400, "invalid-name"},
		{"too long name", map[string]any{"name": strings.Repeat("a", 53), "schedule": "0 12 * * *"}, 400, "invalid-name"},
		{"same name as source", map[string]any{"name": "openbao-snapshot-save", "schedule": "0 12 * * *"}, 400, "invalid-name"},
		{"unknown zone", map[string]any{"name": "x", "schedule": "0 12 * * *", "timeZone": "Mars/Olympus"}, 400, "invalid-timezone"},
		{"unknown source", map[string]any{"sourceName": "ghost", "name": "x", "schedule": "0 12 * * *"}, 404, "source-not-found"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body := map[string]any{}
			for k, v := range base {
				body[k] = v
			}
			for k, v := range tc.over {
				body[k] = v
			}
			rec := httptest.NewRecorder()
			rig.router().ServeHTTP(rec, jsonReq(http.MethodPost, "/api/v1/sovereigns/alpha/schedules", body))
			if rec.Code != tc.wantCode || !strings.Contains(rec.Body.String(), tc.wantErr) {
				t.Fatalf("want %d %s, got %d %s", tc.wantCode, tc.wantErr, rec.Code, rec.Body.String())
			}
		})
	}
	// Valid shapes the validator must NOT refuse (names + steps + macro).
	for _, ok := range []string{"@daily", "30 2 * * *", "*/10 * * * *", "0 0 1 jan,jul *", "0 9-17/2 * * mon-fri", "0,30 * * * 0"} {
		if err := validateCronSchedule(ok); err != nil {
			t.Fatalf("validateCronSchedule(%q) must accept: %v", ok, err)
		}
	}
}

func TestScheduleUpdateAndDelete_OnlyConsoleSchedules_6703(t *testing.T) {
	src := chartCronJob("openbao", "openbao-snapshot-save")
	rig := newScheduleRig(t, src)
	rt := rig.router()

	// A chart-declared CronJob cannot be edited or deleted here.
	for _, m := range []string{http.MethodPatch, http.MethodDelete} {
		rec := httptest.NewRecorder()
		rt.ServeHTTP(rec, jsonReq(m, "/api/v1/sovereigns/alpha/schedules/openbao/openbao-snapshot-save", map[string]any{"suspend": true}))
		if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "not-console-schedule") {
			t.Fatalf("%s on a chart CronJob: want 409 not-console-schedule, got %d %s", m, rec.Code, rec.Body.String())
		}
	}
	if _, err := rig.dyn.Resource(helmwatch.CronJobGVR).Namespace("openbao").Get(context.Background(), "openbao-snapshot-save", metav1.GetOptions{}); err != nil {
		t.Fatalf("chart CronJob must survive the refused delete: %v", err)
	}
	if n := len(rig.sim.Commits()); n != 0 {
		t.Fatalf("a refused change committed %d times", n)
	}

	// Create a console schedule, then edit + delete it.
	rec := httptest.NewRecorder()
	rt.ServeHTTP(rec, jsonReq(http.MethodPost, "/api/v1/sovereigns/alpha/schedules", map[string]any{
		"sourceNamespace": "openbao", "sourceName": "openbao-snapshot-save", "name": "snap-noon", "schedule": "0 12 * * *",
	}))
	if rec.Code != http.StatusCreated {
		t.Fatalf("create: %d %s", rec.Code, rec.Body.String())
	}

	rec = httptest.NewRecorder()
	rt.ServeHTTP(rec, jsonReq(http.MethodPatch, "/api/v1/sovereigns/alpha/schedules/openbao/snap-noon", map[string]any{
		"schedule": "0 13 * * *", "suspend": true, "timeZone": "Europe/Istanbul",
	}))
	if rec.Code != http.StatusOK {
		t.Fatalf("patch: %d %s", rec.Code, rec.Body.String())
	}
	got, _ := rig.dyn.Resource(helmwatch.CronJobGVR).Namespace("openbao").Get(context.Background(), "snap-noon", metav1.GetOptions{})
	sched, _, _ := unstructured.NestedString(got.Object, "spec", "schedule")
	sus, _, _ := unstructured.NestedBool(got.Object, "spec", "suspend")
	tz, _, _ := unstructured.NestedString(got.Object, "spec", "timeZone")
	if sched != "0 13 * * *" || !sus || tz != "Europe/Istanbul" {
		t.Fatalf("patch not applied: schedule=%q suspend=%v tz=%q", sched, sus, tz)
	}

	// An invalid schedule on PATCH is refused and the object is untouched.
	rec = httptest.NewRecorder()
	rt.ServeHTTP(rec, jsonReq(http.MethodPatch, "/api/v1/sovereigns/alpha/schedules/openbao/snap-noon", map[string]any{"schedule": "every day"}))
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("bad patch: want 400, got %d %s", rec.Code, rec.Body.String())
	}
	// An empty PATCH is a 400 too.
	rec = httptest.NewRecorder()
	rt.ServeHTTP(rec, jsonReq(http.MethodPatch, "/api/v1/sovereigns/alpha/schedules/openbao/snap-noon", map[string]any{}))
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "empty-update") {
		t.Fatalf("empty patch: want 400 empty-update, got %d %s", rec.Code, rec.Body.String())
	}
	// clearTimeZone removes the zone.
	rec = httptest.NewRecorder()
	rt.ServeHTTP(rec, jsonReq(http.MethodPatch, "/api/v1/sovereigns/alpha/schedules/openbao/snap-noon", map[string]any{"clearTimeZone": true}))
	if rec.Code != http.StatusOK {
		t.Fatalf("clearTimeZone: %d %s", rec.Code, rec.Body.String())
	}
	got, _ = rig.dyn.Resource(helmwatch.CronJobGVR).Namespace("openbao").Get(context.Background(), "snap-noon", metav1.GetOptions{})
	if _, has, _ := unstructured.NestedString(got.Object, "spec", "timeZone"); has {
		t.Fatalf("timeZone must be removed by clearTimeZone")
	}

	rec = httptest.NewRecorder()
	rt.ServeHTTP(rec, jsonReq(http.MethodDelete, "/api/v1/sovereigns/alpha/schedules/openbao/snap-noon", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"deleted":true`) {
		t.Fatalf("delete: %d %s", rec.Code, rec.Body.String())
	}
	if _, err := rig.dyn.Resource(helmwatch.CronJobGVR).Namespace("openbao").Get(context.Background(), "snap-noon", metav1.GetOptions{}); err == nil {
		t.Fatalf("console schedule must be gone after DELETE")
	}
	// Deleting again → 404, not a silent 200.
	rec = httptest.NewRecorder()
	rt.ServeHTTP(rec, jsonReq(http.MethodDelete, "/api/v1/sovereigns/alpha/schedules/openbao/snap-noon", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("second delete: want 404, got %d %s", rec.Code, rec.Body.String())
	}
}

func TestScheduleCreate_DuplicateNameIs409_6703(t *testing.T) {
	rig := newScheduleRig(t, chartCronJob("openbao", "openbao-snapshot-save"))
	rt := rig.router()
	body := map[string]any{"sourceNamespace": "openbao", "sourceName": "openbao-snapshot-save", "name": "snap-noon", "schedule": "0 12 * * *"}
	rec := httptest.NewRecorder()
	rt.ServeHTTP(rec, jsonReq(http.MethodPost, "/api/v1/sovereigns/alpha/schedules", body))
	if rec.Code != http.StatusCreated {
		t.Fatalf("first create: %d %s", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	rt.ServeHTTP(rec, jsonReq(http.MethodPost, "/api/v1/sovereigns/alpha/schedules", body))
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "schedule-exists") {
		t.Fatalf("duplicate create: want 409 schedule-exists, got %d %s", rec.Code, rec.Body.String())
	}
}
