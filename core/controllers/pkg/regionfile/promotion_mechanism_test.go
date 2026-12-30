package regionfile

import (
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func hr(values map[string]interface{}) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "helm.toolkit.fluxcd.io/v2",
		"kind":       "HelmRelease",
		"metadata":   map[string]interface{}{"name": "x", "namespace": "n"},
		"spec":       map[string]interface{}{"values": values},
	}}
}

func topo(mode string) map[string]interface{} {
	return map[string]interface{}{"openova": map[string]interface{}{"topology": map[string]interface{}{
		"mode": mode, "self": "a", "primary": "a", "peers": []interface{}{"b"}}}}
}

func TestDeclarePromotionMechanism(t *testing.T) {
	multi := hr(topo("active-hot-standby"))
	single := hr(topo("singleton"))
	manual := hr(topo("active-hot-standby"))
	_ = unstructured.SetNestedField(manual.Object, "manual", "spec", "values", "database", "topology", "promotion", "mechanism")
	plain := hr(map[string]interface{}{"replicas": int64(1)})
	cm := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "v1", "kind": "ConfigMap",
		"metadata": map[string]interface{}{"name": "bp-x-topology", "namespace": "flux-system"},
		"data":     map[string]interface{}{TopologyValuesKey: "openova:\n  topology:\n    mode: active-hot-standby\n"},
	}}
	n, err := DeclarePromotionMechanism([]*unstructured.Unstructured{multi, single, manual, plain, cm}, "continuum")
	if err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("changed=%d, want 1 (only the undeclared multi-region HelmRelease)", n)
	}
	get := func(o *unstructured.Unstructured) string {
		s, _, _ := unstructured.NestedString(o.Object, "spec", "values", "database", "topology", "promotion", "mechanism")
		return s
	}
	if got := get(multi); got != "continuum" {
		t.Errorf("multi-region HR mechanism=%q, want continuum", got)
	}
	if got := get(single); got != "" {
		t.Errorf("singleton HR mechanism=%q, want unset", got)
	}
	if got := get(manual); got != "manual" {
		t.Errorf("explicit manual overwritten: %q", got)
	}
	if got := get(plain); got != "" {
		t.Errorf("HR without topology contract got mechanism %q", got)
	}
	if raw, _, _ := unstructured.NestedString(cm.Object, "data", TopologyValuesKey); raw != "openova:\n  topology:\n    mode: active-hot-standby\n" {
		t.Errorf("topology ConfigMap modified: %q", raw)
	}
}

// A failed upgrade of a region that has just become the Primary is tried again,
// never rolled back to the values that make its database a replica.
func TestRetryUpgradesWithoutRollback(t *testing.T) {
	multi := hr(topo("active-hot-standby"))
	_ = unstructured.SetNestedField(multi.Object, int64(3), "spec", "upgrade", "remediation", "retries")
	single := hr(topo("singleton"))
	plain := hr(map[string]interface{}{"replicas": int64(1)})
	n, err := RetryUpgradesWithoutRollback([]*unstructured.Unstructured{multi, single, plain})
	if err != nil || n != 1 {
		t.Fatalf("changed=%d err=%v, want 1", n, err)
	}
	if s, _, _ := unstructured.NestedString(multi.Object, "spec", "upgrade", "strategy", "name"); s != "RetryOnFailure" {
		t.Errorf("multi-region upgrade strategy = %q, want RetryOnFailure", s)
	}
	for name, o := range map[string]*unstructured.Unstructured{"singleton": single, "no contract": plain} {
		if _, found, _ := unstructured.NestedMap(o.Object, "spec", "upgrade", "strategy"); found {
			t.Errorf("%s: the upgrade strategy changed", name)
		}
	}
	if n, _ := RetryUpgradesWithoutRollback([]*unstructured.Unstructured{multi}); n != 0 {
		t.Errorf("not idempotent: %d", n)
	}
}

func TestDisableDestructiveInstallRemediation(t *testing.T) {
	multi := hr(topo("active-hot-standby"))
	_ = unstructured.SetNestedField(multi.Object, int64(3), "spec", "install", "remediation", "retries")
	single := hr(topo("singleton"))
	_ = unstructured.SetNestedField(single.Object, int64(3), "spec", "install", "remediation", "retries")
	n, err := DisableDestructiveInstallRemediation([]*unstructured.Unstructured{multi, single})
	if err != nil || n != 1 {
		t.Fatalf("changed=%d err=%v, want 1", n, err)
	}
	r, _, _ := unstructured.NestedInt64(multi.Object, "spec", "install", "remediation", "retries")
	last, found, _ := unstructured.NestedBool(multi.Object, "spec", "install", "remediation", "remediateLastFailure")
	if r != 0 || !found || last {
		t.Fatalf("multi-region install remediation = retries %d remediateLastFailure %v(found %v)", r, last, found)
	}
	if r, _, _ := unstructured.NestedInt64(single.Object, "spec", "install", "remediation", "retries"); r != 3 {
		t.Fatalf("singleton install remediation changed: %d", r)
	}
	if n, _ := DisableDestructiveInstallRemediation([]*unstructured.Unstructured{multi}); n != 0 {
		t.Fatalf("not idempotent: %d", n)
	}
}
