package intent

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/openova-io/openova/core/controllers/pkg/gitwrite"
)

// cronJob is a CronJob of the console (console true) or of a chart.
func cronJob(ns, name string, console bool) *unstructured.Unstructured {
	labels := map[string]interface{}{"catalyst.openova.io/blueprint": "bp-openbao"}
	if console {
		labels["catalyst.openova.io/schedule-origin"] = "console"
	}
	return &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "batch/v1", "kind": "CronJob",
		"metadata": map[string]interface{}{"name": name, "namespace": ns, "labels": labels},
		"spec": map[string]interface{}{"schedule": "0 12 * * *", "jobTemplate": map[string]interface{}{"spec": map[string]interface{}{
			"template": map[string]interface{}{"spec": map[string]interface{}{"serviceAccountName": "openbao-snapshot"}}}}},
	}}
}

// scheduleFileAt reads the file at path of the fleet repository; nil when absent.
func scheduleFileAt(t *testing.T, f *flux, path string) *unstructured.Unstructured {
	t.Helper()
	b, _, err := f.Read(context.Background(), gitwrite.FleetIntent("example.invalid"), OfferRepo, path)
	if errors.Is(err, gitwrite.ErrNotFound) {
		return nil
	}
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	obj, _ := parseFile(b)
	return obj
}

func commitSummaries(f *flux) []string {
	var out []string
	for _, c := range f.Commits() {
		out = append(out, strings.SplitN(c.Message, "\n", 2)[0]+" "+strings.Join(c.Paths, ","))
	}
	return out
}

const snapNoon = "clusters/example.invalid/intent/schedules/openbao/snap-noon.yaml"

func TestCreateScheduleCommitsOneCronJobFileThatFluxApplies(t *testing.T) {
	f, c, d := newTest(t)
	out, err := CreateSchedule(context.Background(), d, cronJob("openbao", "snap-noon", true), testUser, gitwrite.ViaAPI)
	if err != nil || !out.Applied || out.State != "" {
		t.Fatalf("CreateSchedule = %+v, %v; want applied", out, err)
	}
	if got := commitSummaries(f); !reflect.DeepEqual(got, []string{"Create schedule openbao/snap-noon " + snapNoon}) {
		t.Fatalf("commits = %q", got)
	}
	file := scheduleFileAt(t, f, snapNoon)
	if file == nil || file.GetLabels()["app.kubernetes.io/managed-by"] != "flux" || file.GetLabels()["catalyst.openova.io/schedule-origin"] != "console" {
		t.Fatalf("file = %v", file)
	}
	live := c.Get(testCluster, "cronjob", "openbao", "snap-noon")
	if live == nil || live.GetAnnotations()[ChangeIDAnnotation] != out.ChangeID {
		t.Fatalf("the cluster does not show the change %s: %v", out.ChangeID, live)
	}
}

func TestCreateScheduleRefusesANameThatRunsOrHasAFile(t *testing.T) {
	f, c, d := newTest(t)
	c.set(cronJob("openbao", "snap-noon", false))
	if _, err := CreateSchedule(context.Background(), d, cronJob("openbao", "snap-noon", true), testUser, gitwrite.ViaAPI); !errors.Is(err, ErrScheduleExists) {
		t.Fatalf("a running CronJob: err = %v, want ErrScheduleExists", err)
	}
	f.Put(OfferRepo, "clusters/example.invalid/intent/schedules/openbao/snap-one.yaml", []byte("kind: CronJob\n"))
	if _, err := CreateSchedule(context.Background(), d, cronJob("openbao", "snap-one", true), testUser, gitwrite.ViaAPI); !errors.Is(err, ErrScheduleExists) {
		t.Fatalf("a file: err = %v, want ErrScheduleExists", err)
	}
	if _, err := CreateSchedule(context.Background(), d, cronJob("openbao", "snap-two", false), testUser, gitwrite.ViaAPI); !errors.Is(err, ErrInvalid) {
		t.Fatalf("no origin label: err = %v, want ErrInvalid", err)
	}
	if n := len(f.Commits()); n != 0 {
		t.Fatalf("%d commits, want 0", n)
	}
}

func TestUpdateAndDeleteScheduleChangeTheFile(t *testing.T) {
	f, c, d := newTest(t)
	ctx := context.Background()
	if _, err := CreateSchedule(ctx, d, cronJob("openbao", "snap-noon", true), testUser, gitwrite.ViaAPI); err != nil {
		t.Fatal(err)
	}
	out, err := UpdateSchedule(ctx, d, "openbao", "snap-noon", func(o *unstructured.Unstructured) error {
		return unstructured.SetNestedField(o.Object, "0 13 * * *", "spec", "schedule")
	}, testUser, gitwrite.ViaAPI)
	if err != nil || !out.Applied {
		t.Fatalf("UpdateSchedule = %+v, %v", out, err)
	}
	for where, o := range map[string]*unstructured.Unstructured{"file": scheduleFileAt(t, f, snapNoon), "cluster": c.Get(testCluster, "cronjob", "openbao", "snap-noon")} {
		if s, _, _ := unstructured.NestedString(o.Object, "spec", "schedule"); s != "0 13 * * *" {
			t.Fatalf("%s schedule = %q, want 0 13 * * *", where, s)
		}
	}
	if out, err = DeleteSchedule(ctx, d, "openbao", "snap-noon", testUser, gitwrite.ViaAPI); err != nil || !out.Applied {
		t.Fatalf("DeleteSchedule = %+v, %v", out, err)
	}
	if scheduleFileAt(t, f, snapNoon) != nil || c.Get(testCluster, "cronjob", "openbao", "snap-noon") != nil {
		t.Fatal("the file or the CronJob is still there after the delete")
	}
	if _, err := DeleteSchedule(ctx, d, "openbao", "snap-noon", testUser, gitwrite.ViaAPI); !errors.Is(err, gitwrite.ErrNotFound) {
		t.Fatalf("second delete: err = %v, want gitwrite.ErrNotFound", err)
	}
	if got := commitSummaries(f); len(got) != 3 || !strings.HasPrefix(got[1], "Update schedule openbao/snap-noon") || !strings.HasPrefix(got[2], "Delete schedule openbao/snap-noon") {
		t.Fatalf("commits = %q", got)
	}
}

func TestUpdateAndDeleteScheduleRefuseAChartCronJob(t *testing.T) {
	f, c, d := newTest(t)
	c.set(cronJob("openbao", "openbao-snapshot-save", false))
	keep := func(*unstructured.Unstructured) error { return nil }
	if _, err := UpdateSchedule(context.Background(), d, "openbao", "openbao-snapshot-save", keep, testUser, gitwrite.ViaAPI); !errors.Is(err, ErrNotConsoleSchedule) {
		t.Fatalf("update: err = %v, want ErrNotConsoleSchedule", err)
	}
	if _, err := DeleteSchedule(context.Background(), d, "openbao", "openbao-snapshot-save", testUser, gitwrite.ViaAPI); !errors.Is(err, ErrNotConsoleSchedule) {
		t.Fatalf("delete: err = %v, want ErrNotConsoleSchedule", err)
	}
	if n := len(f.Commits()); n != 0 || c.Get(testCluster, "cronjob", "openbao", "openbao-snapshot-save") == nil {
		t.Fatalf("%d commits, want 0, and the chart CronJob kept", n)
	}
}

func TestAdoptSchedulesWritesTheFileOfEachConsoleCronJobOnce(t *testing.T) {
	f, _, d := newTest(t)
	a := cronJob("openbao", "snap-noon", true)
	_ = unstructured.SetNestedSlice(a.Object, []interface{}{map[string]interface{}{"apiVersion": "batch/v1", "kind": "CronJob", "name": "openbao-snapshot-save", "uid": "u-1"}}, "metadata", "ownerReferences")
	a.SetAnnotations(map[string]string{"kubectl.kubernetes.io/last-applied-configuration": "{}", "catalyst.openova.io/schedule-created-by": "owner@t1.omani.works"})
	a.Object["status"] = map[string]interface{}{"lastScheduleTime": "2026-12-02T12:00:00Z"}
	gone := cronJob("openbao", "snap-gone", true)
	_ = unstructured.SetNestedField(gone.Object, "2026-12-02T08:00:00Z", "metadata", "deletionTimestamp")
	has := cronJob("openbao", "snap-has", true)
	f.Put(OfferRepo, "clusters/example.invalid/intent/schedules/openbao/snap-has.yaml", []byte("kind: CronJob\n"))
	live := []*unstructured.Unstructured{a, cronJob("openbao", "openbao-snapshot-save", false), gone, has}

	adopted, err := AdoptSchedules(context.Background(), d, live)
	if err != nil || !reflect.DeepEqual(adopted, []string{"openbao/snap-noon"}) {
		t.Fatalf("AdoptSchedules = %v, %v; want [openbao/snap-noon]", adopted, err)
	}
	file := scheduleFileAt(t, f, snapNoon)
	sa, _, _ := unstructured.NestedString(file.Object, "spec", "jobTemplate", "spec", "template", "spec", "serviceAccountName")
	sched, _, _ := unstructured.NestedString(file.Object, "spec", "schedule")
	if sa != "openbao-snapshot" || sched != "0 12 * * *" || file.GetLabels()["app.kubernetes.io/managed-by"] != "flux" {
		t.Fatalf("file spec or label differs from the live CronJob: %v", file.Object)
	}
	if file.GetOwnerReferences() != nil || file.Object["status"] != nil || file.GetAnnotations()["kubectl.kubernetes.io/last-applied-configuration"] != "" ||
		file.GetAnnotations()["catalyst.openova.io/schedule-created-by"] != "owner@t1.omani.works" {
		t.Fatalf("file metadata = %v, status = %v", file.Object["metadata"], file.Object["status"])
	}
	if adopted, err = AdoptSchedules(context.Background(), d, live); err != nil || adopted != nil {
		t.Fatalf("second AdoptSchedules = %v, %v; want nothing", adopted, err)
	}
	if got := commitSummaries(f); !reflect.DeepEqual(got, []string{"Adopt existing schedules " + snapNoon}) {
		t.Fatalf("commits = %q", got)
	}
}

func TestUpdateScheduleAdoptsALiveConsoleCronJobThatHasNoFileFirst(t *testing.T) {
	f, c, d := newTest(t)
	c.set(cronJob("openbao", "snap-noon", true))
	_, err := UpdateSchedule(context.Background(), d, "openbao", "snap-noon", func(o *unstructured.Unstructured) error {
		return unstructured.SetNestedField(o.Object, true, "spec", "suspend")
	}, testUser, gitwrite.ViaAPI)
	if err != nil {
		t.Fatal(err)
	}
	if got := commitSummaries(f); len(got) != 2 || got[0] != "Adopt existing schedules "+snapNoon || got[1] != "Update schedule openbao/snap-noon "+snapNoon {
		t.Fatalf("commits = %q", got)
	}
	if s, _, _ := unstructured.NestedBool(scheduleFileAt(t, f, snapNoon).Object, "spec", "suspend"); !s {
		t.Fatal("the file is not suspended")
	}
}

func TestSchedulesReadyRefusesMissingDependenciesAndAnotherCluster(t *testing.T) {
	_, _, d := newTest(t)
	ok := func(context.Context) (Deps, error) { return d, nil }
	for _, tc := range []struct {
		deps    func(context.Context) (Deps, error)
		cluster string
		want    error
	}{
		{nil, testCluster, ErrNotConfigured},
		{func(context.Context) (Deps, error) { return Deps{}, errors.New("no token") }, testCluster, ErrNotConfigured},
		{func(context.Context) (Deps, error) { return Deps{}, ErrNotReady }, testCluster, ErrNotReady},
		{func(context.Context) (Deps, error) { return Deps{Git: d.Git, Cache: d.Cache}, nil }, "", ErrNotConfigured},
		{ok, "c2", ErrOtherCluster},
	} {
		if _, err := SchedulesReady(context.Background(), tc.deps, tc.cluster); !errors.Is(err, tc.want) {
			t.Fatalf("cluster %q: err = %v, want %v", tc.cluster, err, tc.want)
		}
	}
	if got, err := SchedulesReady(context.Background(), ok, testCluster); err != nil || got.ClusterID != testCluster {
		t.Fatalf("SchedulesReady = %+v, %v", got, err)
	}
}
