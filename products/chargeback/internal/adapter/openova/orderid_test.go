package openova

import (
	"context"
	"errors"
	"testing"

	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	k8stesting "k8s.io/client-go/testing"
)

// OrderID reads the order an Organization came from, live: by object name
// first, then by spec.slug when the name differs; "" when no Organization
// carries the slug or it was not created by an order; a read failure is an
// error, never an empty order.
func TestOrgSyncOrderID(t *testing.T) {
	withOrder := func(id string) func(map[string]any) {
		return func(spec map[string]any) { spec["commerce"] = map[string]any{"orderID": id, "packageSKU": "plan.s"} }
	}
	renamed := orgUnstructured("beta", withOrder("ord-beta"))
	renamed.SetName("org-7f3a")
	shadow := orgUnstructured("other", withOrder("ord-other"))
	shadow.SetName("gamma")
	// Changed by a later order, which another owner may have placed.
	changed := orgUnstructured("grown", withOrder("ord-later"))
	changed.SetAnnotations(map[string]string{orderedAtAnnotation: "2026-12-16T00:00:00Z", acceptedOrderAnnotation: "order ord-first"})
	unordered := orgUnstructured("gifted", withOrder("ord-later"))
	unordered.SetAnnotations(map[string]string{orderedAtAnnotation: "2026-12-16T00:00:00Z", acceptedOrderAnnotation: "tenant t-1"})
	dyn := func() *dynamicfake.FakeDynamicClient {
		return dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
			map[schema.GroupVersionResource]string{OrganizationGVR: "OrganizationList"},
			orgUnstructured("acme", withOrder(" ord-acme ")), renamed, shadow, changed, unordered, orgUnstructured("bespoke", nil))
	}
	cases := []struct {
		name, slug, verb, want, wantErr string
	}{
		{"by object name", "acme", "", "ord-acme", ""},
		{"by spec.slug when the name differs", "beta", "", "ord-beta", ""},
		{"a name whose spec.slug is another Organization's", "gamma", "", "", ""},
		{"not created by an order", "bespoke", "", "", ""},
		{"changed by a later order: the first one pays on", "grown", "", "ord-first", ""},
		{"created without an order, changed by one", "gifted", "", "", ""},
		{"no Organization carries the slug", "nobody", "", "", ""},
		{"no slug", "  ", "", "", ""},
		{"the get fails: refuse", "acme", "get", "", "get organization acme: apiserver unavailable"},
		{"the list fails: refuse", "beta", "list", "", "list organizations: apiserver unavailable"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := dyn()
			if tc.verb != "" {
				c.PrependReactor(tc.verb, "organizations", func(k8stesting.Action) (bool, runtime.Object, error) {
					return true, nil, errors.New("apiserver unavailable")
				})
			}
			got, err := (&OrgSync{Dyn: c}).OrderID(context.Background(), tc.slug)
			if tc.wantErr != "" {
				if err == nil || err.Error() != tc.wantErr || got != "" {
					t.Fatalf("OrderID(%q) = %q, %v; want the error %q", tc.slug, got, err, tc.wantErr)
				}
				return
			}
			if err != nil || got != tc.want {
				t.Fatalf("OrderID(%q) = %q, %v; want %q", tc.slug, got, err, tc.want)
			}
		})
	}
}
