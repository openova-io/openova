package controller

import (
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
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

// TestReconcile_SharedBindingConsumerNeverGivesUp: the install of an Application
// that waits for a shared binding is tried again without end, and its upgrade
// keeps the configured number.
func TestReconcile_SharedBindingConsumerNeverGivesUp(t *testing.T) {
	hr, _ := singleRegionRelease(t, sharedParameters())
	if n := releaseRetries(t, hr, "install"); n != retryWithoutEnd {
		t.Errorf("spec.install.remediation.retries = %d; want %d: a writer slower than the attempts leaves the release stalled", n, retryWithoutEnd)
	}
	if n := releaseRetries(t, hr, "upgrade"); n != 3 {
		t.Errorf("spec.upgrade.remediation.retries = %d; want 3", n)
	}
}

// TestReconcile_SharedBindingIsNamedWhileItIsAwaited: an Application whose
// release is not Ready says which shared binding it starts on and what the
// release that writes it reports, is never Ready meanwhile, and once its own
// release is Ready the sentence is gone.
func TestReconcile_SharedBindingIsNamedWhileItIsAwaited(t *testing.T) {
	const awaited = "its shared binding exists: objects, written by the shared release bp-object-bucket"
	for _, c := range []struct {
		name, status, want string
		extra              []*unstructured.Unstructured
	}{
		{"the writer is Ready", "Unknown", awaited + " (Ready=True", []*unstructured.Unstructured{makeSlotHR("flux-system", "bp-object-bucket", "True", "ok")}},
		{"the writer is missing", "False", awaited + " (not installed in this region)", nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			hr, r := singleRegionRelease(t, sharedParameters(), c.extra...)
			setHRReady(t, r, hr.GetNamespace(), hr.GetName(), c.status)
			if err := goldenPass(t, r, "acme", "probe"); err != nil {
				t.Fatal(err)
			}
			got := readApp(t, r, "acme", "probe")
			_, _, msg := readReadyCondition(got)
			if st := readyConditionStatus(t, got); st == "True" || !strings.Contains(msg, c.want) {
				t.Fatalf("Ready=%s, message %q; want not True and %q", st, msg, c.want)
			}
			setHRReady(t, r, hr.GetNamespace(), hr.GetName(), "True")
			if err := goldenPass(t, r, "acme", "probe"); err != nil {
				t.Fatal(err)
			}
			if _, _, msg := readReadyCondition(readApp(t, r, "acme", "probe")); strings.Contains(msg, "shared binding") {
				t.Fatalf("the release is Ready and the message still waits: %q", msg)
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
			"a":    map[string]interface{}{"implementation": "bp-a", "context": map[string]interface{}{"name": "a"}},
			"own":  map[string]interface{}{"implementation": "bp-c", "path": "p"},
			"none": "text",
		}}}}}
	got := sharedBindings(app)
	if len(got) != 2 || got[0] != (sharedBinding{"a", "bp-a"}) || got[1] != (sharedBinding{"z", "bp-b"}) {
		t.Fatalf("%+v; want a of bp-a and z of bp-b", got)
	}
	if n := len(sharedBindings(&unstructured.Unstructured{Object: map[string]interface{}{}})); n != 0 {
		t.Fatalf("%d shared bindings of an empty Application", n)
	}
}
