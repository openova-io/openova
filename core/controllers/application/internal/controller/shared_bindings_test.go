package controller

import (
	"context"
	"errors"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	k8stesting "k8s.io/client-go/testing"
)

// sharedParameters are the parameters the install route records for a consumer
// whose alias objects reuses the shared bp-object-bucket.
func sharedParameters() map[string]interface{} {
	path := "mounted/data/acme/shared/binding-objects/e1"
	return map[string]interface{}{"bindings": map[string]interface{}{"objects": map[string]interface{}{
		"capability": "object-storage", "contract": "v1", "implementation": "bp-object-bucket", "path": path,
		"context": map[string]interface{}{"name": "probe", "alias": "objects", "binding": map[string]interface{}{"path": path}},
	}}}
}

// singleRegionRelease reconciles one Application of a Blueprint without a
// topology variant, the shape of the capability probe, and returns the
// HelmRelease committed for its region and the reconciler.
func singleRegionRelease(t *testing.T, params map[string]interface{}, extra ...*unstructured.Unstructured) (*unstructured.Unstructured, *Reconciler) {
	t.Helper()
	fg := newFakeGitea()
	fg.orgsExist["acme"] = true
	objs := append([]*unstructured.Unstructured{
		makeEnv("acme-prod", "acme", "prod"), makeOrg("acme"),
		makeBlueprint("bp-probe", "1.0.0", nil, []string{"single-region"}),
		makeApp("acme", "probe", "acme-prod", "bp-probe", "1.0.0", "single-region", []string{"hetzner-fsn-rtz-prod"}, params),
	}, extra...)
	r := newReconciler(t, fg, objs...)
	reconcileAndApplyAll(t, r, fg, "acme", "probe")
	for _, region := range r.Cfg.Regions.IDs() {
		for _, o := range fluxApplyRegion(t, r, fg, "acme", region) {
			if o.GetKind() == "HelmRelease" && o.GetName() == "probe" {
				return o, r
			}
		}
	}
	t.Fatal("no HelmRelease probe is committed for any region")
	return nil, nil
}

func releaseRetries(t *testing.T, hr *unstructured.Unstructured, action string) int64 {
	t.Helper()
	n, found, err := unstructured.NestedInt64(hr.Object, "spec", action, "remediation", "retries")
	if err != nil || !found {
		t.Fatalf("spec.%s.remediation.retries: found=%v, %v", action, found, err)
	}
	return n
}

// TestReconcile_SingleRegionHR_CarriesTimeoutAndTest: the release of an
// Application the fan-out does not render has the configured deadline, not
// helm-controller's 5 minutes, and runs the chart's function test.
func TestReconcile_SingleRegionHR_CarriesTimeoutAndTest(t *testing.T) {
	hr, _ := singleRegionRelease(t, nil)
	if got, _, _ := unstructured.NestedString(hr.Object, "spec", "timeout"); got != "900s" {
		t.Errorf("spec.timeout = %q; want 900s", got)
	}
	for _, field := range []string{"enable", "ignoreFailures"} {
		if on, _, _ := unstructured.NestedBool(hr.Object, "spec", "test", field); !on {
			t.Errorf("spec.test.%s is not true: the chart's function test never runs", field)
		}
	}
	// Control: an Application without a shared binding keeps the configured number.
	for _, action := range []string{"install", "upgrade"} {
		if n := releaseRetries(t, hr, action); n != 3 {
			t.Errorf("spec.%s.remediation.retries = %d; want 3", action, n)
		}
	}
}

// writer is the release of implementation, installed into namespace shared.
func writer(implementation string) *unstructured.Unstructured {
	hr := makeSlotHR("flux-system", implementation, "True", "ok")
	hr.Object["spec"] = map[string]interface{}{"targetNamespace": "shared"}
	return hr
}

func reported(gvr schema.GroupVersionResource, kind string, spec, status map[string]interface{}) *unstructured.Unstructured {
	o := &unstructured.Unstructured{Object: map[string]interface{}{"spec": spec, "status": status}}
	o.SetGroupVersionKind(gvr.GroupVersion().WithKind(kind))
	o.SetNamespace("shared")
	o.SetName("w")
	return o
}

// writingJob is the Job of bp-object-bucket for path, as platform/object-bucket renders it.
func writingJob(mode, path string, succeeded int64) *unstructured.Unstructured {
	env := []interface{}{map[string]interface{}{"name": "MODE", "value": mode}, map[string]interface{}{"name": "BINDING_PATH", "value": path}}
	return reported(jobGVR, "Job", map[string]interface{}{"template": map[string]interface{}{"spec": map[string]interface{}{
		"containers": []interface{}{map[string]interface{}{"name": "context", "env": env}}}}}, map[string]interface{}{"succeeded": succeeded})
}

const objectsPath = "mounted/data/acme/shared/binding-objects/e1"

// giveUp puts hr into the state in which Flux has used up its install tries.
func giveUp(t *testing.T, r *Reconciler, ns, name, message string) {
	t.Helper()
	res := r.Dynamic.Resource(FluxHelmReleaseGVR).Namespace(ns)
	cur, err := res.Get(context.Background(), name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	cur.Object["status"] = map[string]interface{}{"installFailures": int64(4), "conditions": []interface{}{
		map[string]interface{}{"type": "Ready", "status": "False", "reason": "InstallFailed", "message": message},
		map[string]interface{}{"type": "Stalled", "status": "True", "reason": "RetriesExceeded", "message": message}}}
	if _, err := res.UpdateStatus(context.Background(), cur, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
}

// resets counts the patches of HelmReleases and returns the release's resetAt.
func resets(t *testing.T, r *Reconciler, ns, name string) (int, string) {
	t.Helper()
	n := 0
	for _, a := range r.Dynamic.(*dynamicfake.FakeDynamicClient).Actions() {
		if a.GetVerb() == "patch" && a.GetResource().Resource == "helmreleases" {
			n++
		}
	}
	hr, err := r.Dynamic.Resource(FluxHelmReleaseGVR).Namespace(ns).Get(context.Background(), name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if a := hr.GetAnnotations(); a[fluxResetAt] != a[fluxRequestedAt] {
		t.Fatalf("resetAt %q and requestedAt %q differ: Flux ignores the reset", a[fluxResetAt], a[fluxRequestedAt])
	}
	return n, hr.GetAnnotations()[fluxResetAt]
}

// TestReconcile_SharedBindingConsumerHasTheConfiguredTries: an Application on a
// shared binding is installed and upgraded with the configured number of tries.
func TestReconcile_SharedBindingConsumerHasTheConfiguredTries(t *testing.T) {
	hr, _ := singleRegionRelease(t, sharedParameters())
	for _, action := range []string{"install", "upgrade"} {
		if n := releaseRetries(t, hr, action); n != 3 {
			t.Errorf("spec.%s.remediation.retries = %d; want 3", action, n)
		}
	}
}

// TestReconcile_SharedBindingWrittenLateIsPickedUp: the writer was slower than
// all install tries. While the binding is missing nothing is asked of Flux and
// the status names it; once it is written the release has its tries anew,
// exactly once; when these fail too, the Application stays Degraded with Flux's
// reason, without a word on the binding and without a further try.
func TestReconcile_SharedBindingWrittenLateIsPickedUp(t *testing.T) {
	hr, r := singleRegionRelease(t, sharedParameters(), writer("bp-object-bucket"), writingJob("create", objectsPath, 0))
	pass := func(message string) (string, string) {
		giveUp(t, r, hr.GetNamespace(), hr.GetName(), message)
		if err := goldenPass(t, r, "acme", "probe"); err != nil {
			t.Fatal(err)
		}
		app := readApp(t, r, "acme", "probe")
		_, _, msg := readReadyCondition(app)
		return readyConditionStatus(t, app), msg
	}
	const awaited = "which is not written yet: objects, written by the shared release bp-object-bucket (Ready=True"
	if st, msg := pass("context deadline exceeded"); st != "False" || !strings.Contains(msg, awaited) {
		t.Fatalf("the binding is missing: Ready=%s, %q; want False and %q", st, msg, awaited)
	}
	if n, at := resets(t, r, hr.GetNamespace(), hr.GetName()); n != 0 || at != "" {
		t.Fatalf("the binding is missing: %d resets (%q); want none", n, at)
	}

	if _, err := r.Dynamic.Resource(jobGVR).Namespace("shared").Update(context.Background(), writingJob("create", objectsPath, 1), metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	pass("context deadline exceeded")
	if n, at := resets(t, r, hr.GetNamespace(), hr.GetName()); n != 1 || at == "" {
		t.Fatalf("the binding is written: %d resets (%q); want one", n, at)
	}

	st, msg := pass("image not found")
	if st != "False" || !strings.Contains(msg, "image not found") || strings.Contains(msg, "shared binding") {
		t.Fatalf("another failure: Ready=%s, %q; want False with its own reason alone", st, msg)
	}
	if n, _ := resets(t, r, hr.GetNamespace(), hr.GetName()); n != 1 {
		t.Fatalf("another failure: %d resets; want no further one", n)
	}
}

// TestReconcile_SharedBindingNotKnownAsksNothing: a writer that cannot be read
// is neither missing nor written.
func TestReconcile_SharedBindingNotKnownAsksNothing(t *testing.T) {
	hr, r := singleRegionRelease(t, sharedParameters(), writer("bp-object-bucket"), writingJob("create", objectsPath, 1))
	r.Dynamic.(*dynamicfake.FakeDynamicClient).PrependReactor("list", "jobs", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("forbidden")
	})
	giveUp(t, r, hr.GetNamespace(), hr.GetName(), "context deadline exceeded")
	if err := goldenPass(t, r, "acme", "probe"); err != nil {
		t.Fatal(err)
	}
	if _, _, msg := readReadyCondition(readApp(t, r, "acme", "probe")); strings.Contains(msg, "shared binding") {
		t.Errorf("the message claims what is not known: %q", msg)
	}
	if n, _ := resets(t, r, hr.GetNamespace(), hr.GetName()); n != 0 {
		t.Errorf("%d resets; want none", n)
	}
}

// TestReconcile_SharedBindingIsNamedOnlyWhileItIsMissing: the message of an
// Application whose release is not Ready.
func TestReconcile_SharedBindingIsNamedOnlyWhileItIsMissing(t *testing.T) {
	for _, c := range []struct {
		name, status, want string
		extra              []*unstructured.Unstructured
	}{
		{"the writer is not installed", "False", "bp-object-bucket (not installed in this region)", nil},
		{"the writer has no Job yet", "Unknown", "bp-object-bucket (Ready=True", []*unstructured.Unstructured{writer("bp-object-bucket")}},
		{"its Job took a binding away", "Unknown", "bp-object-bucket (Ready=True", []*unstructured.Unstructured{writer("bp-object-bucket"), writingJob("remove", objectsPath, 1)}},
		{"its Job wrote another binding", "Unknown", "bp-object-bucket (Ready=True", []*unstructured.Unstructured{writer("bp-object-bucket"), writingJob("create", objectsPath+"0", 1)}},
		{"it is written", "Unknown", "", []*unstructured.Unstructured{writer("bp-object-bucket"), writingJob("create", objectsPath, 1)}},
	} {
		t.Run(c.name, func(t *testing.T) {
			hr, r := singleRegionRelease(t, sharedParameters(), c.extra...)
			setHRReady(t, r, hr.GetNamespace(), hr.GetName(), c.status)
			if err := goldenPass(t, r, "acme", "probe"); err != nil {
				t.Fatal(err)
			}
			got := readApp(t, r, "acme", "probe")
			_, _, msg := readReadyCondition(got)
			if st := readyConditionStatus(t, got); st == "True" || !strings.Contains(msg, c.want) || strings.Contains(msg, "shared binding") != (c.want != "") {
				t.Fatalf("Ready=%s, message %q; want not True and %q", st, msg, c.want)
			}
		})
	}
}

// TestSharedBindingWritten_ManagedWriters: the bucket and the database of a
// cloud's own service report the path in their status.
func TestSharedBindingWritten_ManagedWriters(t *testing.T) {
	bucket := func(path string) *unstructured.Unstructured {
		return reported(objectBucketGVR, "ObjectBucket", map[string]interface{}{}, map[string]interface{}{"bindingPath": path})
	}
	database := func(path string) *unstructured.Unstructured {
		return reported(postgresInstanceGVR, "PostgresInstance", map[string]interface{}{"databases": []interface{}{
			map[string]interface{}{"binding": map[string]interface{}{"path": "p/e1"}}}},
			map[string]interface{}{"databases": []interface{}{map[string]interface{}{"name": "d", "bindingPath": path}}})
	}
	for name, c := range map[string]struct {
		o    *unstructured.Unstructured
		want bool
	}{
		"bucket":                   {bucket("p/e1"), true},
		"bucket of another path":   {bucket("p/e2"), false},
		"bucket without a status":  {bucket(""), false},
		"database":                 {database("p/e1"), true},
		"database only asked for":  {database(""), false},
		"database of another path": {database("p/e10"), false},
	} {
		t.Run(name, func(t *testing.T) {
			_, r := singleRegionRelease(t, nil, writer("bp-managed"), c.o)
			got, _, err := r.sharedBindingWritten(context.Background(), sharedBinding{"a", "bp-managed", "p/e1"})
			if err != nil || got != c.want {
				t.Fatalf("written=%v, %v; want %v", got, err, c.want)
			}
		})
	}
}

// TestSharedBindings: only a binding recorded with an implementation and its
// Context is one of a shared instance.
func TestSharedBindings(t *testing.T) {
	app := &unstructured.Unstructured{Object: map[string]interface{}{"spec": map[string]interface{}{"parameters": map[string]interface{}{
		"bindings": map[string]interface{}{
			"z":    map[string]interface{}{"implementation": "bp-b", "context": map[string]interface{}{"name": "a"}},
			"a":    map[string]interface{}{"implementation": "bp-a", "path": "p", "context": map[string]interface{}{"name": "a"}},
			"own":  map[string]interface{}{"implementation": "bp-c", "path": "p"},
			"none": "text",
		}}}}}
	got := sharedBindings(app)
	if len(got) != 2 || got[0] != (sharedBinding{"a", "bp-a", "p"}) || got[1] != (sharedBinding{"z", "bp-b", ""}) {
		t.Fatalf("%+v; want a of bp-a and z of bp-b", got)
	}
	if n := len(sharedBindings(&unstructured.Unstructured{Object: map[string]interface{}{}})); n != 0 {
		t.Fatalf("%d shared bindings of an empty Application", n)
	}
}
