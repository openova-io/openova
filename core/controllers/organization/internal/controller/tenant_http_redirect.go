// tenant_http_redirect.go — port 80 of an Organization's host names.
//
// The Organization's plain listener (console-http-<slug>) exists for one
// purpose: to send a browser that asks for http:// to https://. An HTTPRoute
// whose parentRef names no sectionName attaches to EVERY listener of the
// Gateway that admits it (Gateway API, ParentReference.sectionName), so while
// the plain listener admitted the Organization's namespace, every Application's
// route was served unencrypted too, its sign-in included.
//
// The listener therefore admits only the Gateway's own namespace
// (orglistener.RedirectOnlyRoutes), where no Organization can write, and this
// file writes the one route that lives there: a 301 to https for every host of
// *.<slug>.<parent>. An Application's chart needs no sectionName to be safe.
package controller

import (
	"context"

	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// httpRedirectRouteName is the redirect route of the names' plain listener.
// It is derived from the listener's name, so the route lives as long as the
// listener and follows it when the Organization's parent zone changes.
func httpRedirectRouteName(names orgConsoleTLSNames) string {
	return names.HTTPName + "-redirect"
}

// desiredHTTPRedirectRoute is the redirect of every host of the Organization.
// It names the plain listener, never the HTTPS one, where it would loop. It has
// no backendRefs, and no port: with scheme https and no port the Location
// carries the default port, not the port the listener is bound to.
func (r *Reconciler) desiredHTTPRedirectRoute(names orgConsoleTLSNames) *unstructured.Unstructured {
	route := &unstructured.Unstructured{}
	route.SetGroupVersionKind(httpRouteGVK)
	route.SetNamespace(r.consoleGatewayNamespace())
	route.SetName(httpRedirectRouteName(names))
	route.SetLabels(map[string]string{
		"openova.io/organization":           names.Slug,
		"openova.io/managed-by":             "organization-controller",
		"app.kubernetes.io/managed-by":      "catalyst",
		"catalyst.openova.io/component":     "cilium-gateway-console",
		"catalyst.openova.io/parent-zone":   names.ParentDomain,
		"catalyst.openova.io/org-subdomain": names.Slug,
	})
	route.Object["spec"] = map[string]any{
		"parentRefs": []any{map[string]any{
			"name":        r.consoleGatewayName(),
			"namespace":   r.consoleGatewayNamespace(),
			"sectionName": names.HTTPName,
		}},
		"hostnames": []any{names.WildcardHost},
		"rules": []any{map[string]any{
			"filters": []any{map[string]any{
				"type": "RequestRedirect",
				"requestRedirect": map[string]any{
					"scheme":     "https",
					"statusCode": int64(301),
				},
			}},
		}},
	}
	return route
}

// ensureHTTPRedirectRoute writes the redirect route in the cluster of one
// region. A live route that carries every field of ours is left alone, so a
// second pass reports no change.
func (r *Reconciler) ensureHTTPRedirectRoute(ctx context.Context, c client.Client, names orgConsoleTLSNames) (bool, error) {
	desired := r.desiredHTTPRedirectRoute(names)
	live := &unstructured.Unstructured{}
	live.SetGroupVersionKind(httpRouteGVK)
	err := c.Get(ctx, client.ObjectKeyFromObject(desired), live)
	if err == nil && listenerSatisfies(live.Object["spec"], desired.Object["spec"]) {
		return false, nil
	}
	if err != nil && !errors.IsNotFound(err) {
		return false, err
	}
	return writeTenantRoute(ctx, c, desired)
}
