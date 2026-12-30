package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The Gateways of the tree take their listeners from the ConfigMap of the
// render and their names from the value set; a render without the ConfigMap has
// no Gateway; one whose listeners are missing is an error, not a kit whose
// routes nobody owns.
func TestRenderGateways(t *testing.T) {
	needTools(t)
	root, err := gitTop(".")
	if err != nil {
		t.Fatal(err)
	}
	values := filepath.Join(t.TempDir(), "values.env")
	if err := os.WriteFile(values, []byte("SOVEREIGN_FQDN=cloud.example\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	e := &env{root: root, self: root, work: t.TempDir(), kyverno: "kyverno", vars: []string{values}}
	if err := e.setup(); err != nil {
		t.Fatal(err)
	}
	with := func(data obj) []release {
		return []release{{name: "vars", objects: []obj{{"kind": "ConfigMap", "metadata": obj{"name": gatewayVars}, "data": data}}}}
	}
	r, ok, err := e.renderGateways(with(obj{
		"PARENT_DOMAINS_LISTENERS_YAML": `[{"name":"https","hostname":"*.cloud.example"}]`,
		"CONSOLE_LISTENERS_YAML":        `[{"name":"console-https","hostname":"console.cloud.example"}]`,
	}))
	if err != nil || !ok {
		t.Fatalf("ok %v, error %v", ok, err)
	}
	hosts := map[string]string{}
	for _, o := range r.objects {
		name := str(o["kind"]) + "/" + str(dig(o, "metadata", "name"))
		for _, l := range list(dig(o, "spec", "listeners")) {
			hosts[name] += str(dig(l, "hostname"))
		}
		hosts[name] += strings.Join(stringList(dig(o, "spec", "hostnames")), ",")
	}
	for name, want := range map[string]string{
		"Gateway/cilium-gateway": "*.cloud.example", "Gateway/cilium-gateway-console": "console.cloud.example",
		"HTTPRoute/console-http-redirect": "console.cloud.example",
	} {
		if hosts[name] != want {
			t.Errorf("%s: hosts %q, want %q", name, hosts[name], want)
		}
	}
	if _, ok, err := e.renderGateways([]release{{name: "other"}}); ok || err != nil {
		t.Errorf("a render without the ConfigMap: ok %v, error %v", ok, err)
	}
	if _, _, err := e.renderGateways(with(obj{"PARENT_DOMAINS_LISTENERS_YAML": "[]", "CONSOLE_LISTENERS_YAML": "[]"})); err == nil {
		t.Error("Gateways without a listener give no error")
	}
}
