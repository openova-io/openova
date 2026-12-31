package bootstrapkit

import (
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// SEC-623: the gateway of the Organization services counts its limits by the
// caller's address, which it reads from a request of the platform's Gateway
// only. In an installation of several regions the Gateway of each region calls
// it from that region's Pod range, so slot 13 hands the service the range of
// the installation, and the chart passes on what it gets and holds no range.
func TestTheGatewayTrustsTheGatewayOfEveryRegion(t *testing.T) {
	root := repoRoot(t)
	raw, err := os.ReadFile(filepath.Join(root, "clusters", "_template", "bootstrap-kit", "13-bp-catalyst-platform.yaml")) //nolint:gosec // a file of this repository
	if err != nil {
		t.Fatal(err)
	}
	var ranges []any
	for _, d := range iprDocs(t, string(raw)) {
		if iprStr(d["kind"]) == "HelmRelease" {
			values := iprMap(iprMap(d["spec"])["values"])
			ranges, _ = iprMap(iprMap(values["orgServices"])["gateway"])["trustedProxies"].([]any)
		}
	}
	if len(ranges) == 0 {
		t.Fatal("slot 13 hands the gateway no trusted range")
	}
	for _, c := range []struct {
		name, pods string   // what first boot writes as CILIUM_NATIVE_ROUTING_CIDR
		in, out    []string // addresses of a Gateway's node in each region, and others
	}{
		{"one or two regions", "10.42.0.0/15", []string{"10.42.3.9", "10.43.3.9"}, []string{"10.96.0.1", "10.44.3.9", "203.0.113.7"}},
		{"more regions", "10.40.0.0/13", []string{"10.42.3.9", "10.43.3.9", "10.44.3.9"}, []string{"10.96.0.1", "203.0.113.7"}},
		{"another plan of addresses", "172.20.0.0/15", []string{"172.20.3.9", "172.21.3.9"}, []string{"10.42.3.9"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			var given []string
			for _, r := range ranges {
				given = append(given, strings.ReplaceAll(iprStr(r), "${CILIUM_NATIVE_ROUTING_CIDR}", c.pods))
			}
			env := gatewayEnv(t, root, given)["GATEWAY_TRUSTED_PROXIES"]
			var trusted []netip.Prefix
			for _, part := range strings.Split(env, ",") {
				p, err := netip.ParsePrefix(part)
				if err != nil {
					t.Fatalf("GATEWAY_TRUSTED_PROXIES is %q: %v", env, err)
				}
				trusted = append(trusted, p)
			}
			holds := func(addr string) bool {
				for _, p := range trusted {
					if p.Contains(netip.MustParseAddr(addr)) {
						return true
					}
				}
				return false
			}
			for _, a := range c.in {
				if !holds(a) {
					t.Errorf("the Gateway at %s is not trusted (%s): its callers share one limit", a, env)
				}
			}
			for _, a := range c.out {
				if holds(a) {
					t.Errorf("%s is trusted (%s) and is no Pod of the installation", a, env)
				}
			}
		})
	}
	if env, ok := gatewayEnv(t, root, nil)["GATEWAY_TRUSTED_PROXIES"]; !ok || env != "" {
		t.Errorf("without a value the chart trusts %q, want no range", env)
	}
}

// gatewayEnv renders the gateway of the Organization services and returns its
// container's plain settings.
func gatewayEnv(t *testing.T, root string, ranges []string) map[string]string {
	t.Helper()
	values := map[string]any{
		"ingress": map[string]any{"marketplace": map[string]any{"enabled": true}},
	}
	if ranges != nil {
		values["orgServices"] = map[string]any{"gateway": map[string]any{"trustedProxies": ranges}}
	}
	b, err := yaml.Marshal(values)
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(t.TempDir(), "values.yaml")
	if err := os.WriteFile(file, b, 0o600); err != nil {
		t.Fatal(err)
	}
	raw := iprHelm(t, filepath.Join("products", "catalyst", "chart"), "catalyst-platform", "catalyst-system", "templates/org-services/gateway.yaml", "-f", file)
	env := map[string]string{}
	for _, d := range iprDocs(t, raw) {
		if iprStr(d["kind"]) != "Deployment" {
			continue
		}
		containers, _ := iprMap(iprMap(iprMap(d["spec"])["template"])["spec"])["containers"].([]any)
		for _, c := range containers {
			list, _ := iprMap(c)["env"].([]any)
			for _, e := range list {
				env[iprStr(iprMap(e)["name"])] = iprStr(iprMap(e)["value"])
			}
		}
	}
	if len(env) == 0 {
		t.Fatal("the chart renders no gateway")
	}
	return env
}
