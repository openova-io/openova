package orgconsole

import (
	"cmp"
	"errors"
	"maps"
	"slices"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/store"
)

// fakeRoutes holds the HTTPRoutes of each cluster id. Each id is a cluster of
// its own, unless uid names another one for it, and its Gateway has the
// listeners of an Organization, unless gateways holds others for it.
type fakeRoutes struct {
	regions          map[string][]*unstructured.Unstructured
	uid              map[string]string
	gateways         map[string]*unstructured.Unstructured
	unsynced, failed string // a kind of the cluster b
}

func (f fakeRoutes) Clusters() []string { return slices.Sorted(maps.Keys(f.regions)) }

func (f fakeRoutes) Synced() map[string]map[string]bool {
	out := map[string]map[string]bool{}
	for id := range f.regions {
		out[id] = map[string]bool{"httproute": true, "gateway": true, "namespace": true}
	}
	if f.unsynced != "" {
		out["b"][f.unsynced] = false
	}
	return out
}

func (f fakeRoutes) List(id, kind string, sel labels.Selector) ([]*unstructured.Unstructured, time.Duration, error) {
	if id == "b" && kind == f.failed {
		return nil, 0, errors.New("gone")
	}
	switch kind {
	case "httproute":
		return f.regions[id], 0, nil
	case "gateway":
		console := f.gateways[id]
		if console == nil {
			console = gateway(listener("*.acme.pool.test", "HTTPS", "HTTPRoute"), listener("*.acme.pool.test", "HTTP", "HTTPRoute"))
		}
		// The shared Gateway stands beside it and names no kind.
		return []*unstructured.Unstructured{gateway(listener("*.pool.test", "HTTPS")), console}, 0, nil
	case "namespace":
		if !sel.Matches(labels.Set{"kubernetes.io/metadata.name": "kube-system"}) || sel.Matches(labels.Set{"kubernetes.io/metadata.name": "acme"}) {
			return nil, 0, errors.New("another namespace than kube-system is read")
		}
		ns := &unstructured.Unstructured{Object: map[string]any{}}
		ns.SetUID(types.UID(cmp.Or(f.uid[id], "uid-"+id)))
		return []*unstructured.Unstructured{ns}, 0, nil
	}
	return nil, 0, errors.New("unexpected kind " + kind)
}

func gateway(listeners ...any) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{"spec": map[string]any{"listeners": listeners}}}
}

func listener(hostname, protocol string, kinds ...string) any {
	l := map[string]any{"hostname": hostname, "protocol": protocol}
	if len(kinds) > 0 {
		var ks []any
		for _, k := range kinds {
			ks = append(ks, map[string]any{"group": "gateway.networking.k8s.io", "kind": k})
		}
		l["allowedRoutes"] = map[string]any{"kinds": ks}
	}
	return l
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
	twice := map[string]string{"a": "uid-own", "b": "uid-own"}
	withGateway := func(listeners ...any) fakeRoutes {
		return fakeRoutes{regions: with().regions, gateways: map[string]*unstructured.Unstructured{"b": gateway(listeners...)}}
	}
	ownListener := listener("*.acme.pool.test", "HTTPS", "HTTPRoute")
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
		"a region's routes are not read yet":        {fakeRoutes{regions: with().regions, unsynced: "httproute"}, 2, false},
		"a region's Gateways are not read yet":      {fakeRoutes{regions: with().regions, unsynced: "gateway"}, 2, false},
		"a region's namespaces are not read yet":    {fakeRoutes{regions: with().regions, unsynced: "namespace"}, 2, false},
		"a region's routes cannot be read":          {fakeRoutes{regions: with().regions, failed: "httproute"}, 2, false},
		"a region's Gateways cannot be read":        {fakeRoutes{regions: with().regions, failed: "gateway"}, 2, false},
		"one region under two ids, the peer is out": {fakeRoutes{regions: with().regions, uid: twice}, 2, false},
		"one region under two ids, and the peer":    {fakeRoutes{regions: map[string]list{"a": {own}, "b": {own}, "c": {own}}, uid: twice}, 2, true},
		"one region alone under two ids":            {fakeRoutes{regions: with().regions, uid: twice}, 1, true},
		"the listener names no kind":                {withGateway(listener("*.acme.pool.test", "HTTPS")), 2, false},
		"the listener admits another kind":          {withGateway(listener("*.acme.pool.test", "HTTPS", "HTTPRoute", "GRPCRoute")), 2, false},
		"the listener admits only another kind":     {withGateway(listener("*.acme.pool.test", "HTTPS", "GRPCRoute")), 2, false},
		"a second listener names the host itself":   {withGateway(ownListener, listener(console, "TLS", "TLSRoute")), 2, false},
		"a region is without the listener":          {withGateway(listener("*.pool.test", "HTTPS", "HTTPRoute")), 2, false},
		"the plain listener names no kind":          {withGateway(ownListener, listener("*.acme.pool.test", "HTTP")), 2, false},
		"the Sovereign's listener names no kind":    {withGateway(listener("console.pool.test", "HTTPS"), ownListener), 2, false},
		"the Sovereign's listener admits another":   {withGateway(ownListener, listener("console.pool.test", "HTTPS", "HTTPRoute", "GRPCRoute")), 2, false},
		"an HTTPS listener names TLSRoute":          {withGateway(ownListener, listener("api.acme.pool.test", "HTTPS", "TLSRoute")), 2, false},
		"another host is passed through":            {withGateway(ownListener, listener("api.acme.pool.test", "TLS", "TLSRoute")), 2, true},
		"no region is known":                        {fakeRoutes{}, 0, false},
		"the routes are not read at all, no reader": {nil, 0, false},
	} {
		if got := x.SignInStep(tc.routes, tc.regions)(console); got != tc.want {
			t.Errorf("%s: %v, want %v", name, got, tc.want)
		}
	}
	old := fakeRoutes{regions: map[string]list{"a": {route("catalyst-system", "Exact", "/oidc/auth", "console.old.pool.test")}},
		gateways: map[string]*unstructured.Unstructured{"a": gateway(listener("*.old.pool.test", "HTTPS", "HTTPRoute"))}}
	if x.SignInStep(old, 1)("console.old.pool.test") {
		t.Error("a console whose Organization does not report the step is asked")
	}
}
