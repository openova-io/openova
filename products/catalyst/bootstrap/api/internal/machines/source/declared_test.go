package source

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func vmScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	s := newScheme(t)
	s.AddKnownTypeWithName(VirtualMachineKind, &unstructured.Unstructured{})
	s.AddKnownTypeWithName(VirtualMachineListKind, &unstructured.UnstructuredList{})
	return s
}

func testVM(ns, name, uid string, status map[string]any) *unstructured.Unstructured {
	vm := &unstructured.Unstructured{Object: map[string]any{"spec": map[string]any{"flavor": "s-2"}}}
	vm.SetGroupVersionKind(VirtualMachineKind)
	vm.SetNamespace(ns)
	vm.SetName(name)
	vm.SetUID(types.UID(uid))
	if status != nil {
		vm.Object["status"] = status
	}
	return vm
}

func TestVirtualMachineSighting(t *testing.T) {
	vm := testVM("catalyst-infra", "db-1", "uid-1", map[string]any{"providerId": "hetzner:42", "privateAddress": "10.0.0.9", "powerState": "Stopped"})
	vm.SetLabels(map[string]string{"team": "data"})
	want := Sighting{
		ExternalID: "uid-1", DisplayName: "db-1", Class: ClassVirtualMachine, PowerState: PowerStopped,
		ProviderID: "hetzner:42", Flavor: "s-2", Addresses: []Address{{Type: "Private", IP: "10.0.0.9"}},
		Tags: map[string]string{"team": "data"},
	}
	if got := VirtualMachineSighting(vm); !reflect.DeepEqual(got, want) {
		t.Fatalf("sighting\n got %+v\nwant %+v", got, want)
	}
	// A status the module has not written yet: no provider id, no address, Unknown.
	empty := VirtualMachineSighting(testVM("catalyst-infra", "db-2", "uid-2", nil))
	if empty.ProviderID != "" || empty.Addresses != nil || empty.PowerState != PowerUnknown || empty.Tags != nil {
		t.Fatalf("an unwritten status gives %+v", empty)
	}
	for in, want := range map[string]PowerState{"Running": PowerRunning, "Stopped": PowerStopped, "": PowerUnknown, "running": PowerUnknown, "Paused": PowerUnknown} {
		if got := powerStateOf(in); got != want {
			t.Errorf("powerStateOf(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestDeclaredEnumerate(t *testing.T) {
	c := fake.NewClientBuilder().WithScheme(vmScheme(t)).WithObjects(
		testVM("catalyst-infra", "b", "uid-b", nil),
		testVM("catalyst-infra", "a", "uid-a", nil),
		testVM("other", "c", "uid-c", nil),
	).Build()
	at := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	d := &Declared{Reader: c, Namespace: "catalyst-infra", Now: func() time.Time { return at }}
	if d.Type() != TypeDeclared {
		t.Fatalf("type %q", d.Type())
	}
	e, err := d.Enumerate(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !e.Complete || len(e.Sightings) != 2 || e.Sightings[0].ExternalID != "uid-a" || e.Sightings[1].ExternalID != "uid-b" {
		t.Fatalf("enumeration %+v", e)
	}
	if want := []ScopeResult{{Name: "virtualmachines", Readable: true, Count: 2}}; !reflect.DeepEqual(e.Scopes, want) {
		t.Fatalf("scopes %+v", e.Scopes)
	}
}

func TestDeclaredEnumerateRefuses(t *testing.T) {
	failing := fake.NewClientBuilder().WithScheme(vmScheme(t)).WithInterceptorFuncs(interceptor.Funcs{
		List: func(context.Context, client.WithWatch, client.ObjectList, ...client.ListOption) error {
			return errors.New("forbidden")
		},
	}).Build()
	noUID := fake.NewClientBuilder().WithScheme(vmScheme(t)).WithInterceptorFuncs(interceptor.Funcs{
		List: func(_ context.Context, _ client.WithWatch, list client.ObjectList, _ ...client.ListOption) error {
			list.(*unstructured.UnstructuredList).Items = []unstructured.Unstructured{*testVM("catalyst-infra", "x", "", nil)}
			return nil
		},
	}).Build()
	for name, d := range map[string]*Declared{
		"list fails":   {Reader: failing, Namespace: "catalyst-infra"},
		"no uid":       {Reader: noUID, Namespace: "catalyst-infra"},
		"no namespace": {Reader: noUID},
	} {
		e, err := d.Enumerate(context.Background())
		if err == nil || e.Complete || e.Sightings != nil {
			t.Errorf("%s: err %v, enumeration %+v", name, err, e)
		}
	}
}
