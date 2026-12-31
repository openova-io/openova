// tenant_console_ports.go — NET-628 (ADR-0050, point 12). When the console
// Gateway moves between its public ports and the inner ones behind its firewall,
// the chart moves the apex listeners only. A listener of an Organization that
// stays on a public port keeps the Gateway answering there past the firewall,
// for as long as that one Organization has no pass that succeeds. So every pass that reads
// the Gateway moves the listeners of all Organizations with it, both ways.
package controller

import "strings"

const (
	orgHTTPSListenerPrefix       = consoleApexListenerHTTPSName + "-"
	orgHTTPListenerPrefix        = consoleApexListenerHTTPName + "-"
	orgPassthroughListenerPrefix = "console-tls-"
)

// moveOrganizationListeners sets the port of every Organization's listener to
// that of the apex pair, in place, and reports whether one differed. It changes
// the port alone; the rest of a listener stays its own Organization's pass. A
// Gateway that lacks one of the two apex listeners is left as it is: what its
// ports should be is then not known.
func moveOrganizationListeners(listeners []any) bool {
	apex := map[string]bool{}
	for _, l := range listeners {
		if m, ok := l.(map[string]any); ok {
			name, _ := m["name"].(string)
			_, hasPort := listenerPort(m)
			apex[name] = hasPort
		}
	}
	if !apex[consoleApexListenerHTTPSName] || !apex[consoleApexListenerHTTPName] {
		return false
	}
	httpsPort, httpPort := consoleApexListenerPorts(listeners)
	changed := false
	for _, l := range listeners {
		m, ok := l.(map[string]any)
		if !ok {
			continue
		}
		name, _ := m["name"].(string)
		want := httpsPort
		switch {
		case strings.HasPrefix(name, orgHTTPSListenerPrefix), strings.HasPrefix(name, orgPassthroughListenerPrefix):
		case strings.HasPrefix(name, orgHTTPListenerPrefix):
			want = httpPort
		default:
			continue
		}
		if have, _ := listenerPort(m); have != want {
			m["port"], changed = want, true
		}
	}
	return changed
}
