package launchapp

import (
	"context"
	"errors"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	dynamicfake "k8s.io/client-go/dynamic/fake"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/helmwatch"
)

var appsGVR = schema.GroupVersionResource{Group: "apps.openova.io", Version: "v1", Resource: "applications"}

func app(uid, name, ns, blueprint string) *unstructured.Unstructured {
	o := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "apps.openova.io/v1", "kind": "Application",
		"metadata": map[string]any{"name": name, "namespace": ns},
		"spec":     map[string]any{"blueprintRef": map[string]any{"name": "bp-" + blueprint}},
	}}
	o.SetUID(types.UID(uid))
	return o
}

func client(objs ...runtime.Object) *dynamicfake.FakeDynamicClient {
	return dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{
		appsGVR: "ApplicationList", helmwatch.HelmReleaseGVR: "HelmReleaseList",
	}, objs...)
}

// TestInOrganization: two Organizations hold an application of the same name
// and Blueprint; the lookup never leaves the namespace it is given, and without
// an Organization or a namespace it finds nothing instead of everything.
func TestInOrganization(t *testing.T) {
	c := client(app("uid-b", "desk", "org-b", "agenity"), app("uid-a", "desk", "org-a", "agenity"), app("uid-b2", "shop", "org-b", "shop"))
	for _, x := range []struct{ name, org, ns, id, want string }{
		{"by name, a", "a", "org-a", "desk", "a"},
		{"by name, b", "b", "org-b", "desk", "b"},
		{"by uid", "a", "org-a", "uid-a", "a"},
		{"by Blueprint", "a", "org-a", "agenity", "a"},
		{"by prefixed Blueprint", "a", "org-a", "bp-agenity", "a"},
		{"uid of b", "a", "org-a", "uid-b", ""},
		{"name only b has", "a", "org-a", "shop", ""},
		{"no Organization", "", "org-a", "desk", ""},
		{"no namespace", "a", "", "desk", ""},
		{"no id", "a", "org-a", " ", ""},
	} {
		got, err := InOrganization(context.Background(), c, appsGVR, x.org, x.ns, x.id)
		if x.want == "" {
			if !errors.Is(err, ErrNotFound) || got != (Target{}) {
				t.Errorf("%s: got %+v, %v, want nothing", x.name, got, err)
			}
			continue
		}
		if want := (Target{Blueprint: "agenity", Org: x.want, Name: "desk"}); err != nil || got != want {
			t.Errorf("%s: got %+v, %v, want %+v", x.name, got, err, want)
		}
	}
}

func TestHostBelongsTo(t *testing.T) {
	for _, x := range []struct {
		host, domain string
		want         bool
	}{
		{"agenity.a.homes.example", "a.homes.example", true},
		{"A.homes.example", "a.homes.example", true},
		{"agenity.b.homes.example", "a.homes.example", false},
		{"agenity.ba.homes.example", "a.homes.example", false},
		{"monitoring.otech.example", "a.homes.example", false},
		{"monitoring.otech.example", "", false},
	} {
		if got := HostBelongsTo(x.host, x.domain); got != x.want {
			t.Errorf("%s under %q: %v", x.host, x.domain, got)
		}
	}
}
