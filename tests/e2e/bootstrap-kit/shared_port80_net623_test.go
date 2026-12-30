// NET-623: the plain-HTTP port of the shared Gateway answers every host of the
// Gateway with a permanent redirect to its own https address, and hands no
// request to a service.
//
// A route that names neither a listener nor a port attaches to every listener
// that admits its namespace, the plain one included, and an exact hostname wins
// over a route for all hosts. So a redirect for all hosts is not enough: the
// plain listeners must admit no service's route. The test reads both Gateways a
// Sovereign gets, the one of the first boot (slot 01) and the one of the
// Kustomization sovereign-tls, with a service route in every namespace the kit
// admits and with the Hubble route the way its chart renders it.
package bootstrapkit

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// n623Slot is every document of slot 01 after the Flux substitution with vars.
func n623Slot(t *testing.T, root string, vars map[string]string) []map[string]any {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(root, "clusters", "_template", "bootstrap-kit", "01-cilium.yaml")) //nolint:gosec // a file of this repository
	if err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(t.TempDir(), "slot.yaml")
	if err := os.WriteFile(p, []byte(cbdSubstitute(string(raw), vars)), 0o600); err != nil {
		t.Fatal(err)
	}
	return readYAMLDocs(t, p)
}

// n623Hubble renders the Hubble route with the values slot 01 gives the chart.
// Only the route's template is copied: the chart's dependencies are not needed.
func n623Hubble(t *testing.T, root string, slot []map[string]any) map[string]any {
	t.Helper()
	helmBin := os.Getenv("HELM_BIN")
	if helmBin == "" {
		helmBin = "helm"
	}
	if _, err := exec.LookPath(helmBin); err != nil {
		t.Fatalf("helm not on PATH (%v): the Hubble route cannot be rendered", err)
	}
	var overlay any
	for _, d := range slot {
		if d["kind"] == "HelmRelease" {
			if o := dig(d, "spec", "values", "catalystOverlay"); o != nil {
				overlay = o
			}
		}
	}
	if overlay == nil {
		t.Fatal("slot 01 gives the chart no catalystOverlay")
	}
	src := filepath.Join(root, "platform", "cilium", "chart")
	files := map[string][]byte{"Chart.yaml": []byte("apiVersion: v2\nname: bp-cilium\nversion: 0.0.1\n")}
	for _, name := range []string{"values.yaml", "templates/hubble-ui-httproute.yaml"} {
		b, err := os.ReadFile(filepath.Join(src, name)) //nolint:gosec // a file of the chart, named by the test
		if err != nil {
			t.Fatal(err)
		}
		files[name] = b
	}
	files["over.yaml"], _ = yaml.Marshal(map[string]any{"catalystOverlay": overlay})
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "templates"), 0o750); err != nil {
		t.Fatal(err)
	}
	for name, b := range files {
		if err := os.WriteFile(filepath.Join(dir, name), b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, d := range cbdRender(t, helmBin, dir, "cilium", ".", "-f", "over.yaml") {
		if d["kind"] == "HTTPRoute" {
			return d
		}
	}
	t.Fatal("the chart rendered no Hubble route")
	return nil
}

// n623ServiceRoutes is one service route per namespace the kit's list admits,
// attached the way the kit's charts attach: the Gateway alone, no listener.
// It returns the routes and the host of each.
func n623ServiceRoutes(t *testing.T, root string) ([]map[string]any, []string) {
	t.Helper()
	docs := readYAMLDocs(t, filepath.Join(root, "platform", "sovereign-tls-vars", "chart", "values.yaml"))
	var routes []map[string]any
	var hosts []string
	for _, v := range list(docs[0]["routeNamespaces"]) {
		ns := n331Str(v)
		if ns == "kube-system" {
			continue // the Gateway's own namespace: its service route is Hubble's, rendered from the chart
		}
		host := ns + "." + n331FQDN
		hosts = append(hosts, host)
		routes = append(routes, map[string]any{
			"kind":     "HTTPRoute",
			"metadata": map[string]any{"name": ns, "namespace": ns},
			"spec": map[string]any{
				"parentRefs": []any{map[string]any{"name": "cilium-gateway", "namespace": "kube-system"}},
				"hostnames":  []any{host},
				"rules":      []any{map[string]any{"backendRefs": []any{map[string]any{"name": ns, "port": 80}}}},
			},
		})
	}
	if len(routes) == 0 {
		t.Fatal("routeNamespaces lists no namespace: nothing to measure")
	}
	return routes, hosts
}

func TestSharedGateway_PlainPortRedirectsEveryHost(t *testing.T) {
	root := repoRoot(t)
	services, serviceHosts := n623ServiceRoutes(t, root)
	layouts := []struct {
		name  string
		zones []map[string]string
	}{
		{"one zone", []map[string]string{{"name": n331FQDN, "role": "primary"}}},
		{"own zone and an Organization pool",
			[]map[string]string{{"name": n331FQDN, "role": "primary"}, {"name": "omani.homes", "role": "org-pool"}}},
		{"under a parent zone", []map[string]string{{"name": "omani.works", "role": "primary"}}},
	}
	for _, p := range n331Packs(t, root) {
		for _, lay := range layouts {
			for _, moved := range []bool{false, true} {
				p, httpPort, httpsPort, name := p, 80, 443, p.file+": "+lay.name
				if moved { // the firewall holds 80 and 443, the Gateway sits behind it
					httpPort, httpsPort, name = 18080, 18443, name+", ports moved"
					p.sharedHTTP, p.sharedHTTPS = httpPort, httpsPort
				}
				t.Run(name, func(t *testing.T) {
					vars := n331Vars(t, root, lay.zones, p)
					vars["SOVEREIGN_GATEWAY_HTTP_PORT"] = strconv.Itoa(httpPort)
					vars["SOVEREIGN_GATEWAY_HTTPS_PORT"] = strconv.Itoa(httpsPort)
					slot := n623Slot(t, root, vars)
					hubble := n623Hubble(t, root, slot)
					tree := n331Tree(t, root, vars)

					// The first Gateway is the one of slot 01, with the routes of the tree.
					var first []map[string]any
					for _, d := range slot {
						if d["kind"] == "Gateway" {
							first = append(first, d)
						}
					}
					if len(first) == 0 {
						t.Fatal("slot 01 holds no Gateway")
					}
					for _, d := range tree {
						if d["kind"] != "Gateway" {
							first = append(first, d)
						}
					}
					hubbleHost := "hubble." + n331FQDN
					hosts := append([]string{hubbleHost, "console." + n331FQDN, "no-service." + n331FQDN}, serviceHosts...)
					poolHosts := []string{}
					for _, z := range lay.zones {
						poolHosts = append(poolHosts, "no-service."+z["name"])
					}
					for _, g := range []struct {
						name  string
						docs  []map[string]any
						hosts []string
					}{
						{"slot 01", first, hosts},
						{"sovereign-tls", tree, append(append([]string{}, hosts...), poolHosts...)},
					} {
						docs := append(append(append([]map[string]any{}, g.docs...), services...), hubble)
						for _, h := range g.hosts {
							if got, want := n331Answer(t, docs, h, httpPort, "HTTP"), "301 https://"+h+"/"; got != want {
								t.Errorf("%s: GET http://%s/ on port %d answers %s, want %s", g.name, h, httpPort, got, want)
							}
						}
						for _, h := range append([]string{hubbleHost}, serviceHosts...) {
							if got := n331Answer(t, docs, h, httpsPort, "HTTPS"); !strings.HasPrefix(got, "200 ") {
								t.Errorf("%s: GET https://%s/ on port %d answers %s, want its service", g.name, h, httpsPort, got)
							}
						}
					}
				})
			}
		}
	}
}
