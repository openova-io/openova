package render

// SEC-330 — an Application's release carries the store's listener stage of
// the Sovereign (global.openbaoListenerStage), the value every chart that
// reads secrets-lib's openova.openbao.address derives its address and scheme
// from. SetListenerStage is its only writer.

import (
	"reflect"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// release returns a HelmRelease with the given values; nil = no values key.
func release(name string, values map[string]interface{}) *unstructured.Unstructured {
	spec := map[string]interface{}{"interval": "10m"}
	if values != nil {
		spec["values"] = values
	}
	u := &unstructured.Unstructured{Object: map[string]interface{}{"spec": spec}}
	u.SetAPIVersion("helm.toolkit.fluxcd.io/v2")
	u.SetKind("HelmRelease")
	u.SetName(name)
	return u
}

func globalOf(o *unstructured.Unstructured) interface{} {
	g, _, _ := unstructured.NestedFieldNoCopy(o.Object, "spec", "values", "global")
	return g
}

func TestSetListenerStage_IsWrittenOverTheParameters(t *testing.T) {
	t.Parallel()
	for _, stage := range []string{"both-clients-plain", "both-clients-tls", "tls"} {
		// Two legs that share one values map, as the fan-out may hand them over.
		user := map[string]interface{}{"imageRegistry": "harbor.example", "openbaoListenerStage": "other"}
		values := map[string]interface{}{"replicas": int64(1), "global": user}
		legs := []*unstructured.Unstructured{release("a", values), release("b", values), release("no-values", nil)}
		if err := SetListenerStage(legs, stage); err != nil {
			t.Fatalf("stage %s: %v", stage, err)
		}
		want := map[string]interface{}{"imageRegistry": "harbor.example", "openbaoListenerStage": stage}
		for _, o := range legs[:2] {
			if g := globalOf(o); !reflect.DeepEqual(g, want) {
				t.Errorf("stage %s, %s: values.global = %v, want %v", stage, o.GetName(), g, want)
			}
			if n, _, _ := unstructured.NestedInt64(o.Object, "spec", "values", "replicas"); n != 1 {
				t.Errorf("stage %s, %s: another value was lost", stage, o.GetName())
			}
		}
		if g := globalOf(legs[2]); !reflect.DeepEqual(g, map[string]interface{}{"openbaoListenerStage": stage}) {
			t.Errorf("stage %s: a release without values has global %v", stage, g)
		}
		if user["openbaoListenerStage"] != "other" || len(user) != 2 {
			t.Errorf("stage %s: the Application's own parameters were changed: %v", stage, user)
		}
	}
}

func TestSetListenerStage_ReplacesANonMapGlobal(t *testing.T) {
	t.Parallel()
	o := release("a", map[string]interface{}{"global": "not-a-map"})
	if err := SetListenerStage([]*unstructured.Unstructured{o}, "tls"); err != nil {
		t.Fatal(err)
	}
	if g := globalOf(o); !reflect.DeepEqual(g, map[string]interface{}{"openbaoListenerStage": "tls"}) {
		t.Errorf("values.global = %v, want only the stage", g)
	}
}

func TestSetListenerStage_EmptyWritesNothing(t *testing.T) {
	t.Parallel()
	o := release("a", nil)
	before := o.DeepCopy()
	if err := SetListenerStage([]*unstructured.Unstructured{o}, ""); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(o, before) {
		t.Errorf("with no stage the release became %v", o.Object)
	}
}

func TestSetListenerStage_TouchesHelmReleasesOnly(t *testing.T) {
	t.Parallel()
	o := release("a", nil)
	o.SetKind("ConfigMap")
	before := o.DeepCopy()
	if err := SetListenerStage([]*unstructured.Unstructured{o}, "tls"); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(o, before) {
		t.Errorf("a ConfigMap became %v", o.Object)
	}
}

func TestSetListenerStage_Fails(t *testing.T) {
	t.Parallel()
	o := release("a", nil)
	before := o.DeepCopy()
	if err := SetListenerStage([]*unstructured.Unstructured{o}, "plain"); err == nil {
		t.Error("an unknown listener stage was written, want an error")
	}
	if !reflect.DeepEqual(o, before) {
		t.Errorf("an unknown stage changed the release to %v", o.Object)
	}
	delete(o.Object, "spec")
	if err := SetListenerStage([]*unstructured.Unstructured{o}, "tls"); err == nil {
		t.Error("a release without a spec passed, want an error")
	}
}
