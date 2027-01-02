package controller

import (
	"fmt"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	k8stesting "k8s.io/client-go/testing"
)

// changeDuringThePass gives web other parameters as soon as the next pass has
// read it: at its read of the Environment.
func changeDuringThePass(t *testing.T, r *Reconciler, params map[string]interface{}) {
	t.Helper()
	dyn := r.Dynamic.(*dynamicfake.FakeDynamicClient)
	changed := readApp(t, r, "acme", "web")
	changed.SetGeneration(changed.GetGeneration() + 1)
	_ = unstructured.SetNestedMap(changed.Object, params, "spec", "parameters")
	done := false
	dyn.PrependReactor("get", "environments", func(k8stesting.Action) (bool, runtime.Object, error) {
		if !done {
			done = true
			if err := dyn.Tracker().Update(ApplicationGVR, changed, "acme"); err != nil {
				t.Error(err)
			}
		}
		return false, nil, nil
	})
}

// wantNotReleased fails when value stands in the release of web.
func wantNotReleased(t *testing.T, fg *fakeGitea, path ...string) {
	t.Helper()
	for _, o := range regionFileObjs(t, fg, "acme", testRegionA, "web") {
		if v, found, _ := unstructured.NestedFieldNoCopy(o.Object, append([]string{"spec", "values"}, path...)...); found && fmt.Sprint(v) != "1" {
			t.Errorf("released: %v = %v", path, v)
		}
	}
}

// A change that is committed while a pass runs was judged by nobody: the status
// of that pass names the generation it judged, and the next pass judges the
// change like any other.
func TestReconcile_AChangeDuringAPassIsJudged(t *testing.T) {
	limit := map[string]interface{}{"type": "object", "properties": map[string]interface{}{
		"replicas": map[string]interface{}{"type": "integer", "maximum": int64(3)},
	}}
	for _, c := range []struct {
		name, catalog, reason, words string
		schema, change               map[string]interface{}
	}{
		{"above the limit of a known version", "0.1.0", ReasonInvalid, "replicas", limit, map[string]interface{}{"replicas": int64(99)}},
		{"under a name of a known version nobody offers", "0.1.0", ReasonInvalid, "evil", limit, map[string]interface{}{"replicas": int64(1), "evil": "x"}},
		{"of an unknown version", "0.2.0", ReasonVersionUnknown, "0.1.0", nil, map[string]interface{}{"replicas": int64(99), "evil": "x"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			r, fg := unnamedWorld(t, map[string]interface{}{"replicas": int64(1)})
			catalogBecomes(t, r, "bp-web", "0.1.0", limit)
			platformWrites(t, r)
			wantTaken(t, r, fg)
			catalogBecomes(t, r, "bp-web", c.catalog, c.schema)

			judged := readApp(t, r, "acme", "web").GetGeneration()
			changeDuringThePass(t, r, c.change)
			wantTaken(t, r, fg)
			app := readApp(t, r, "acme", "web")
			if got, _, _ := unstructured.NestedInt64(app.Object, "status", "observedGeneration"); got != judged || app.GetGeneration() != judged+1 {
				t.Errorf("generation %d, observed %d, judged was %d", app.GetGeneration(), got, judged)
			}
			for range 2 {
				wantRefused(t, r, c.reason, c.words)
				wantNotReleased(t, fg, "replicas")
				wantNotReleased(t, fg, "evil")
			}
		})
	}
}
