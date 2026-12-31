package render

import (
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/yaml"
)

func TestSetRouteDNSWriter_KeepsStandingPostRenderersAndOtherKinds(t *testing.T) {
	t.Parallel()
	hr := release("a", nil)
	standing := map[string]interface{}{"kustomize": map[string]interface{}{"images": []interface{}{}}}
	hr.Object["spec"].(map[string]interface{})["postRenderers"] = []interface{}{standing}
	other := &unstructured.Unstructured{Object: map[string]interface{}{"kind": "Secret"}}
	if err := SetRouteDNSWriter([]*unstructured.Unstructured{hr, other}); err != nil {
		t.Fatal(err)
	}
	if len(other.Object) != 1 {
		t.Errorf("an object that is no HelmRelease was changed: %v", other.Object)
	}
	got, _, err := unstructured.NestedSlice(hr.Object, "spec", "postRenderers")
	if err != nil || len(got) != 2 {
		t.Fatalf("postRenderers = %v (%v), want the standing one and ours", got, err)
	}
	patches, _, _ := unstructured.NestedSlice(got[1].(map[string]interface{}), "kustomize", "patches")
	if len(patches) != 1 {
		t.Fatalf("patches = %v, want one", patches)
	}
	p := patches[0].(map[string]interface{})
	if k, _, _ := unstructured.NestedString(p, "target", "kind"); k != "HTTPRoute" {
		t.Errorf("target kind = %q, want HTTPRoute", k)
	}
	route := map[string]interface{}{}
	if err := yaml.Unmarshal([]byte(p["patch"].(string)), &route); err != nil {
		t.Fatalf("the patch is no YAML: %v", err)
	}
	v, _, _ := unstructured.NestedString(route, "metadata", "annotations", "external-dns.alpha.kubernetes.io/controller")
	if v == "" || v == "dns-controller" {
		t.Errorf("controller annotation = %q: external-dns would still write the route's names", v)
	}
}

func TestSetRouteDNSWriter_RefusesAReleaseWithoutSpec(t *testing.T) {
	t.Parallel()
	hr := &unstructured.Unstructured{Object: map[string]interface{}{}}
	hr.SetKind("HelmRelease")
	if err := SetRouteDNSWriter([]*unstructured.Unstructured{hr}); err == nil {
		t.Error("a release without a spec was accepted")
	}
}
