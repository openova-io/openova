package orgconsole

import (
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
)

// signInPath is the browser step of the sign-in bridge.
const signInPath = "/oidc/auth"

// Routes is the part of k8scache.Factory that holds the HTTPRoutes of every
// region.
type Routes interface {
	Synced() map[string]map[string]bool
	List(clusterID, kindName string, sel labels.Selector) ([]*unstructured.Unstructured, time.Duration, error)
}

// SignInStep says whether the sign-in bridge may send a browser to a host:
// ServesSignInStep holds, and the routes of every region, as the cache holds
// them now, leave that step to the platform.
//
// The console's listener also admits the routes of the Organization's own
// namespace, and an application of the Organization may name any host and path.
// Such a route could answer in the platform's place, and nothing in a
// redirect's answer tells the bridge who gave it. So a console whose host is
// covered by a route of the Organization is not asked at all, whatever the
// path, and neither is one where a region's own route does not send exactly
// that step.
//
// regions is the number of regions of the installation. Fewer in the cache, or
// one whose routes are not read yet, means that it is not known: false.
func (x *Index) SignInStep(routes Routes, regions int) func(host string) bool {
	return func(host string) bool {
		if routes == nil || !x.ServesSignInStep(host) {
			return false
		}
		t, ok := x.Get(host)
		if !ok || t.OrganizationNamespace == "" {
			return false
		}
		synced := routes.Synced()
		if len(synced) == 0 || len(synced) < regions {
			return false
		}
		for cluster, kinds := range synced {
			if !kinds["httproute"] {
				return false
			}
			items, _, err := routes.List(cluster, "httproute", nil)
			if err != nil || !leftToThePlatform(items, t.OrganizationNamespace, host) {
				return false
			}
		}
		return true
	}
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
