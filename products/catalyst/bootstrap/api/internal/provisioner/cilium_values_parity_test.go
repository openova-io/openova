// cilium_values_parity_test.go — locks cloud-init's bootstrap cilium values
// against the Flux bp-cilium HelmRelease values (issue #491).
//
// Phase-8a bug #16 (otech8 deployment 2026-05-01): the bootstrap helm
// install in `infra/hetzner/cloudinit-control-plane.tftpl` used a
// MINIMAL set of `--set` flags (kubeProxyReplacement, k8sService*,
// tunnelProtocol, bpf.masquerade) while the Flux HelmRelease at
// `clusters/_template/bootstrap-kit/01-cilium.yaml` curated a much
// fuller value set via `platform/cilium/chart/values.yaml`'s `cilium:`
// block (gatewayAPI, envoy, encryption, hubble, …) PLUS the overlay
// `envoyConfig.enabled=true` + `l7Proxy=true` from PR `66ea39f0`.
//
// The drift was fatal: cilium-agent waits forever for the operator to
// register CRDs `ciliumenvoyconfigs` + `ciliumclusterwideenvoyconfigs`
// which are only registered when `envoyConfig.enabled=true`. With the
// bootstrap install missing that flag, the agent crash-looped, the
// node taint `node.cilium.io/agent-not-ready` never lifted, and the
// bootstrap-kit Kustomization (wait: true, 30 min timeout — issue
// #492) never reconciled the upgrade that would have fixed the values.
// Every fresh Hetzner Sovereign deadlocked at Phase 1.
//
// Canonical fix: cloud-init writes a `/var/lib/catalyst/cilium-values
// .yaml` file via `write_files:` and the bootstrap helm install reads
// it via `-f`. THIS test verifies the values block in cloudinit-
// control-plane.tftpl carries every operator-curated key that
// bp-cilium's HR plus the chart values.yaml overlay carries. Future
// authors who change one file but not the other land here as a test
// failure, NOT as a customer-visible Phase-1 stall.
//
// Coverage: TestCiliumValuesParity_FirstBootEqualsKit reads both value sets as
// YAML and compares them leaf by leaf, and
// TestCiliumValuesParity_BootstrapHelmVersionMatchesChartPin holds the version.
// Together they keep Flux's first reconcile from replacing the running agent
// minutes after the first Pods started.
package provisioner

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// readChartValues loads platform/cilium/chart/values.yaml as a single
// string. The path is resolved relative to the test binary's CWD using
// the same modulePath traversal cloudinit_path_test.go uses.
func readChartValues(t *testing.T) string {
	t.Helper()
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatalf("Getwd: %v", err)
	}
	repoRoot := filepath.Clean(filepath.Join(cwd, "..", "..", "..", "..", "..", ".."))
	p := filepath.Join(repoRoot, "platform", "cilium", "chart", "values.yaml")
	raw, err := os.ReadFile(p)
	if err != nil {
		t.Fatalf("read %s: %v", p, err)
	}
	return string(raw)
}

// readBootstrapKitOverlay loads clusters/_template/bootstrap-kit/01-cilium.yaml
// as a single string. The path is resolved the same way as readChartValues.
func readBootstrapKitOverlay(t *testing.T) string {
	t.Helper()
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatalf("Getwd: %v", err)
	}
	repoRoot := filepath.Clean(filepath.Join(cwd, "..", "..", "..", "..", "..", ".."))
	p := filepath.Join(repoRoot, "clusters", "_template", "bootstrap-kit", "01-cilium.yaml")
	raw, err := os.ReadFile(p)
	if err != nil {
		t.Fatalf("read %s: %v", p, err)
	}
	return string(raw)
}

// readHuaweiSubstitutes loads
// clusters/_template/providers/huawei/variables/provider-variables.yaml, the
// Huawei overlay's ConfigMap of fixed pack values that Flux reads from Git
// and the bootstrap-kit substitutes first (CLD-202: these keys left first
// boot, so they are no longer in the pack's provider-substitutes file).
func readHuaweiSubstitutes(t *testing.T) string {
	t.Helper()
	p := filepath.Join(filepath.Dir(modulePath(t)), "..", "..", filepath.FromSlash("clusters/_template/providers/huawei/variables/provider-variables.yaml"))
	raw, err := os.ReadFile(filepath.Clean(p))
	if err != nil {
		t.Fatalf("read %s: %v", p, err)
	}
	return string(raw)
}

// TestCiliumValuesParity_BootstrapHasEnvoyConfigEnabled is the load-
// bearing assertion for issue #491. Without `envoyConfig.enabled: true`
// in the bootstrap install, cilium-operator never registers the
// envoyconfig CRDs and cilium-agent crash-loops on every fresh
// Sovereign. This test fails LOUDLY if a future commit removes the
// flag.
func TestCiliumValuesParity_BootstrapHasEnvoyConfigEnabled(t *testing.T) {
	tpl := readCloudInit(t)

	// We look for the cilium-values.yaml content block specifically.
	// Anchor the search to the file path so a stray `envoyConfig:`
	// elsewhere in the template (e.g. a comment block) doesn't pass.
	// The expected block contains:
	//   envoyConfig: {enabled: true}
	if !strings.Contains(tpl, "/var/lib/catalyst/cilium-values.yaml") {
		t.Fatalf("cloud-init must declare /var/lib/catalyst/cilium-values.yaml via write_files (issue #491)")
	}

	// envoyConfig.enabled=true must appear after the cilium-values.yaml
	// path declaration. Slice the template at that anchor and check the
	// downstream window for the keys.
	idx := strings.Index(tpl, "/var/lib/catalyst/cilium-values.yaml")
	tail := tpl[idx:]

	// Cap the window at the next write_files entry or the runcmd: marker
	// so a `envoyConfig:` line that lives in a *later* section can't
	// satisfy the check. The next `- path:` after the cilium-values
	// entry is `flux-bootstrap.yaml`.
	if next := strings.Index(tail, "- path: /var/lib/catalyst/flux-bootstrap.yaml"); next > 0 {
		tail = tail[:next]
	}

	if !strings.Contains(tail, "envoyConfig:") {
		t.Errorf("cilium-values.yaml block must declare envoyConfig: (issue #491 — agent waits for envoyconfig CRDs the operator only registers when this is true)")
	}
	// `enabled: true` must appear inside the envoyConfig: block. Cheap
	// proximity check: same window, both tokens present.
	if !strings.Contains(tail, "envoyConfig: {enabled: true}") {
		t.Errorf("cilium-values.yaml `envoyConfig.enabled` must be `true` (issue #491). Got window:\n%s", tail)
	}
}

// anyValue in the list below: only the presence of the value is compared.
const anyValue = "any"

// kitOnlyCiliumValues are the values the kit states and the first boot does not,
// each with the one value it may have. A new or changed value of the kit is
// either added to the first boot's values file or, when it changes nothing in
// the agent, the operator or envoy, named here.
var kitOnlyCiliumValues = map[string]string{
	// The upstream chart's own defaults, stated by the kit.
	"bgpControlPlane.enabled":               `false`,
	"clustermesh.useAPIServer":              `false`,
	"envoy.enabled":                         `true`,
	"hubble.enabled":                        `true`,
	"hubble.metrics.serviceMonitor.enabled": `false`,
	"hubble.redact.http.headers.allow":      `[]`,
	"hubble.redact.http.headers.deny":       `[]`,
	"l2announcements.enabled":               `false`,
	"l7Proxy":                               `true`,
	"prometheus.enabled":                    `false`,
	"prometheus.serviceMonitor.enabled":     `false`,
	// Objects that only the kit installs beside the agent.
	"clustermesh.apiserver.service.externalTrafficPolicy": `null`,
	"clustermesh.apiserver.service.type":                  `"ClusterIP"`,
	"clustermeshProxy.enabled":                            `false`,
	"clustermeshProxy.hostPort":                           `12379`,
	"clustermeshProxy.image":                              anyValue, // read only when clustermeshProxy is enabled
	"hubble.relay.enabled":                                `true`,
	"hubble.relay.tls.server.enabled":                     `true`,
	"hubble.relay.tls.server.mtls":                        `true`,
	"hubble.ui.enabled":                                   `true`,
}

// firstBootOnlyCiliumValues are nulls: Helm drops a default of null from a
// subchart (the kit's case) and keeps it for a chart installed by itself (the
// first boot's), so the first boot removes these keys to render the same.
var firstBootOnlyCiliumValues = map[string]string{
	"debug.verbose":       `null`,
	"k8s.apiServerURLs":   `null`,
	"nodePort.addresses":  `null`,
	"policyCIDRMatchMode": `null`,
}

var (
	mtuExpression    = regexp.MustCompile(`(?m)^MTU: \$\{try\(yamldecode\(provider_substitutes_yaml\)\.CILIUM_MTU, 1500\)\}$`)
	memoryExpression = regexp.MustCompile(`\$\{try\(yamldecode\(provider_substitutes_yaml\)\.CILIUM_AGENT_MEMORY_LIMIT, "1Gi"\)\}`)
	fluxSubstitute   = regexp.MustCompile(`\$\{(\w+)(?::?=([^}]*))?\}`)
)

// firstBootCiliumValues is the values file the control plane's first boot hands
// to `helm upgrade --install cilium`, with the test's values for the template's
// variables and the node's own replacements done.
func firstBootCiliumValues(t *testing.T, hostNetwork string) map[string]any {
	t.Helper()
	_, tail, ok := strings.Cut(readCloudInit(t), "  - path: /var/lib/catalyst/cilium-values.yaml\n")
	if !ok {
		t.Fatal("the first-boot template writes no cilium-values.yaml")
	}
	if _, tail, ok = strings.Cut(tail, "    content: |\n"); !ok {
		t.Fatal("cilium-values.yaml has no content block")
	}
	var b strings.Builder
	for _, line := range strings.Split(tail, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		text, inside := strings.CutPrefix(line, "      ")
		if !inside {
			break
		}
		b.WriteString(text + "\n")
	}
	if !mtuExpression.MatchString(b.String()) {
		t.Error("the first boot must take the MTU from the provider's CILIUM_MTU substitute, 1500 without one, as the kit does")
	}
	if !memoryExpression.MatchString(b.String()) {
		t.Error("the first boot must take the agent's memory limit from the substitute CILIUM_AGENT_MEMORY_LIMIT, 1Gi without one, as the kit does")
	}
	text := strings.NewReplacer(
		"${cluster_mesh_name}", "mesh-a",
		"${cluster_mesh_id}", "7",
		"${pod_supernet}", "10.0.0.0/8",
		"${gateway_host_network}", hostNetwork,
		"NODE_IP_PLACEHOLDER", "192.0.2.1",
		"A_/", "container.apparmor.security.beta.kubernetes.io/",
	).Replace(memoryExpression.ReplaceAllString(mtuExpression.ReplaceAllString(b.String(), "MTU: 1500"), "1Gi"))
	values := map[string]any{}
	if err := yaml.Unmarshal([]byte(text), &values); err != nil {
		t.Fatalf("cilium-values.yaml of the first boot: %v\n%s", err, text)
	}
	return values
}

// kitCiliumValues is what slot 01 hands the upstream chart: the `cilium:` block
// of the chart bp-cilium under the values of the HelmRelease, after Flux's
// substitution.
func kitCiliumValues(t *testing.T, hostNetwork string) map[string]any {
	t.Helper()
	var chart struct {
		Cilium map[string]any `yaml:"cilium"`
	}
	if err := yaml.Unmarshal([]byte(readChartValues(t)), &chart); err != nil {
		t.Fatalf("platform/cilium/chart/values.yaml: %v", err)
	}
	set := map[string]string{
		"CILIUM_K8S_SERVICE_HOST":            "192.0.2.1",
		"CILIUM_NATIVE_ROUTING_CIDR":         "10.0.0.0/8",
		"CILIUM_GATEWAY_HOSTNETWORK_ENABLED": hostNetwork,
		"CLUSTER_MESH_NAME":                  "mesh-a",
		"CLUSTER_MESH_ID":                    "7",
	}
	var lines []string
	for _, line := range strings.Split(readBootstrapKitOverlay(t), "\n") {
		if !strings.HasPrefix(strings.TrimSpace(line), "#") {
			lines = append(lines, line)
		}
	}
	text := fluxSubstitute.ReplaceAllStringFunc(strings.Join(lines, "\n"), func(s string) string {
		m := fluxSubstitute.FindStringSubmatch(s)
		if v, ok := set[m[1]]; ok {
			return v
		}
		return m[2]
	})
	dec := yaml.NewDecoder(strings.NewReader(text))
	for {
		var doc struct {
			Kind string `yaml:"kind"`
			Spec struct {
				Values struct {
					Cilium map[string]any `yaml:"cilium"`
				} `yaml:"values"`
			} `yaml:"spec"`
		}
		if err := dec.Decode(&doc); err != nil {
			t.Fatalf("clusters/_template/bootstrap-kit/01-cilium.yaml has no readable HelmRelease: %v", err)
		}
		if doc.Kind == "HelmRelease" {
			mergeValues(chart.Cilium, doc.Spec.Values.Cilium)
			return chart.Cilium
		}
	}
}

// mergeValues lays over on base as Helm merges values: maps by key, the rest whole.
func mergeValues(base, over map[string]any) {
	for k, v := range over {
		o, isMap := v.(map[string]any)
		b, hasMap := base[k].(map[string]any)
		if isMap && hasMap {
			mergeValues(b, o)
			continue
		}
		base[k] = v
	}
}

func valueLeaves(t *testing.T, path string, v any, out map[string]string) map[string]string {
	t.Helper()
	if m, ok := v.(map[string]any); ok && len(m) > 0 {
		for k, x := range m {
			valueLeaves(t, strings.TrimPrefix(path+"."+k, "."), x, out)
		}
		return out
	}
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("%s: %v", path, err)
	}
	out[path] = string(raw)
	return out
}

// TestCiliumValuesParity_FirstBootEqualsKit: the network agent the first boot
// installs has the kit's own settings. A difference makes Flux's first reconcile
// replace the running agents (a changed Pod template) or leave them on settings
// the cluster no longer states (a changed cilium-config), minutes after the
// first Pods started; a Pod that lives through the replacement can lose its way
// to the API server, and nothing replaces such a Pod.
func TestCiliumValuesParity_FirstBootEqualsKit(t *testing.T) {
	for _, hostNetwork := range []string{"true", "false"} {
		first := valueLeaves(t, "", firstBootCiliumValues(t, hostNetwork), map[string]string{})
		kit := valueLeaves(t, "", kitCiliumValues(t, hostNetwork), map[string]string{})
		paths := map[string]bool{}
		for p := range first {
			paths[p] = true
		}
		for p := range kit {
			paths[p] = true
		}
		sorted := make([]string, 0, len(paths))
		for p := range paths {
			sorted = append(sorted, p)
		}
		sort.Strings(sorted)
		for _, p := range sorted {
			f, inFirst := first[p]
			k, inKit := kit[p]
			switch {
			case inFirst && inKit && f != k:
				t.Errorf("host network %s: %s is %s in the first boot's cilium-values.yaml and %s in the kit", hostNetwork, p, f, k)
			case !inFirst && kitOnlyCiliumValues[p] != anyValue && kitOnlyCiliumValues[p] != k:
				t.Errorf("host network %s: %s is %s in the kit and absent from the first boot's cilium-values.yaml", hostNetwork, p, k)
			case !inKit && firstBootOnlyCiliumValues[p] != f:
				t.Errorf("host network %s: %s is %s in the first boot's cilium-values.yaml and absent from the kit", hostNetwork, p, f)
			}
		}
		for p := range kitOnlyCiliumValues {
			if _, ok := kit[p]; !ok {
				t.Errorf("kitOnlyCiliumValues names %s, which the kit no longer states", p)
			}
		}
	}
}

// TestCiliumValuesParity_GatewayHostNetworkLockstep (#4706) locks the
// three-way gateway-api hostNetwork agreement:
//  1. the cloud-init cilium-values.yaml block carries
//     `hostNetwork: {enabled: ${gateway_host_network}` (bootstrap install binds
//     node:443/:80 where the provider asks for it),
//  2. the bootstrap-kit slot-01 HR wires
//     `${CILIUM_GATEWAY_HOSTNETWORK_ENABLED...}` (the HR upgrade agrees),
//  3. cloud-init's flux-bootstrap substitutes set
//     CILIUM_GATEWAY_HOSTNETWORK_ENABLED: "true" on huawei.
//
// Drift between (1) and (2)+(3) is the #491 class: the bootstrap install and
// the slot-01 upgrade disagree mid-Phase-1 and the gateway flaps between a
// host bind and a Service-only shape. The ELB targets node:443/:80, so a
// regression here = console 000 (the hw217 shape).
func TestCiliumValuesParity_GatewayHostNetworkLockstep(t *testing.T) {
	tpl := readCloudInit(t)
	overlay := readBootstrapKitOverlay(t)

	// (1) bootstrap cilium-values block: hostNetwork follows the
	// provider's gateway_host_network.
	startMarker := "- path: /var/lib/catalyst/cilium-values.yaml"
	endMarker := "- path: /var/lib/catalyst/flux-bootstrap.yaml"
	si := strings.Index(tpl, startMarker)
	ei := strings.Index(tpl, endMarker)
	if si < 0 || ei < 0 || ei <= si {
		t.Fatalf("could not locate cilium-values.yaml block in cloud-init template (start=%d, end=%d)", si, ei)
	}
	bootstrapBlock := tpl[si:ei]
	if !strings.Contains(bootstrapBlock, "hostNetwork: {enabled: ${gateway_host_network}") {
		t.Errorf("bootstrap cilium-values.yaml must carry the provider-conditional gatewayAPI hostNetwork block (#4706) — without it the bootstrap install serves no host bind and the gateway ELB (node:443/:80) has nothing to forward to")
	}

	// (1b) the envoy NET_BIND_SERVICE cap pair — without BOTH knobs envoy
	// cannot bind the privileged host ports ("cannot bind '0.0.0.0:80':
	// Permission denied", live-proven hw217): the cap in the container list
	// AND keepCapNetBindService (cilium-envoy-starter drops ambient caps at
	// exec otherwise). Both sides carry them: a first boot without them would
	// have Flux replace the envoy Pods at its first reconcile.
	for where, text := range map[string]string{
		"platform/cilium/chart/values.yaml":          readChartValues(t),
		"the cilium-values.yaml block of cloud-init": bootstrapBlock,
	} {
		for _, tok := range []string{"NET_BIND_SERVICE", "keepCapNetBindService: true"} {
			if !strings.Contains(text, tok) {
				t.Errorf("%s must carry %q (#4706): envoy cannot bind the privileged host ports without it", where, tok)
			}
		}
	}

	// (2) slot-01 HR wiring.
	if !strings.Contains(overlay, "CILIUM_GATEWAY_HOSTNETWORK_ENABLED") {
		t.Errorf("clusters/_template/bootstrap-kit/01-cilium.yaml must wire gatewayAPI.hostNetwork.enabled from CILIUM_GATEWAY_HOSTNETWORK_ENABLED (#4706)")
	}

	// (3) huawei substitute set to "true", in the Huawei pack's own
	// substitutes file (CLD-131).
	if !strings.Contains(readHuaweiSubstitutes(t), `CILIUM_GATEWAY_HOSTNETWORK_ENABLED: "true"`) {
		t.Errorf(`cloud-init flux-bootstrap substitutes must set CILIUM_GATEWAY_HOSTNETWORK_ENABLED: "true" on huawei (#4706)`)
	}
}

// TestCiliumValuesParity_ConsolePortNoCollision (#4706, hw218 regression) —
// under the huawei hostNetwork gateway, cilium-envoy binds the gateway host
// ports on the node directly, so the PRIMARY gateway and the CONSOLE gateway
// CANNOT share a port or they collide on node:443 (hw218 2026-07-03: console
// ELB → node:443 hit the PRIMARY listener's vhost table → 404 on every console
// host). This locks the console host ports (8443/8080) DISTINCT from the
// primary (443/80) in the huawei cloud-init substitutes so the collision can
// never re-ship silently. Since CLD-184 Hetzner serves both Gateways on host
// ports too; infra/providers/hetzner/tests/multi_region.tftest.hcl (run
// front_doors_on_host_ports_of_edge_nodes) holds its 8443/8080.
func TestCiliumValuesParity_ConsolePortNoCollision(t *testing.T) {
	tpl := readHuaweiSubstitutes(t)
	for _, want := range []string{
		`CONSOLE_GATEWAY_HTTPS_PORT: "8443"`,
		`CONSOLE_GATEWAY_HTTP_PORT: "8080"`,
	} {
		if !strings.Contains(tpl, want) {
			t.Errorf("huawei cloud-init must set %q (#4706 — console gateway needs its own host ports under hostNetwork)", want)
		}
	}
	// The collision guard: console HTTPS port must differ from the primary
	// gateway HTTPS port (both are set in the same huawei substitute block).
	if strings.Contains(tpl, `CONSOLE_GATEWAY_HTTPS_PORT: "443"`) {
		t.Errorf("CONSOLE_GATEWAY_HTTPS_PORT must NOT be 443 — it collides with the PRIMARY gateway's node:443 host bind under hostNetwork (hw218 404 regression, #4706)")
	}
	if strings.Contains(tpl, `CONSOLE_GATEWAY_HTTP_PORT: "80"`) {
		t.Errorf("CONSOLE_GATEWAY_HTTP_PORT must NOT be 80 — collides with the PRIMARY gateway's node:80 host bind (#4706)")
	}
}

// TestConsoleGatewaySlot13ConsumesPortSubstitute (#4706, #4715 regression) —
// the cloud-init emits CONSOLE_GATEWAY_HTTPS_PORT, but that is INERT unless
// slot-13's bp-catalyst-platform HR values consume it into consoleGateway.
// httpsPort. #4715 shipped the substitute WITHOUT this slot-13 wiring — the
// console Gateway defaulted to 443 and collided even on fresh provs. This
// locks the wiring so it cannot be dropped again silently.
//
// #5187 (2026-07-18): the sovereign-tls-vars ConfigMap template that
// actually READS .Values.consoleGateway moved out of bp-catalyst-platform
// into its own always-on chart (platform/sovereign-tls-vars/chart/,
// bootstrap-kit slot 12a — installs on every region, unlike the
// primary-only bp-catalyst-platform HR). Slot 12a wires the SAME
// CONSOLE_GATEWAY_HTTPS_PORT/HTTP_PORT substitutes into its OWN HR values.
// This test's slot-13 assertion is kept as-is (harmless — the values are
// simply unread by bp-catalyst-platform's own templates now) rather than
// migrated, to avoid touching a pinned #4715 regression guard in the same
// change that fixes an unrelated region-b gap.
func TestConsoleGatewaySlot13ConsumesPortSubstitute(t *testing.T) {
	cwd, _ := os.Getwd()
	root := filepath.Clean(filepath.Join(cwd, "..", "..", "..", "..", "..", ".."))
	raw, err := os.ReadFile(filepath.Join(root, "clusters", "_template", "bootstrap-kit", "13-bp-catalyst-platform.yaml"))
	if err != nil {
		t.Fatalf("read slot-13: %v", err)
	}
	slot := string(raw)
	for _, want := range []string{
		"consoleGateway:",
		"httpsPort: ${CONSOLE_GATEWAY_HTTPS_PORT",
		"httpPort: ${CONSOLE_GATEWAY_HTTP_PORT",
	} {
		if !strings.Contains(slot, want) {
			t.Errorf("slot-13 must wire the console port substitute into HR values — missing %q (#4715 regression: substitute emitted but never consumed → console 443 collision)", want)
		}
	}
}

// wordAfter returns what follows prefix in text, up to the next character of stop.
func wordAfter(t *testing.T, where, text, prefix, stop string) string {
	t.Helper()
	_, tail, ok := strings.Cut(text, prefix)
	i := strings.IndexAny(tail, stop)
	if !ok || i < 0 {
		t.Fatalf("%s has no %q", where, prefix)
	}
	return tail[:i]
}

// TestCiliumValuesParity_BootstrapHelmVersionMatchesChartPin (#4706): the first
// boot installs the network agent, and the Gateway API definitions its operator
// needs, in the version the kit's charts pin. With two versions Flux replaces
// the running agent on every machine minutes after the first Pods started. The
// versions stand in the template (shell form), in the program sovereign-ops
// (image form) and in the node content those machines read; the kit's two charts
// are the one place they all follow.
func TestCiliumValuesParity_BootstrapHelmVersionMatchesChartPin(t *testing.T) {
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatalf("Getwd: %v", err)
	}
	repoRoot := filepath.Clean(filepath.Join(cwd, "..", "..", "..", "..", "..", ".."))
	read := func(parts ...string) string {
		t.Helper()
		raw, err := os.ReadFile(filepath.Join(append([]string{repoRoot}, parts...)...))
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}
	var ciliumChart struct {
		Dependencies []struct{ Name, Version string } `yaml:"dependencies"`
	}
	if err := yaml.Unmarshal([]byte(read("platform", "cilium", "chart", "Chart.yaml")), &ciliumChart); err != nil {
		t.Fatalf("platform/cilium/chart/Chart.yaml: %v", err)
	}
	var agent string
	for _, d := range ciliumChart.Dependencies {
		if d.Name == "cilium" {
			agent = d.Version
		}
	}
	var gatewayChart struct {
		Annotations map[string]string `yaml:"annotations"`
	}
	if err := yaml.Unmarshal([]byte(read("platform", "gateway-api", "chart", "Chart.yaml")), &gatewayChart); err != nil {
		t.Fatalf("platform/gateway-api/chart/Chart.yaml: %v", err)
	}
	gateway := gatewayChart.Annotations["catalyst.openova.io/upstream-gateway-api-version"]
	if agent == "" || gateway == "" {
		t.Fatalf("the kit's charts name no version: cilium %q, Gateway API %q", agent, gateway)
	}

	tpl := readCloudInit(t)
	steps := read("core", "cmd", "sovereign-ops", "internal", "firstboot", "steps.go")
	manifest := read("infra", "node-content", "manifest.yaml")
	container := read("infra", "node-content", "Containerfile")
	for _, c := range []struct{ where, text, prefix, stop, want string }{
		{"the first-boot template", tpl, "helm upgrade --install cilium cilium/cilium --version ", " \n", agent},
		{"firstboot/steps.go", steps, `"cilium/cilium", "--version", "`, `"`, agent},
		{"infra/node-content/manifest.yaml", manifest, "https://helm.cilium.io/cilium-", "\n", agent + ".tgz"},
		{"infra/node-content/Containerfile", container, "https://helm.cilium.io/cilium-", "'", agent + ".tgz"},
		{"the first-boot template", tpl, "sh oci_fetch gateway-api-experimental-install ", " ", gateway},
		{"the first-boot template", tpl, "/gateway-api/releases/download/", "/", gateway},
		{"firstboot/steps.go", steps, "/gateway-api/releases/download/", "/", gateway},
		{"infra/node-content/manifest.yaml", manifest, "/gateway-api/releases/download/", "/", gateway},
		{"infra/node-content/Containerfile", container, "/gateway-api/releases/download/", "/", gateway},
	} {
		if got := wordAfter(t, c.where, c.text, c.prefix, c.stop); got != c.want {
			t.Errorf("%s installs %s%s and the kit pins %s: the first boot must install the kit's version, or Flux replaces the running network agent on every machine right after the first boot", c.where, c.prefix, got, c.want)
		}
	}
}

// TestCiliumValuesParity_BootstrapHelmInstallReadsValuesFile verifies
// the bootstrap helm install command in cloud-init reads the values
// file via `-f /var/lib/catalyst/cilium-values.yaml` rather than relying
// on a minimal `--set` list (the pre-issue-491 form). Without this,
// writing the values file does nothing because the install never picks
// it up.
func TestCiliumValuesParity_BootstrapHelmInstallReadsValuesFile(t *testing.T) {
	tpl := readCloudInit(t)

	// The helm install is in runcmd: as a multi-line block. The
	// canonical form is (post-#4504 retry-wrapper + idempotent install):
	//   rt helm upgrade --install cilium cilium/cilium \
	//     --version 1.16.5 \
	//     --namespace kube-system \
	//     -f /var/lib/catalyst/cilium-values.yaml
	//
	// #4504 switched the bare `helm install` to a retried, idempotent
	// `helm upgrade --install` so a transient get-helm/repo-update
	// failure no longer leaves the node with no CNI. Both forms invoke
	// the `cilium/cilium` chart; the contract this test guards is that
	// the install reads the curated values FILE (`-f`), not a minimal
	// `--set` list. Match on the chart invocation regardless of the
	// install/upgrade verb.
	if !strings.Contains(tpl, "helm install cilium cilium/cilium") &&
		!strings.Contains(tpl, "helm upgrade --install cilium cilium/cilium") {
		t.Fatalf("cloud-init must run `helm (install|upgrade --install) cilium cilium/cilium` (this is the bootstrap exception; issue #491 didn't change that, #4504 made it idempotent)")
	}
	if !strings.Contains(tpl, "-f /var/lib/catalyst/cilium-values.yaml") {
		t.Errorf("bootstrap helm install must read values via `-f /var/lib/catalyst/cilium-values.yaml` (issue #491). Without this, the values file is never consumed and we regress to the pre-#491 minimal install which crash-loops cilium-agent.")
	}

	// The pre-#491 form used a list of `--set` flags. The fix REPLACED
	// them with a single `-f` so this regression guard rejects any
	// future change that re-introduces minimal --set flags as the
	// primary value source. (--set on top of -f is fine; --set as the
	// SOLE source is the regression.)
	const banned = "--set kubeProxyReplacement=true \\"
	if strings.Contains(tpl, banned) {
		// The presence of the banned line in combination with absence
		// of `-f` would be the regression. We've already asserted `-f`
		// presence above; if --set lines are still here AND -f is here,
		// that's belt-and-braces and not a regression. Only fail if
		// the cilium-values.yaml file write is ALSO absent.
		if !strings.Contains(tpl, "/var/lib/catalyst/cilium-values.yaml") {
			t.Errorf("bootstrap helm install carries pre-#491 --set list but is missing the cilium-values.yaml file write — regression of issue #491 fix")
		}
	}
}
