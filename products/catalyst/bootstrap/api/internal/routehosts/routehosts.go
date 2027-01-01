// Package routehosts holds which public host an Application's own route may
// name, and the one the platform gives to the route of bp-openova-mcp.
package routehosts

import (
	"fmt"
	"maps"
	"regexp"
	"slices"
	"sort"
	"strings"

	"github.com/openova-io/openova/core/services/shared/orgslug"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/consolegateway"
)

// consoleHostLabel is the first label of every console host. The policy
// route-host-ownership (platform/kyverno-policies) admits a route under it from
// the platform's own namespaces alone (SEC-648).
const consoleHostLabel = "console"

// RefusalCode is the error code of every door that refuses a host.
const RefusalCode = "host-not-admitted"

// Owners is what the API knows about who owns which host: the namespace the
// Application goes to, and the zones of the Sovereign. A field that is empty is
// not known, and the check it serves is left to the admission policy.
type Owners struct {
	Namespace    string            // the namespace of the Organization
	ConsoleHost  string            // console.<zone> of the Organization
	Installation string            // the Sovereign's own name
	Parents      []string          // the domains the Sovereign serves zones of Organizations under
	Registered   map[string]string // the console host of every Organization, and its namespace
}

// hostKeys are the parameters that hold a public host in the Blueprints' values.
var hostKeys = map[string]bool{"host": true, "hosts": true, "hostname": true, "hostnames": true}

// ownHostKeys always name a host the chart serves itself.
var ownHostKeys = map[string]bool{"publicHost": true, "webmailHost": true, "adminHost": true}

// ownHostPaths are the parameters of one chart that become the host of its own
// route although neither their name nor their block says so: bp-netbird serves
// its management domain when httproute.hostname is empty, and bp-cortex the
// hostname of an endpoint when route.host is.
var ownHostPaths = map[string]bool{
	"netbird.management.domain": true, "openova.endpoints.hostname": true,
}

// index is the place in a list, as a parameter's path writes it.
var index = regexp.MustCompile(`\[\d+\]`)

// routeBlocks are the values blocks of a chart's OWN route, in lower case. A
// host anywhere else is one the chart calls or announces (smtp.host,
// postgresql.host, egress.hosts), and only the console's name is refused there.
var routeBlocks = map[string]bool{
	"gateway": true, "route": true, "httproute": true, "ingress": true,
	"webmail": true, "adminroute": true, "publish": true, "hubbleui": true,
}

type hostKind int

const (
	noHost     hostKind = iota
	namedHost           // a host the chart calls or announces
	servedHost          // a host of the chart's own route
)

// Refusal returns the plain line that refuses the parameters of an
// Application, or "" when they are fine. It is the decision of the admission
// policy route-host-ownership, given before anything is written and at the
// field the person typed; both are tested with the one table
// platform/kyverno-policies/chart/tests/route-host-ownership/hosts.tsv.
func Refusal(params map[string]interface{}, o Owners) string {
	return refusalAt("", params, noHost, true, o)
}

// refusalAt walks the parameters. inRoute says that a host key at this place
// belongs to the chart's own route: at the top, or below a routeBlocks key.
func refusalAt(path string, v interface{}, kind hostKind, inRoute bool, o Owners) string {
	each := func(i int, x interface{}) string {
		return refusalAt(fmt.Sprintf("%s[%d]", path, i), x, kind, inRoute, o)
	}
	switch t := v.(type) {
	case map[string]interface{}:
		keys := make([]string, 0, len(t))
		for k := range t {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			at, in := k, routeBlocks[strings.ToLower(k)]
			if path != "" {
				at, in = path+"."+k, in || inRoute
			}
			kind := noHost
			switch {
			case ownHostKeys[k], hostKeys[k] && inRoute, ownHostPaths[index.ReplaceAllString(at, "")]:
				kind = servedHost
			case hostKeys[k]:
				kind = namedHost
			}
			if msg := refusalAt(at, t[k], kind, in, o); msg != "" {
				return msg
			}
		}
	case []interface{}:
		for i, x := range t {
			if msg := each(i, x); msg != "" {
				return msg
			}
		}
	case []string:
		for i, x := range t {
			if msg := each(i, x); msg != "" {
				return msg
			}
		}
	case string:
		if kind == noHost || strings.TrimSpace(t) == "" {
			return ""
		}
		if why := o.refuse(t, kind); why != "" {
			return fmt.Sprintf("the parameter %s names %q: %s", path, t, why)
		}
	}
	return ""
}

// hostForm is the form of a host in the Gateway API, as the policy holds it.
var hostForm = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$`)

// refuse says why the Organization may not serve the host, or "".
func (o Owners) refuse(raw string, kind hostKind) string {
	host := normalHost(raw)
	if first, _, _ := strings.Cut(strings.TrimPrefix(host, "*."), "."); first == consoleHostLabel {
		return fmt.Sprintf("a host that begins with %q belongs to the console and only the platform serves pages there. Choose another first name, for example the name of the Application.", consoleHostLabel+".")
	}
	if kind != servedHost {
		return ""
	}
	if strings.HasPrefix(host, "*") {
		return "a wildcard covers hosts that are not this Application's alone. Name the exact host."
	}
	if !hostForm.MatchString(raw) {
		return "a host is written in lower case with letters, digits, dashes and dots, and without a dot at the end."
	}
	installation := normalHost(o.Installation)
	if orgslug.PlatformNamespace(o.Namespace) {
		return "" // a namespace of the platform: the admission policy judges it
	}
	// The platform's names come first: a zone that is, or holds, the Sovereign's
	// own name is no Organization's.
	zoneOf := func(consoleHost string) string {
		zone, ok := strings.CutPrefix(normalHost(consoleHost), consoleHostLabel+".")
		if !ok || installation != "" && below(installation, zone, true) {
			return ""
		}
		return zone
	}
	if zone := zoneOf(o.ConsoleHost); zone != "" && below(host, zone, false) {
		return ""
	}
	other := ""
	for consoleHost, namespace := range o.Registered {
		if zone := zoneOf(consoleHost); zone != "" && below(host, zone, false) {
			if namespace == o.Namespace {
				return ""
			}
			other = zone
		}
	}
	if other != "" {
		return "it lies in the zone of another Organization. Choose a host under the zone of this Organization, as <name>.<zone>, or under a domain of its own."
	}
	parents := append([]string{installation}, o.Parents...)
	for _, p := range parents {
		parent := normalHost(p)
		if parent == "" || !below(host, parent, true) {
			continue
		}
		// <name>.<namespace>.<parent> while the zone is not registered yet.
		coming := o.Namespace + "." + parent
		if rest, ok := strings.CutSuffix(host, "."+coming); ok && !strings.Contains(rest, ".") && zoneOf(consoleHostLabel+"."+coming) != "" {
			return ""
		}
	}
	for _, p := range parents {
		if parent := normalHost(p); parent != "" && below(host, parent, true) {
			return "it belongs to the platform. Choose a host under the zone of this Organization, as <name>.<zone>, or under a domain of its own."
		}
	}
	return ""
}

// StateMailDomain says to the mail chart that the Organization's zone is
// <slug>.<parent>, as the first order does (organization_gitops.go): the chart
// then uses the certificate the Organization already has and asks for none of
// its own (SOV-665). An own domain, a domain the caller typed and a zone that
// is not registered stay unsaid: the chart asks for a certificate there. The
// parameters come back changed, never in place; another Blueprint's come back
// as they are.
func (o Owners) StateMailDomain(blueprint string, params map[string]interface{}) map[string]interface{} {
	if strings.TrimPrefix(strings.ToLower(strings.TrimSpace(blueprint)), "bp-") != "stalwart-tenant" {
		return params
	}
	domain, isMap := params["domain"].(map[string]interface{})
	if params["domain"] != nil && !isMap || domain["primary"] != nil || domain["mode"] != nil {
		return params
	}
	zone, _ := strings.CutPrefix(normalHost(o.ConsoleHost), consoleHostLabel+".")
	_, parent, _ := strings.Cut(zone, ".")
	if parent == "" || !slices.ContainsFunc(append([]string{o.Installation}, o.Parents...), func(p string) bool {
		return normalHost(p) == parent
	}) {
		return params
	}
	stated := map[string]interface{}{"mode": "free-subdomain"}
	maps.Copy(stated, domain)
	out := map[string]interface{}{}
	maps.Copy(out, params)
	out["domain"] = stated
	return out
}

// below says that host lies under zone, or is it when bare is given.
func below(host, zone string, bare bool) bool {
	return strings.HasSuffix(host, "."+zone) || bare && host == zone
}

func normalHost(h string) string {
	return strings.TrimSuffix(strings.ToLower(strings.TrimSpace(h)), ".")
}

// StampMCP sets `parameters.httpRoute.hostnames[0]` to the
// Org's public MCP host (mcp.<slug>.<pool>, the exact inverse derivation of
// stampAgenityGateHost's agenity.<slug>.<pool>) and
// `parameters.httpRoute.parentRef` to consolegateway.ParentRef — see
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
		hr["parentRef"] = consolegateway.ParentRef()
	}
	params["httpRoute"] = hr
}
