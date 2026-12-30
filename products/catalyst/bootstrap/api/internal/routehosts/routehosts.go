// Package routehosts holds which public host an Application's own route may
// name, and the one the platform gives to the route of bp-openova-mcp.
package routehosts

import (
	"fmt"
	"sort"
	"strings"
)

// consoleHostLabel is the first label of every console host. The policy
// route-host-ownership (platform/kyverno-policies) admits a route under it from
// the platform's own namespaces alone (SEC-648).
const consoleHostLabel = "console"

// RefusalCode is the error code of every door that refuses a host.
const RefusalCode = "host-not-admitted"

// routeHostKeys are the parameters under which a Blueprint takes the public host
// of its own route: gateway.host, route.host, httpRoute.hostnames,
// ingress.webmail.host. A key that names a host the chart only calls or
// announces (tenantHost, issuerHost, smtpHost) is not one of them.
var routeHostKeys = map[string]bool{
	"host": true, "hosts": true, "hostname": true, "hostnames": true,
	"publicHost": true, "webmailHost": true, "adminHost": true,
}

// Refusal returns the plain line that refuses the parameters of an
// Application, or "" when they are fine. It refuses the console host, and a
// wildcard that is not strictly below the zone of the Organization, which is
// orgConsoleHost without its first label; with no zone known every wildcard is
// refused. The admission policy holds the whole rule against the live Gateways;
// this check answers before anything is written, at the field the person typed.
func Refusal(params map[string]interface{}, orgConsoleHost string) string {
	zone, found := strings.CutPrefix(normalHost(orgConsoleHost), consoleHostLabel+".")
	if !found {
		zone = ""
	}
	return refusalAt("", params, false, zone)
}

func refusalAt(path string, v interface{}, isHost bool, zone string) string {
	switch t := v.(type) {
	case map[string]interface{}:
		keys := make([]string, 0, len(t))
		for k := range t {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			at := k
			if path != "" {
				at = path + "." + k
			}
			if msg := refusalAt(at, t[k], routeHostKeys[k], zone); msg != "" {
				return msg
			}
		}
	case []interface{}:
		for i, x := range t {
			if msg := refusalAt(fmt.Sprintf("%s[%d]", path, i), x, isHost, zone); msg != "" {
				return msg
			}
		}
	case []string:
		for i, x := range t {
			if msg := refusalAt(fmt.Sprintf("%s[%d]", path, i), x, isHost, zone); msg != "" {
				return msg
			}
		}
	case string:
		if isHost {
			return hostRefusal(path, normalHost(t), zone)
		}
	}
	return ""
}

func hostRefusal(path, host, zone string) string {
	bare, wildcard := strings.CutPrefix(host, "*.")
	if first, _, _ := strings.Cut(bare, "."); first == consoleHostLabel {
		return fmt.Sprintf("the parameter %s names %q: a host that begins with %q belongs to the console and only the platform serves pages there. Choose another first name, for example the name of the Application.", path, host, consoleHostLabel+".")
	}
	if (wildcard || host == "*") && (zone == "" || !strings.HasSuffix(bare, "."+zone)) {
		return fmt.Sprintf("the parameter %s names %q: a wildcard covers hosts that are not this Application's alone. Name the exact host.", path, host)
	}
	return ""
}

func normalHost(h string) string {
	return strings.TrimSuffix(strings.ToLower(strings.TrimSpace(h)), ".")
}

// mcpParentRef is the console-facing Cilium Gateway a
// per-Org bp-openova-mcp install must parent its HTTPRoute to (#4054 console
// isolation) — the SAME gateway bp-agenity's own chart hardcodes as ITS
// default (products/agenity/chart/values.yaml). bp-openova-mcp cannot bake
// this into its own chart defaults because ONE chart serves both the
// bootstrap-kit sovereign-mode slot 13d (kube-system/cilium-gateway is
// correct there) and a per-Org install — so the org-mode gateway override
// must come from this install-time stamp, not the chart.
const mcpParentRef = "cilium-gateway-console"

// StampMCP sets `parameters.httpRoute.hostnames[0]` to the
// Org's public MCP host (mcp.<slug>.<pool>, the exact inverse derivation of
// stampAgenityGateHost's agenity.<slug>.<pool>) and
// `parameters.httpRoute.parentRef.name` to the console gateway — see
// stampOpenovaMCPOrgParameters of the handler package. The parentRef stamp is independent of the
// hostnames deference: even a caller who pinned their own hostnames still
// needs the console-gateway parentRef corrected (the chart default parents
// the Sovereign-wide gateway, which has no listener path a per-Org install
// can rely on being routed the same way). No-op (whole function) when
// orgConsoleHost is empty (mothership / unregistered tenant — fail-closed,
// chart defaults hold).
func StampMCP(params map[string]interface{}, orgConsoleHost string) {
	host := strings.ToLower(strings.TrimSpace(orgConsoleHost))
	if host == "" {
		return
	}
	// console.<slug>.<pool> → <slug>.<pool>; require a dotted host so a bare
	// label can't produce a zone-less "mcp." host.
	parts := strings.SplitN(host, ".", 2)
	if len(parts) != 2 || parts[1] == "" {
		return
	}
	gateHost := "mcp." + parts[1]

	hr, _ := params["httpRoute"].(map[string]interface{})
	if hr == nil {
		hr = map[string]interface{}{}
	}
	if existing, ok := hr["hostnames"].([]interface{}); !ok || len(existing) == 0 {
		hr["hostnames"] = []interface{}{gateHost}
	}
	if parent, _ := hr["parentRef"].(map[string]interface{}); len(parent) == 0 {
		hr["parentRef"] = map[string]interface{}{"name": mcpParentRef}
	}
	params["httpRoute"] = hr
}
