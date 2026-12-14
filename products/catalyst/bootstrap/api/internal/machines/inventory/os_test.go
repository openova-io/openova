package inventory

import (
	"context"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/machines/apis/v1alpha1"
)

// A source that gives no OS is not the writer of the field: an enumeration of it keeps
// the OS the facts run of the operations controller wrote on the Machine.
func TestReconcileKeepsTheOSWhenTheSourceGivesNone(t *testing.T) {
	w := newSourcesWorld(t, nil, nil, machineSource(appsKey, declaredSpec()), virtualMachine("apps", "vm-a", "uid-a", "hetzner:1", "10.1.0.5"))
	w.key = appsKey
	w.mustReconcile()
	m := w.machinesIn("apps")["uid-a"]
	if m == nil || m.Status.OS != nil {
		t.Fatalf("the declared source gave an OS or no Machine: %+v", m)
	}
	u := newObject(v1alpha1.MachineKind)
	if err := w.c.Get(context.Background(), client.ObjectKey{Namespace: "apps", Name: m.Name}, u); err != nil {
		t.Fatal(err)
	}
	if err := unstructured.SetNestedMap(u.Object, map[string]interface{}{"family": "ubuntu", "version": "22.04"}, "status", "os"); err != nil {
		t.Fatal(err)
	}
	if err := w.c.Status().Update(context.Background(), u); err != nil {
		t.Fatal(err)
	}
	w.mustReconcile()
	want := v1alpha1.OS{Family: "ubuntu", Version: "22.04"}
	if got := w.machinesIn("apps")["uid-a"].Status.OS; got == nil || *got != want {
		t.Fatalf("the enumeration of a source without an OS changed the OS the facts run wrote: %+v, want %+v", got, want)
	}
}
