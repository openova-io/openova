// tenant_console_ports_test.go — NET-628. No listener of any Organization stays
// on the ports the console Gateway has left.
package controller

import (
	"context"
	"testing"
)

// orgListeners are the listeners of an Organization none of whose own passes
// succeeds, on the given ports.
func orgListeners(slug string, https, http int64) []any {
	host := "*." + slug + ".omani.rest"
	return []any{
		map[string]any{"name": "console-https-" + slug, "hostname": host, "port": https, "protocol": "HTTPS",
			"tls": map[string]any{"mode": "Terminate", "certificateRefs": []any{map[string]any{"kind": "Secret", "name": "org-wildcard-tls-" + slug + "-omani-rest"}}}},
		map[string]any{"name": "console-http-" + slug, "hostname": host, "port": http, "protocol": "HTTP"},
		map[string]any{"name": "console-tls-" + slug + "-api", "hostname": "api." + slug + ".omani.rest", "port": https, "protocol": "TLS",
			"tls": map[string]any{"mode": "Passthrough"}},
	}
}

// listenerPorts reads the live Gateway: listener name to port.
func listenerPorts(t *testing.T, r *Reconciler) map[string]int64 {
	t.Helper()
	listeners, err := r.consoleListeners(context.Background(), r.Client)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]int64{}
	for _, l := range listeners {
		m := l.(map[string]any)
		port, _ := listenerPort(m)
		out[m["name"].(string)] = port
	}
	return out
}

func wantPorts(t *testing.T, when string, got map[string]int64, https, http int64, names ...string) {
	t.Helper()
	for _, slug := range names {
		for name, want := range map[string]int64{"console-https-" + slug: https, "console-http-" + slug: http, "console-tls-" + slug + "-api": https} {
			if got[name] != want {
				t.Errorf("%s: listener %s is on port %d, want %d", when, name, got[name], want)
			}
		}
	}
}

// The switch of the firewall, on and off, with an Organization whose own pass
// never comes: a pass of another one moves its listeners too, and so does the
// removal of another one.
func TestEveryOrganizationMovesWithTheGateway(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	public := apexPair()
	public[0].(map[string]any)["port"], public[1].(map[string]any)["port"] = int64(8443), int64(8080)
	for name, c := range map[string]struct {
		apex         []any
		from0, from1 int64
		to0, to1     int64
	}{
		"on":  {innerPair(), 8443, 8080, 8445, 8082},
		"off": {public, 8445, 8082, 8443, 8080},
	} {
		org := poolOrgFor()
		org.Spec.TenantPublic.PassthroughHosts = []string{"api"}
		r := frontedReconciler(t, org, append(c.apex, orgListeners("zeta", c.from0, c.from1)...), true)
		if _, err := r.reconcileTenantConsoleTLS(ctx, org); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		wantPorts(t, name+", another Organization's pass", listenerPorts(t, r), c.to0, c.to1, "acme", "zeta")
		if changed, err := r.reconcileTenantConsoleTLS(ctx, org); err != nil || changed {
			t.Errorf("%s: a second pass must write nothing: changed=%v err=%v", name, changed, err)
		}

		r = frontedReconciler(t, org, append(append([]any{}, c.apex...), orgListeners("zeta", c.from0, c.from1)...), true)
		if _, err := r.teardownTenantConsoleTLS(ctx, org); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		wantPorts(t, name+", another Organization's removal", listenerPorts(t, r), c.to0, c.to1, "zeta")
	}
}

// Without both apex listeners the Gateway does not say where it serves.
func TestListenersStayWhereTheGatewayDoesNotSay(t *testing.T) {
	t.Parallel()
	listeners := append(innerPair()[:1], orgListeners("zeta", 8443, 8080)...)
	if moveOrganizationListeners(listeners) {
		t.Error("the listeners were moved without the pair of the Gateway")
	}
}
