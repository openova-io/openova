package landingtest_test

import (
	"context"
	"reflect"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	migrationv1alpha1 "github.com/openova-io/openova/products/vm-migration/api/v1alpha1"
	"github.com/openova-io/openova/products/vm-migration/internal/landing"
	"github.com/openova-io/openova/products/vm-migration/internal/landing/landingtest"
)

func workspace(name string) *unstructured.Unstructured {
	ws := &unstructured.Unstructured{}
	ws.SetGroupVersionKind(landing.GVK)
	ws.SetNamespace("acme-prod")
	ws.SetName(name)
	ws.Object["spec"] = map[string]interface{}{"forProvider": map[string]interface{}{
		"source": "Remote",
		"module": "git::https://gitea.example.test/catalog/infra.git//providers/local/day2/virtualmachine",
		"vars": []interface{}{
			map[string]interface{}{"key": "landing_stage", "value": "port"},
			map[string]interface{}{"key": "private_address", "value": "10.0.1.20"},
			map[string]interface{}{"key": "power_state", "value": "Stopped"},
		},
	}}
	return ws
}

func setup(t *testing.T, name string) (client.WithWatch, *landingtest.Provider, client.ObjectKey) {
	t.Helper()
	c, err := landingtest.NewClient()
	if err != nil {
		t.Fatal(err)
	}
	ws := workspace(name)
	if err := c.Create(context.Background(), ws); err != nil {
		t.Fatal(err)
	}
	return c, &landingtest.Provider{Client: c}, client.ObjectKeyFromObject(ws)
}

func get(t *testing.T, c client.Client, key client.ObjectKey) *unstructured.Unstructured {
	t.Helper()
	ws := &unstructured.Unstructured{}
	ws.SetGroupVersionKind(landing.GVK)
	if err := c.Get(context.Background(), key, ws); err != nil {
		t.Fatalf("get %s: %v", key, err)
	}
	return ws
}

func conditions(t *testing.T, ws *unstructured.Unstructured) map[string]map[string]interface{} {
	t.Helper()
	list, _, err := unstructured.NestedSlice(ws.Object, "status", "conditions")
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]map[string]interface{}{}
	for _, item := range list {
		c, _ := item.(map[string]interface{})
		conditionType, _ := c["type"].(string)
		out[conditionType] = c
	}
	return out
}

// TestTheClientCountsTheGenerationOfTheSpec walks one Workspace through every
// write the API server counts or does not count, then deletes it: the Delete
// that sets the deletion timestamp adds one, the next Delete does not, and
// the patch that removes the last finalizer returns nil with the Workspace
// gone. The real client does not write the answer of a Delete into the
// caller's object, so after a Delete the caller's object keeps its
// generation. A watch counts the store writes of each step: a patch that
// changes the spec writes twice (the patch, then the generation), any other
// patch or update writes once. The writes of a Delete are the fake's own and
// are not counted.
func TestTheClientCountsTheGenerationOfTheSpec(t *testing.T) {
	ctx := context.Background()
	c, _, key := setup(t, "land-a")
	list := &unstructured.UnstructuredList{}
	list.SetGroupVersionKind(landing.GVK.GroupVersion().WithKind(landing.GVK.Kind + "List"))
	w, err := c.Watch(ctx, list, client.InNamespace(key.Namespace))
	if err != nil {
		t.Fatal(err)
	}
	defer w.Stop()
	// writes drains the events the store has sent since the last call; the
	// fake sends them before the write returns.
	writes := func() int {
		n := 0
		for {
			select {
			case <-w.ResultChan():
				n++
			default:
				return n
			}
		}
	}
	steps := []struct {
		name   string
		change func(*unstructured.Unstructured) error
		want   int64
		// deleted: a Delete, which leaves the caller's object as it was.
		deleted bool
		writes  int
	}{
		{"created", func(*unstructured.Unstructured) error { return nil }, 1, false, 0},
		{"label patched", func(ws *unstructured.Unstructured) error {
			patch := client.MergeFrom(ws.DeepCopy())
			ws.SetLabels(map[string]string{"a": "b"})
			return c.Patch(ctx, ws, patch)
		}, 1, false, 1},
		{"spec patched", func(ws *unstructured.Unstructured) error {
			patch := client.MergeFrom(ws.DeepCopy())
			if err := unstructured.SetNestedStringSlice(ws.Object, []string{"Observe"}, "spec", "managementPolicies"); err != nil {
				return err
			}
			return c.Patch(ctx, ws, patch)
		}, 2, false, 2},
		{"spec patched to the same value", func(ws *unstructured.Unstructured) error {
			patch := client.MergeFrom(ws.DeepCopy())
			if err := unstructured.SetNestedStringSlice(ws.Object, []string{"Observe"}, "spec", "managementPolicies"); err != nil {
				return err
			}
			return c.Patch(ctx, ws, patch)
		}, 2, false, 1},
		{"spec updated", func(ws *unstructured.Unstructured) error {
			unstructured.RemoveNestedField(ws.Object, "spec", "managementPolicies")
			return c.Update(ctx, ws)
		}, 3, false, 1},
		{"status updated", func(ws *unstructured.Unstructured) error {
			ws.Object["status"] = map[string]interface{}{"atProvider": map[string]interface{}{"checksum": "x"}}
			return c.Status().Update(ctx, ws)
		}, 3, false, 1},
		{"metadata updated", func(ws *unstructured.Unstructured) error {
			ws.SetAnnotations(map[string]string{"note": "kept"})
			ws.SetFinalizers([]string{landingtest.Finalizer})
			return c.Update(ctx, ws)
		}, 3, false, 1},
		{"deleted", func(ws *unstructured.Unstructured) error {
			return c.Delete(ctx, ws)
		}, 4, true, 0},
		{"deleted again", func(ws *unstructured.Unstructured) error {
			return c.Delete(ctx, ws)
		}, 4, true, 0},
	}
	for _, step := range steps {
		ws := get(t, c, key)
		before := ws.GetGeneration()
		if err := step.change(ws); err != nil {
			t.Fatalf("%s: %v", step.name, err)
		}
		if n := writes(); !step.deleted && n != step.writes {
			t.Errorf("%s: %d store writes, want %d", step.name, n, step.writes)
		}
		if got := get(t, c, key).GetGeneration(); got != step.want {
			t.Errorf("%s: generation %d, want %d", step.name, got, step.want)
		}
		callerWant := step.want
		if step.deleted {
			callerWant = before
		}
		if ws.GetGeneration() != callerWant {
			t.Errorf("%s: the caller's object has generation %d, want %d", step.name, ws.GetGeneration(), callerWant)
		}
	}
	if get(t, c, key).GetDeletionTimestamp() == nil {
		t.Fatal("the finalizer did not hold the Workspace")
	}

	ws := get(t, c, key)
	patch := client.MergeFrom(ws.DeepCopy())
	ws.SetFinalizers(nil)
	if err := c.Patch(ctx, ws, patch); err != nil {
		t.Errorf("the patch that removes the last finalizer: %v", err)
	}
	if err := c.Get(ctx, key, ws); !apierrors.IsNotFound(err) {
		t.Errorf("after its last finalizer: %v, want NotFound", err)
	}
}

// TestTheClientDeletesWhatHoldsNoFinalizer: a Workspace without finalizers,
// and an object of another kind, are deleted at once.
func TestTheClientDeletesWhatHoldsNoFinalizer(t *testing.T) {
	ctx := context.Background()
	c, _, key := setup(t, "land-f")
	migration := &migrationv1alpha1.Migration{ObjectMeta: metav1.ObjectMeta{Namespace: "acme-prod", Name: "m1"}}
	if err := c.Create(ctx, migration); err != nil {
		t.Fatal(err)
	}
	for _, obj := range []client.Object{get(t, c, key), migration} {
		if err := c.Delete(ctx, obj); err != nil {
			t.Errorf("delete %T: %v", obj, err)
		}
		if err := c.Get(ctx, client.ObjectKeyFromObject(obj), obj); !apierrors.IsNotFound(err) {
			t.Errorf("%T after its deletion: %v, want NotFound", obj, err)
		}
	}
}

func TestProviderAppliesAndStampsTheGeneration(t *testing.T) {
	ctx := context.Background()
	c, p, key := setup(t, "land-b")
	p.ExtraOutputs = map[string]interface{}{"mtu": int64(1500)}
	if err := p.Reconcile(ctx, key); err != nil {
		t.Fatal(err)
	}
	ws := get(t, c, key)
	if !reflect.DeepEqual(ws.GetFinalizers(), []string{landingtest.Finalizer}) {
		t.Errorf("finalizers = %v", ws.GetFinalizers())
	}
	for name, c := range conditions(t, ws) {
		if c["status"] != "True" || c["observedGeneration"] != int64(1) {
			t.Errorf("%s = %v, want True at generation 1", name, c)
		}
	}
	if len(conditions(t, ws)) != 2 {
		t.Errorf("conditions = %v, want Synced and Ready", conditions(t, ws))
	}
	ready, outputs, _ := landing.Observe(ws)
	if !ready || outputs["port_id"] != "port-land-b" || outputs["private_address"] != "10.0.1.20" || outputs["mtu"] != "1500" {
		t.Errorf("Observe = %v %v", ready, outputs)
	}
	if _, hasCloudID := outputs["cloud_id"]; hasCloudID {
		t.Error("a cloud id at stage port")
	}
	if p.Applied["land-b"] != 1 {
		t.Errorf("applied %d times, want 1", p.Applied["land-b"])
	}
}

// TestProviderWithAnAssignedAddressPlaysTheLocalModule: a module that does
// not honour private_address reports no address at stage port and the
// address its network gave at stage server.
func TestProviderWithAnAssignedAddressPlaysTheLocalModule(t *testing.T) {
	ctx := context.Background()
	c, p, key := setup(t, "land-e")
	p.AssignedAddress = "172.18.0.7"
	if err := p.Reconcile(ctx, key); err != nil {
		t.Fatal(err)
	}
	ready, outputs, _ := landing.Observe(get(t, c, key))
	if !ready || outputs["private_address"] != "" {
		t.Fatalf("stage port: Observe = %v %v, want ready with no address", ready, outputs)
	}
	ws := get(t, c, key)
	vars, _, _ := unstructured.NestedSlice(ws.Object, "spec", "forProvider", "vars")
	vars[0] = map[string]interface{}{"key": "landing_stage", "value": "server"}
	if err := unstructured.SetNestedSlice(ws.Object, vars, "spec", "forProvider", "vars"); err != nil {
		t.Fatal(err)
	}
	if err := c.Update(ctx, ws); err != nil {
		t.Fatal(err)
	}
	if err := p.Reconcile(ctx, key); err != nil {
		t.Fatal(err)
	}
	ready, outputs, _ = landing.Observe(get(t, c, key))
	if !ready || outputs["private_address"] != "172.18.0.7" || outputs["cloud_id"] != "server-land-e" {
		t.Fatalf("stage server: Observe = %v %v, want ready on 172.18.0.7, not the asked 10.0.1.20", ready, outputs)
	}
}

func TestProviderFailsAtTheCurrentGeneration(t *testing.T) {
	ctx := context.Background()
	c, p, key := setup(t, "land-c")
	p.Fail = map[string]string{"land-c": "apply: quota exceeded"}
	if err := p.Reconcile(ctx, key); err != nil {
		t.Fatal(err)
	}
	synced := conditions(t, get(t, c, key))["Synced"]
	if synced["status"] != "False" || synced["message"] != "apply: quota exceeded" || synced["observedGeneration"] != int64(1) {
		t.Errorf("Synced = %v, want False with the message at generation 1", synced)
	}
	if ready, _, message := landing.Observe(get(t, c, key)); ready || message != "apply: quota exceeded" {
		t.Errorf("Observe = %v %q", ready, message)
	}
	if p.Applied["land-c"] != 0 {
		t.Errorf("applied %d times, want 0", p.Applied["land-c"])
	}
}

func TestProviderUnderObserveOnlyKeepsTheOutputs(t *testing.T) {
	ctx := context.Background()
	c, p, key := setup(t, "land-d")
	if err := p.Reconcile(ctx, key); err != nil {
		t.Fatal(err)
	}
	ws := get(t, c, key)
	before, _, _ := unstructured.NestedMap(ws.Object, "status", "atProvider", "outputs")
	patch := client.MergeFrom(ws.DeepCopy())
	if err := unstructured.SetNestedStringSlice(ws.Object, []string{"Observe"}, "spec", "managementPolicies"); err != nil {
		t.Fatal(err)
	}
	if err := c.Patch(ctx, ws, patch); err != nil {
		t.Fatal(err)
	}
	if err := p.Reconcile(ctx, key); err != nil {
		t.Fatal(err)
	}
	ws = get(t, c, key)
	after, _, _ := unstructured.NestedMap(ws.Object, "status", "atProvider", "outputs")
	if len(before) == 0 || !reflect.DeepEqual(before, after) {
		t.Errorf("outputs %v became %v", before, after)
	}
	if p.Applied["land-d"] != 1 {
		t.Errorf("applied %d times, want 1", p.Applied["land-d"])
	}
	if synced := conditions(t, ws)["Synced"]; synced["observedGeneration"] != int64(2) {
		t.Errorf("Synced = %v, want generation 2", synced)
	}
}

func TestProviderDeletion(t *testing.T) {
	cases := []struct {
		name          string
		policies      []string
		wantDestroyed bool
	}{
		{"default policies", nil, true},
		{"all", []string{"*"}, true},
		{"observe and delete", []string{"Observe", "Delete"}, true},
		{"observe only", []string{"Observe"}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			c, p, key := setup(t, "land-e")
			if err := p.Reconcile(ctx, key); err != nil {
				t.Fatal(err)
			}
			ws := get(t, c, key)
			if tc.policies != nil {
				patch := client.MergeFrom(ws.DeepCopy())
				if err := unstructured.SetNestedStringSlice(ws.Object, tc.policies, "spec", "managementPolicies"); err != nil {
					t.Fatal(err)
				}
				if err := c.Patch(ctx, ws, patch); err != nil {
					t.Fatal(err)
				}
			}
			if err := c.Delete(ctx, ws); err != nil {
				t.Fatal(err)
			}
			if get(t, c, key).GetDeletionTimestamp() == nil {
				t.Fatal("the finalizer did not hold the Workspace")
			}
			if err := p.Reconcile(ctx, key); err != nil {
				t.Fatal(err)
			}
			destroyed := reflect.DeepEqual(p.Destroyed, []string{"land-e"}) && len(p.Orphaned) == 0
			orphaned := reflect.DeepEqual(p.Orphaned, []string{"land-e"}) && len(p.Destroyed) == 0
			if (tc.wantDestroyed && !destroyed) || (!tc.wantDestroyed && !orphaned) {
				t.Errorf("destroyed %v orphaned %v", p.Destroyed, p.Orphaned)
			}
			want := tc.policies
			if want == nil {
				want = []string{}
			}
			if got := p.PoliciesAtDeletion["land-e"]; len(got) != len(want) || (len(want) > 0 && !reflect.DeepEqual(got, want)) {
				t.Errorf("policies at deletion = %v, want %v", got, want)
			}
			ws = &unstructured.Unstructured{}
			ws.SetGroupVersionKind(landing.GVK)
			if err := c.Get(ctx, key, ws); err == nil {
				t.Error("the Workspace is still there")
			}
			if err := p.Reconcile(ctx, key); err != nil {
				t.Errorf("reconcile of a gone Workspace: %v", err)
			}
		})
	}
}
