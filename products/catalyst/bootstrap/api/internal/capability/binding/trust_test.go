package binding

import (
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/capability"
)

// TestProjectIsATrustBoundary — a Context reaches Organization acme's section only when its consumer namespace is
// acme's, its path lies under that namespace's own prefix and the chart renders it; each one refused is left out
// with its reason and never stops the others.
func TestProjectIsATrustBoundary(t *testing.T) {
	impl := selfHosted.Blueprint
	cases := []struct {
		app  *unstructured.Unstructured
		want string
	}{
		{withContext("intruder", "objects", impl, func(c map[string]interface{}) {
			c["consumer"] = map[string]interface{}{"namespace": "bravo"}
			c["binding"] = map[string]interface{}{"path": "mounted/data/bravo/shared/binding-objects/e1"}
		}), `consumer.namespace "bravo" is not the namespace of Organization acme`},
		{withContext("stray", "objects", impl, func(c map[string]interface{}) {
			c["binding"] = map[string]interface{}{"path": "mounted/data/bravo/shared/binding-objects/e1"}
		}), `binding.path "mounted/data/bravo/shared/binding-objects/e1" is not mounted/data/acme/shared/binding-objects/e<N>`},
		{withContext("keeper", "files", impl, func(c map[string]interface{}) { c["retentionDays"] = float64(256) }),
			"retentionDays 256 is more than 255"},
		// Applications are read by name, so twin comes after site, whose Context it repeats.
		{withContext("twin", "objects", impl, func(c map[string]interface{}) { c["name"] = "site" }),
			"the Context acme/site/objects is listed twice"},
		{withContext("blank", "objects", impl, func(c map[string]interface{}) { c["name"] = "" }),
			`name "" is not an Application name`},
	}
	site := sharedApp("site", "objects", impl, "e1")
	apps := []*unstructured.Unstructured{site}
	for _, c := range cases {
		apps = append(apps, c.app)
	}
	ok, refused := Trusted("acme", SharedBindings(apps))
	if len(ok) != 1 || ok[0].Application != "site" || len(refused) != len(cases) {
		t.Fatalf("trusted %+v, refused %+v; want site alone trusted and every other refused", ok, refused)
	}
	why := map[string]string{}
	for _, r := range refused {
		why[r.Application] = r.Reason
	}
	for _, c := range cases {
		if !strings.Contains(why[c.app.GetName()], c.want) {
			t.Fatalf("%s is refused with %q; want %q", c.app.GetName(), why[c.app.GetName()], c.want)
		}
	}
	w := newSharedTest(t)
	if _, err := project(t, w, []capability.Placement{selfHosted}, apps...); err != nil {
		t.Fatalf("a refused Context stopped the projection of the others: %v", err)
	}
	for _, r := range sharedRegions {
		acme, _ := sections(t, w, r, selfHosted.Module)["acme"].(map[string]interface{})
		list, _ := acme["acme"].([]interface{})
		entry, _ := firstMap(list)
		if len(acme) != 1 || len(list) != 1 || entry["name"] != "site" {
			t.Fatalf("region %s: acme's section is %v; want site's Context alone under acme", r, acme)
		}
	}
}

func firstMap(list []interface{}) (map[string]interface{}, bool) {
	if len(list) == 0 {
		return nil, false
	}
	m, ok := list[0].(map[string]interface{})
	return m, ok
}
