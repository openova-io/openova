// Package consolegateway names the Gateway an Organization's application
// routes parent to (bp-agenity, bp-openova-mcp, the Organization's initial
// Applications): the console's own Gateway, on which the
// organization-controller writes the Organization's listener pair
// (*.<slug>.<pool>, admitting the Organization's namespace).
//
// With console isolation (#4054) that is kube-system/cilium-gateway-console. A
// Sovereign without it serves the console, and so the pair, on the shared
// cilium-gateway, whose platform listeners admit no Organization: a route on
// cilium-gateway-console there is Accepted by a Gateway that takes no
// request. The chart gives catalyst-api and the organization-controller the
// same two variables from ingress.gateway.parentRef, so a route and the
// listener it needs name one Gateway.
//
// bp-openova-mcp cannot bake this into its chart defaults: ONE chart serves
// both the bootstrap-kit slot 13d (kube-system/cilium-gateway) and a per-Org
// install, so the per-Org Gateway comes from the install-time stamp.
package consolegateway

import (
	"os"
	"strings"
)

// The defaults, the same as the organization-controller's
// (core/controllers/organization/cmd/main.go): the isolated console Gateway.
const (
	DefaultName      = "cilium-gateway-console"
	DefaultNamespace = "kube-system"
)

// Get answers the Gateway from CATALYST_CONSOLE_GATEWAY_NAME and
// CATALYST_CONSOLE_GATEWAY_NAMESPACE; an unset or blank variable gives the
// default.
func Get() (name, namespace string) {
	return env("CATALYST_CONSOLE_GATEWAY_NAME", DefaultName), env("CATALYST_CONSOLE_GATEWAY_NAMESPACE", DefaultNamespace)
}

// ParentRef is Get as a chart's parentRef value.
func ParentRef() map[string]interface{} {
	name, namespace := Get()
	return map[string]interface{}{"name": name, "namespace": namespace}
}

func env(key, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return fallback
}
