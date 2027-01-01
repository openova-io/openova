package treemaptest

import (
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// Every object handed to Cache can be read as soon as Cache returns, with the
// labels and the node the treemaps group by.
func TestCacheHoldsEveryObjectWhenItReturns(t *testing.T) {
	f := Cache(t, "alpha",
		Pod(PodSpec{Namespace: "a", Name: "p1", Application: "shop", Family: "web"}),
		PodOnNode("a", "p2", "shop", "n1"),
		NamespaceOrg("a", "acme"), NamespaceOrg("b", ""),
	)
	read := func(kind string) map[string]*unstructured.Unstructured {
		items, _, err := f.List("alpha", kind, nil)
		if err != nil {
			t.Fatal(err)
		}
		out := map[string]*unstructured.Unstructured{}
		for _, it := range items {
			out[it.GetName()] = it
		}
		return out
	}
	pods, namespaces := read("pod"), read("namespace")
	if len(pods) != 2 || len(namespaces) != 2 {
		t.Fatalf("%d Pods and %d Namespaces, want 2 and 2", len(pods), len(namespaces))
	}
	const family, organization = "catalyst.openova.io/family", "openova.io/organization"
	if got := pods["p1"].GetLabels()[family]; got != "web" {
		t.Errorf("p1: family %q", got)
	}
	if got, ok := pods["p2"].GetLabels()[family]; ok {
		t.Errorf("p2 has the family label %q: the join over its Namespace is not exercised", got)
	}
	if got, _, _ := unstructured.NestedString(pods["p2"].Object, "spec", "nodeName"); got != "n1" {
		t.Errorf("p2: node %q", got)
	}
	if got := namespaces["a"].GetLabels()[organization]; got != "acme" {
		t.Errorf("a: Organization %q", got)
	}
	if got, ok := namespaces["b"].GetLabels()[organization]; ok {
		t.Errorf("b has the Organization label %q", got)
	}
}
