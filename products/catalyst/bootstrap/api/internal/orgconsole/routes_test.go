package orgconsole

import (
	"errors"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/store"
)

type fakeRoutes struct {
	regions  map[string][]*unstructured.Unstructured
	unsynced string
	err      error
}

func (f fakeRoutes) Synced() map[string]map[string]bool {
	out := map[string]map[string]bool{}
	for id := range f.regions {
		out[id] = map[string]bool{"httproute": id != f.unsynced}
	}
	return out
}

func (f fakeRoutes) List(id, kind string, _ labels.Selector) ([]*unstructured.Unstructured, time.Duration, error) {
	if kind != "httproute" {
		return nil, 0, errors.New("unexpected kind " + kind)
	}
	return f.regions[id], 0, f.err
}

func route(namespace, pathType, path string, hostnames ...any) *unstructured.Unstructured {
	spec := map[string]any{"rules": []any{map[string]any{"matches": []any{
		map[string]any{"path": map[string]any{"type": pathType, "value": path}},
	}}}}
	if len(hostnames) > 0 {
		spec["hostnames"] = hostnames
	}
	return &unstructured.Unstructured{Object: map[string]any{
		"metadata": map[string]any{"namespace": namespace, "name": "r"}, "spec": spec,
	}}
}

// An Organization may write routes for its own console host. The bridge sends a
// browser there only while the platform's own route answers the step in every
// region and no route of the Organization can.
func TestSignInStep(t *testing.T) {
	const console, orgNS = "console.acme.pool.test", "acme"
	x := New()
	x.Replace([]store.TenantRegistration{
		{Host: console, TenantID: "tnt-acme", TenantKind: store.TenantKindOrg, OrganizationNamespace: orgNS, ServesSignInStep: true},
		{Host: "console.old.pool.test", TenantID: "tnt-old", TenantKind: store.TenantKindOrg, OrganizationNamespace: "old"},
	})
	type list = []*unstructured.Unstructured
	own := route("catalyst-system", "Exact", "/oidc/auth", console)
	app := route(orgNS, "PathPrefix", "/", "shop.acme.pool.test")
	with := func(extra ...*unstructured.Unstructured) fakeRoutes {
		return fakeRoutes{regions: map[string]list{"a": {own, app}, "b": append(list{own}, extra...)}}
	}
	for name, tc := range map[string]struct {
		routes  Routes
		regions int
		want    bool
	}{
		"the platform's route alone":                {with(app), 2, true},
		"one region":                                {fakeRoutes{regions: map[string]list{"a": {own}}}, 0, true},
		"the Organization claims the same path":     {with(route(orgNS, "Exact", "/oidc/auth", console)), 2, false},
		"the Organization claims the sign-in page":  {with(route(orgNS, "PathPrefix", "/login", console)), 2, false},
		"the Organization claims by a wildcard":     {with(route(orgNS, "Exact", "/oidc/auth", "*.acme.pool.test")), 2, false},
		"the Organization names no host":            {with(route(orgNS, "Exact", "/oidc/auth")), 2, false},
		"another Organization names the host":       {with(route("other", "Exact", "/oidc/auth", console)), 2, true},
		"a region's route is without the step":      {fakeRoutes{regions: map[string]list{"a": {own}, "b": {route("catalyst-system", "PathPrefix", "/", console)}}}, 2, false},
		"a region is without a route":               {fakeRoutes{regions: map[string]list{"a": {own}, "b": nil}}, 2, false},
		"a region is not in the cache":              {fakeRoutes{regions: map[string]list{"a": {own}}}, 2, false},
		"a region's routes are not read yet":        {fakeRoutes{regions: with().regions, unsynced: "b"}, 2, false},
		"a region's routes cannot be read":          {fakeRoutes{regions: with().regions, err: errors.New("gone")}, 2, false},
		"no region is known":                        {fakeRoutes{}, 0, false},
		"the routes are not read at all, no reader": {nil, 0, false},
	} {
		if got := x.SignInStep(tc.routes, tc.regions)(console); got != tc.want {
			t.Errorf("%s: %v, want %v", name, got, tc.want)
		}
	}
	old := fakeRoutes{regions: map[string]list{"a": {route("catalyst-system", "Exact", "/oidc/auth", "console.old.pool.test")}}}
	if x.SignInStep(old, 1)("console.old.pool.test") {
		t.Error("a console whose Organization does not report the step is asked")
	}
}
