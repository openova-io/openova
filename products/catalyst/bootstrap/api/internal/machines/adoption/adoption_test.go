package adoption

import (
	"errors"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/intent"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/machines/apis/v1alpha1"
)

// cache is an intent.ObjectCache over a map keyed kind/namespace/name.
type cache map[string]*unstructured.Unstructured

func (c cache) Get(_, kind, namespace, name string) *unstructured.Unstructured {
	return c[kind+"/"+namespace+"/"+name]
}

func (c cache) Watch(string, string) (<-chan intent.CacheEvent, func()) {
	return nil, func() {}
}

func blueprint(props ...string) *unstructured.Unstructured {
	p := map[string]interface{}{"flavor": map[string]interface{}{"type": "string"}}
	for _, k := range props {
		p[k] = map[string]interface{}{}
	}
	return &unstructured.Unstructured{Object: map[string]interface{}{
		"spec": map[string]interface{}{"configSchema": map[string]interface{}{"properties": p}},
	}}
}

func machine() *v1alpha1.Machine {
	return &v1alpha1.Machine{
		ObjectMeta: metav1.ObjectMeta{Name: "web-1", Namespace: "catalyst-infra"},
		Spec:       v1alpha1.MachineSpec{ExternalID: "4f1c-77aa"},
		Status: v1alpha1.MachineStatus{
			Ownership:      v1alpha1.OwnershipUnmanaged,
			PowerState:     "Running",
			PrimaryAddress: "10.0.4.12",
			Shape:          &v1alpha1.Shape{Flavor: "s6.large.2", VCPU: 2, MemoryMiB: 4096},
		},
	}
}

func request() Request {
	return Request{Organization: "acme", Environment: "acme-prod", Region: "me-east-215-a", Image: "ubuntu-24.04", Blueprint: "bp-virtual-machine", BlueprintVersion: "1.2.0"}
}

func TestApplicationCarriesTheObservedShape(t *testing.T) {
	obj, err := Application(machine(), request())
	if err != nil {
		t.Fatal(err)
	}
	p, _, _ := unstructured.NestedMap(obj.Object, "spec", "parameters")
	want := map[string]interface{}{
		"flavor": "s6.large.2", "image": "ubuntu-24.04", "powerState": "Running", "privateAddress": "10.0.4.12",
		"deletionProtection": true, ParamCloudID: "4f1c-77aa", ParamObserveOnly: true,
	}
	if len(p) != len(want) {
		t.Fatalf("parameters %v, want %v", p, want)
	}
	for k, v := range want {
		if p[k] != v {
			t.Errorf("parameter %s = %v, want %v", k, p[k], v)
		}
	}
	if obj.GetName() != "web-1" || obj.GetNamespace() != "acme" {
		t.Errorf("Application %s/%s, want acme/web-1", obj.GetNamespace(), obj.GetName())
	}
	if bp, _, _ := unstructured.NestedString(obj.Object, "spec", "blueprintRef", "name"); bp != "bp-virtual-machine" {
		t.Errorf("blueprint %q, want bp-virtual-machine", bp)
	}
	if mode, _, _ := unstructured.NestedString(obj.Object, "spec", "placement", "mode"); mode != "singleton" {
		t.Errorf("placement mode %q, want singleton", mode)
	}
}

func TestApplicationRefusesAMachineWithoutShapeOrID(t *testing.T) {
	noShape := machine()
	noShape.Status.Shape = nil
	noID := machine()
	noID.Spec.ExternalID = ""
	badReq := request()
	badReq.Organization = "Acme_Org"
	noBlueprint := request()
	noBlueprint.Blueprint = ""
	for name, c := range map[string]struct {
		m   *v1alpha1.Machine
		req Request
	}{"no shape": {noShape, request()}, "no externalId": {noID, request()}, "bad organization": {machine(), badReq}, "no blueprint": {machine(), noBlueprint}} {
		if _, err := Application(c.m, c.req); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: err %v, want ErrInvalid", name, err)
		}
	}
}

func TestAdoptsReadsTheBlueprintsDeclaration(t *testing.T) {
	d := intent.Deps{Cache: cache{
		"blueprint//bp-virtual-machine": blueprint(ParamCloudID, ParamObserveOnly),
		"blueprint//bp-half":            blueprint(ParamCloudID),
		"blueprint//bp-plain":           blueprint(),
	}}
	if err := Adopts(d, "bp-virtual-machine"); err != nil {
		t.Errorf("a Blueprint declaring both values: %v", err)
	}
	for _, name := range []string{"bp-half", "bp-plain", "bp-absent"} {
		if err := Adopts(d, name); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: err %v, want ErrInvalid", name, err)
		}
	}
	if err := Adopts(intent.Deps{}, "bp-virtual-machine"); !errors.Is(err, ErrInvalid) {
		t.Errorf("no cache: err %v, want ErrInvalid", err)
	}
}

func TestAdoptedMatchesTheCloudID(t *testing.T) {
	obj, err := Application(machine(), request())
	if err != nil {
		t.Fatal(err)
	}
	d := intent.Deps{Cache: cache{"application/acme/web-1": obj}}
	if err := Adopted(d, "acme", "web-1", "4f1c-77aa"); err != nil {
		t.Errorf("the adopting Application: %v", err)
	}
	for name, c := range map[string][3]string{
		"another machine": {"acme", "web-1", "9e0d-1234"},
		"no Application":  {"acme", "web-2", "4f1c-77aa"},
		"no cloud id":     {"acme", "web-1", ""},
	} {
		if err := Adopted(d, c[0], c[1], c[2]); !errors.Is(err, ErrNotAdoption) {
			t.Errorf("%s: err %v, want ErrNotAdoption", name, err)
		}
	}
}

func TestPromoteValues(t *testing.T) {
	obj, err := Application(machine(), request())
	if err != nil {
		t.Fatal(err)
	}
	if err := PromoteValues("9e0d-1234")(obj); !errors.Is(err, ErrNotAdoption) {
		t.Errorf("another machine's id: err %v, want ErrNotAdoption", err)
	}
	if v, _, _ := unstructured.NestedBool(obj.Object, "spec", "parameters", ParamObserveOnly); !v {
		t.Errorf("a refused promotion changed adoptObserveOnly")
	}
	if err := PromoteValues("4f1c-77aa")(obj); err != nil {
		t.Fatal(err)
	}
	if v, _, _ := unstructured.NestedBool(obj.Object, "spec", "parameters", ParamObserveOnly); v {
		t.Errorf("adoptObserveOnly still true after promotion")
	}
	plain := &unstructured.Unstructured{Object: map[string]interface{}{"spec": map[string]interface{}{"parameters": map[string]interface{}{}}}}
	if err := PromoteValues("")(plain); !errors.Is(err, ErrNotAdoption) {
		t.Errorf("err %v, want ErrNotAdoption", err)
	}
}

func TestZeroChange(t *testing.T) {
	ws := func(plan string, set bool) *unstructured.Unstructured {
		u := &unstructured.Unstructured{Object: map[string]interface{}{}}
		if set {
			u.SetAnnotations(map[string]string{AnnotationLastPlan: plan})
		}
		return u
	}
	cases := []struct {
		name string
		ws   *unstructured.Unstructured
		want error
	}{
		{"zero", ws("add=0 change=0 destroy=0", true), nil},
		{"zero reordered", ws("destroy=0 add=0 change=0", true), nil},
		{"a change", ws("add=0 change=1 destroy=0", true), ErrPlanHasChanges},
		{"a replace", ws("add=1 change=0 destroy=1", true), ErrPlanHasChanges},
		{"no record", ws("", false), ErrPlanUnknown},
		{"no Workspace", nil, ErrPlanUnknown},
		{"missing count", ws("add=0 change=0", true), ErrPlanUnknown},
		{"duplicate count", ws("add=0 add=0 destroy=0", true), ErrPlanUnknown},
		{"negative", ws("add=-1 change=0 destroy=0", true), ErrPlanUnknown},
		{"garbage", ws("No changes.", true), ErrPlanUnknown},
	}
	for _, c := range cases {
		err := ZeroChange(c.ws)
		if (c.want == nil) != (err == nil) || (c.want != nil && !errors.Is(err, c.want)) {
			t.Errorf("%s: err %v, want %v", c.name, err, c.want)
		}
	}
}
