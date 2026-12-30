package orgconsole

import (
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
)

// signInPath is the browser step of the sign-in bridge.
const signInPath = "/oidc/auth"

// Routes is the part of k8scache.Scoped that holds the HTTPRoutes and the
// Gateways of every region of this installation.
type Routes interface {
	Clusters() []string
	Synced() map[string]map[string]bool
	List(clusterID, kindName string, sel labels.Selector) ([]*unstructured.Unstructured, time.Duration, error)
}

// SignInStep says whether the sign-in bridge may send a browser to a host:
// ServesSignInStep holds, and the routes and the listener of the host in every
// region leave that step to the platform. It is read from the last state the
// cache has seen: a kind counts as synced from its first list on, so of a
// region that is not reached any more it is the state before that.
//
// The console's listener also admits the routes of the Organization's own
// namespace, and an application of the Organization may name any host and path.
// Such a route could answer in the platform's place, and nothing in a
// redirect's answer tells the bridge who gave it. So a console whose host is
// covered by a route of the Organization is not asked at all, whatever the
// path, and neither is one where a region's own route does not send exactly
// that step. HTTPRoutes are the kind this reads, so the Gateway of the host has
// to let no other kind reach its listener (admitsHTTPRoutesOnly).
//
// regions is the number of regions of the installation. A cluster the cache
// holds under two ids is one region. Fewer regions than that, or one that is
// not read yet, means that it is not known: false.
func (x *Index) SignInStep(routes Routes, regions int) func(host string) bool {
	return func(host string) bool {
		if routes == nil || !x.ServesSignInStep(host) {
			return false
		}
		t, ok := x.Get(host)
		if !ok || t.OrganizationNamespace == "" {
			return false
		}
		synced, seen := routes.Synced(), map[types.UID]bool{}
		for _, cluster := range routes.Clusters() {
			read := func(kind string, sel labels.Selector) []*unstructured.Unstructured {
				if !synced[cluster][kind] {
					return nil
				}
				items, _, err := routes.List(cluster, kind, sel)
				if err != nil {
					return nil
				}
				return items
			}
			// The namespace kube-system lives as long as its cluster.
			system := read("namespace", labels.SelectorFromSet(labels.Set{"kubernetes.io/metadata.name": "kube-system"}))
			if len(system) != 1 || system[0].GetUID() == "" ||
				!admitsHTTPRoutesOnly(read("gateway", nil), host) ||
				!leftToThePlatform(read("httproute", nil), t.OrganizationNamespace, host) {
				return false
			}
			seen[system[0].GetUID()] = true
		}
		return len(seen) > 0 && len(seen) >= regions
	}
}

// admitsHTTPRoutesOnly reports whether a listener for host, or for the wildcard
// one label above it, stands among the Gateways of one region, and no route but
// an HTTPRoute reaches it. The whole Gateway decides that, not the listener
// alone: Cilium 1.20 judges the kind of a route without a sectionName over all
// listeners together (CheckGatewayRouteKindAllowed). So every listener of that
// Gateway has to name HTTPRoute as its one kind; a TLS listener of another host
// may name TLSRoute, which only TLS listeners serve.
func admitsHTTPRoutesOnly(gateways []*unstructured.Unstructured, host string) bool {
	_, zone, _ := strings.Cut(host, ".")
	found := false
	for _, gateway := range gateways {
		serves, only := false, true
		listeners, _, _ := unstructured.NestedSlice(gateway.Object, "spec", "listeners")
		for _, li := range listeners {
			listener, _ := li.(map[string]any)
			name, _, _ := unstructured.NestedString(listener, "hostname")
			protocol, _, _ := unstructured.NestedString(listener, "protocol")
			name = Normalize(name)
			own := protocol != "HTTP" && (name == host || name == "*."+zone)
			serves = serves || own
			kinds, _, _ := unstructured.NestedSlice(listener, "allowedRoutes", "kinds")
			var kind map[string]any
			if len(kinds) == 1 {
				kind, _ = kinds[0].(map[string]any)
			}
			only = only && (kind["kind"] == "HTTPRoute" || (kind["kind"] == "TLSRoute" && protocol == "TLS" && !own))
		}
		if serves && !only {
			return false
		}
		found = found || serves
	}
	return found
}

// leftToThePlatform reports whether, among the routes of one region, none in
// the Organization's namespace covers host and one elsewhere sends exactly the
// step on it. A route of a third namespace is never admitted by the listener.
func leftToThePlatform(routes []*unstructured.Unstructured, namespace, host string) bool {
	served := false
	for _, route := range routes {
		names, _, _ := unstructured.NestedStringSlice(route.Object, "spec", "hostnames")
		if route.GetNamespace() == namespace {
			if covers(names, host) {
				return false
			}
			continue
		}
		served = served || (len(names) > 0 && covers(names, host) && sendsSignInStep(route))
	}
	return served
}

// covers reports whether a route with these hostnames can answer for host: by
// name, by a wildcard, or by naming none.
func covers(names []string, host string) bool {
	for _, name := range names {
		name = Normalize(name)
		if name == host || (strings.HasPrefix(name, "*.") && strings.HasSuffix(host, name[1:])) {
			return true
		}
	}
	return len(names) == 0
}

// sendsSignInStep reports whether a rule of route matches exactly the step.
func sendsSignInStep(route *unstructured.Unstructured) bool {
	rules, _, _ := unstructured.NestedSlice(route.Object, "spec", "rules")
	for _, ri := range rules {
		rule, _ := ri.(map[string]any)
		matches, _, _ := unstructured.NestedSlice(rule, "matches")
		for _, mi := range matches {
			match, _ := mi.(map[string]any)
			kind, _, _ := unstructured.NestedString(match, "path", "type")
			value, _, _ := unstructured.NestedString(match, "path", "value")
			if kind == "Exact" && value == signInPath {
				return true
			}
		}
	}
	return false
}
