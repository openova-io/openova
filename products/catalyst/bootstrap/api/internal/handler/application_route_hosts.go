package handler

import (
	"fmt"
	"net/http"
	"sort"
	"strings"
)

// consoleHostLabel is the first label of every console host. The policy
// route-host-ownership (platform/kyverno-policies) admits a route under it from
// the platform's own namespaces alone (SEC-648).
const consoleHostLabel = "console"

// codeConsoleHostReserved is the error code of every door that refuses a host.
const codeConsoleHostReserved = "host-not-admitted"

// routeHostKeys are the parameters under which a Blueprint takes the public host
// of its own route: gateway.host, route.host, httpRoute.hostnames,
// ingress.webmail.host. A key that names a host the chart only calls or
// announces (tenantHost, issuerHost, smtpHost) is not one of them.
var routeHostKeys = map[string]bool{
	"host": true, "hosts": true, "hostname": true, "hostnames": true,
	"publicHost": true, "webmailHost": true, "adminHost": true,
}

// routeHostRefusal returns the plain line that refuses the parameters of an
// Application, or "" when they are fine. It refuses the console host, and a
// wildcard that is not strictly below the zone of the Organization, which is
// orgConsoleHost without its first label; with no zone known every wildcard is
// refused. The admission policy holds the whole rule against the live Gateways;
// this check answers before anything is written, at the field the person typed.
func routeHostRefusal(params map[string]interface{}, orgConsoleHost string) string {
	zone, found := strings.CutPrefix(normalHost(orgConsoleHost), consoleHostLabel+".")
	if !found {
		zone = ""
	}
	return routeHostRefusalAt("", params, false, zone)
}

func routeHostRefusalAt(path string, v interface{}, isHost bool, zone string) string {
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
			if msg := routeHostRefusalAt(at, t[k], routeHostKeys[k], zone); msg != "" {
				return msg
			}
		}
	case []interface{}:
		for i, x := range t {
			if msg := routeHostRefusalAt(fmt.Sprintf("%s[%d]", path, i), x, isHost, zone); msg != "" {
				return msg
			}
		}
	case []string:
		for i, x := range t {
			if msg := routeHostRefusalAt(fmt.Sprintf("%s[%d]", path, i), x, isHost, zone); msg != "" {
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

// routeHostRefError is routeHostRefusal in the envelope of createApplicationInstance.
func routeHostRefError(params map[string]interface{}, orgConsoleHost string) *refError {
	if msg := routeHostRefusal(params, orgConsoleHost); msg != "" {
		return &refError{Status: http.StatusBadRequest, Code: codeConsoleHostReserved, Field: "values", Message: msg}
	}
	return nil
}
