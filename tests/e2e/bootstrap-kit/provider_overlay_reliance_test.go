package bootstrapkit

// The kit keys a provider pack relies on, held against the overlay of the
// pack. An audit of 22 December found the overlay of the AWS pack with
// `data: {}` while the pack builds its front door on host ports: its load
// balancer targets the instances on 443/80/8443/8080 and 53, its peer rule
// and its mesh endpoint name the ClusterMesh proxy port. With no key set the
// kit defaults held (the gateway off the host network, no dnsdist host port,
// no ClusterMesh proxy), so every target stayed unhealthy and the mesh never
// filled. Nothing failed before a live install: the overlay of a pack is
// read by no other test against what the pack itself declares.
//
// What a pack declares, read from infra/providers/<pack>:
//
//   - spec.network.loadBalancer.mode of profile.yaml. "external-hostport"
//     means a load balancer outside the cluster targets the node's own ports,
//     so the overlay must put the gateway on the host network
//     (CILIUM_GATEWAY_HOSTNETWORK_ENABLED "true"), put dnsdist on host port
//     53 (POWERDNS_DNSDIST_HOSTPORT "true") and write the four gateway ports,
//     each a port outside the node port range and none equal to another (the
//     sovereign and the console gateways share the host network of one node).
//     main.tf's gateway_host_network, which the first-boot reads, must say the
//     same as the mode.
//   - a line of the pack that writes CILIUM_CLUSTERMESH_PROXY_PORT (the
//     substitutes file or main.tf) means the pack opens and publishes the
//     ClusterMesh proxy port, so the overlay must turn the proxy on
//     (CILIUM_CLUSTERMESH_PROXY_ENABLED "true").
//   - the ports main.tf's load balancers target (the locals gateway_ports
//     and console_listeners, whose port and target the target groups take):
//     the four gateway ports of the overlay must be those ports, or the
//     balancers target host ports nothing listens on. A pack that names its
//     targets in another shape (Huawei's ELB members) is not compared here.
//   - a worker first boot that leaves the systemd-resolved stub on: a
//     cloudinit-worker template of the pack (day-2 node pools included) that
//     neither switches the stub off (DNSStubListener=no) nor takes the step
//     machine_resolver, or a .tf of the pack that hands machine_resolver "".
//     With dnsdist on host port 53, Cilium's host-namespace socket balancer
//     sends the node's own lookups to the stub (127.0.0.53:53) to the dnsdist
//     Pod (NET-185), so dnsdist must stay off the workers: the overlay writes
//     POWERDNS_DNSDIST_EDGE_ONLY "true". An audit of 22 December found the
//     AWS overlay putting dnsdist on host port 53 on every node.
//
// The overlay is read as Flux builds it (ppFluxBuild); the ConfigMap
// provider-variables is the one document of the folder.

import (
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
	"sigs.k8s.io/kustomize/api/types"
)

// porHostPort is the mode of a pack whose load balancer targets node ports
// the pods hold on the host network (never a node port of a Service).
const porHostPort = "external-hostport"

// porGatewayPorts are the four ports the two gateways listen on.
var porGatewayPorts = []string{
	"SOVEREIGN_GATEWAY_HTTPS_PORT",
	"SOVEREIGN_GATEWAY_HTTP_PORT",
	"CONSOLE_GATEWAY_HTTPS_PORT",
	"CONSOLE_GATEWAY_HTTP_PORT",
}

// porTargetKeys maps each port main.tf's load balancers target to the key of
// the overlay that must listen on it.
var porTargetKeys = map[string]string{
	"gateway_ports.https":     "SOVEREIGN_GATEWAY_HTTPS_PORT",
	"gateway_ports.http":      "SOVEREIGN_GATEWAY_HTTP_PORT",
	"console_listeners.https": "CONSOLE_GATEWAY_HTTPS_PORT",
	"console_listeners.http":  "CONSOLE_GATEWAY_HTTP_PORT",
}

var (
	porProxyPortLine     = regexp.MustCompile(`(?m)^\s*CILIUM_CLUSTERMESH_PROXY_PORT\s*[:=]`)
	porHostNetworkLine   = regexp.MustCompile(`(?m)^\s*gateway_host_network\s*=\s*(true|false)\s*$`)
	porGatewayPortsOpen  = regexp.MustCompile(`^\s*gateway_ports\s*=\s*\{\s*$`)
	porGatewayPortsEntry = regexp.MustCompile(`^\s*(\w+)\s*=\s*\{\s*port\s*=\s*(\d+)\b`)
	porBlockClose        = regexp.MustCompile(`^\s*\}\s*$`)
	porConsoleLine       = regexp.MustCompile(`^\s*console_listeners\s*=`)
	porConsoleEntry      = regexp.MustCompile(`\b(https|http)\s*=\s*\{\s*listen\s*=\s*\d+\s*,\s*target\s*=\s*(\d+)\s*\}`)
	porStubOff           = regexp.MustCompile(`DNSStubListener=no`)
	porResolverSlot      = regexp.MustCompile(`\bmachine_resolver\b`)
	porResolverEmpty     = regexp.MustCompile(`(?m)^\s*machine_resolver\s*=\s*""`)
)

// porPack is what a pack declares and what its overlay writes.
type porPack struct {
	name            string
	mode            string            // spec.network.loadBalancer.mode of profile.yaml
	hostNetwork     []bool            // every gateway_host_network of main.tf
	writesProxyPort bool              // a file of the pack writes CILIUM_CLUSTERMESH_PROXY_PORT
	targets         map[string]int    // the ports main.tf's load balancers target, by porTargetKeys name and gateway_ports.dns
	stubKept        []string          // each file of the pack that leaves a worker's resolver stub on
	data            map[string]string // data of the overlay's provider-variables
}

// porTargets reads the ports main.tf's load balancers target: each entry of
// the block gateway_ports (its port is the target group's) and each entry of
// the line console_listeners (its target is the target group's).
func porTargets(maintf string) map[string]int {
	out := map[string]int{}
	in := false
	for _, line := range strings.Split(maintf, "\n") {
		switch {
		case porGatewayPortsOpen.MatchString(line):
			in = true
		case in && porBlockClose.MatchString(line):
			in = false
		case in:
			if m := porGatewayPortsEntry.FindStringSubmatch(line); m != nil {
				n, _ := strconv.Atoi(m[2])
				out["gateway_ports."+m[1]] = n
			}
		case porConsoleLine.MatchString(line):
			for _, m := range porConsoleEntry.FindAllStringSubmatch(line, -1) {
				n, _ := strconv.Atoi(m[2])
				out["console_listeners."+m[1]] = n
			}
		}
	}
	return out
}

// porStubKept says why a file of a pack leaves a worker's systemd-resolved
// stub on, or "" when it does not.
func porStubKept(name string, b []byte) string {
	base := filepath.Base(name)
	switch {
	case strings.HasPrefix(base, "cloudinit-worker") && strings.HasSuffix(base, ".tftpl") && !porStubOff.Match(b) && !porResolverSlot.Match(b):
		return name + " neither switches the resolver stub off nor takes the step machine_resolver"
	case strings.HasSuffix(base, ".tf") && porResolverEmpty.Match(b):
		return name + ` hands the worker first boot machine_resolver ""`
	}
	return ""
}

// porProblems lists each key the pack relies on that its overlay does not
// write as the pack needs it.
func porProblems(p porPack) []string {
	var out []string
	hostPort := p.mode == porHostPort
	if len(p.hostNetwork) == 0 {
		out = append(out, fmt.Sprintf("%s: main.tf sets no gateway_host_network", p.name))
	}
	for _, hn := range p.hostNetwork {
		if hn != hostPort {
			out = append(out, fmt.Sprintf("%s: main.tf gateway_host_network = %t, the mode is %q", p.name, hn, p.mode))
		}
	}
	if hostPort {
		for _, k := range []string{"CILIUM_GATEWAY_HOSTNETWORK_ENABLED", "POWERDNS_DNSDIST_HOSTPORT"} {
			if v, ok := p.data[k]; !ok || v != "true" {
				out = append(out, fmt.Sprintf("%s: mode %q relies on %s \"true\", the overlay writes %q", p.name, p.mode, k, v))
			}
		}
		seen := map[int]string{}
		for _, k := range porGatewayPorts {
			v, ok := p.data[k]
			if !ok {
				out = append(out, fmt.Sprintf("%s: mode %q relies on %s, the overlay does not write it", p.name, p.mode, k))
				continue
			}
			n, err := strconv.Atoi(v)
			switch {
			case err != nil || n < 1 || n > 65535:
				out = append(out, fmt.Sprintf("%s: %s is %q, not a port", p.name, k, v))
				continue
			case n >= 30000 && n <= 32767:
				out = append(out, fmt.Sprintf("%s: %s is %d, in the node port range 30000-32767", p.name, k, n))
			}
			if other, dup := seen[n]; dup {
				out = append(out, fmt.Sprintf("%s: %s and %s are both %d on the host network of one node", p.name, other, k, n))
			}
			seen[n] = k
		}
	}
	if p.writesProxyPort {
		if v := p.data["CILIUM_CLUSTERMESH_PROXY_ENABLED"]; v != "true" {
			out = append(out, fmt.Sprintf("%s: the pack writes CILIUM_CLUSTERMESH_PROXY_PORT and relies on CILIUM_CLUSTERMESH_PROXY_ENABLED \"true\", the overlay writes %q", p.name, v))
		}
	}
	for _, target := range slices.Sorted(maps.Keys(p.targets)) {
		k, ok := porTargetKeys[target]
		v, written := p.data[k]
		if !ok || !written {
			continue // gateway_ports.dns has no key; a key not written is named above
		}
		if v != strconv.Itoa(p.targets[target]) {
			out = append(out, fmt.Sprintf("%s: main.tf's balancer targets %s %d, the overlay's %s is %q: nothing listens on the target", p.name, target, p.targets[target], k, v))
		}
	}
	if (hostPort || p.data["POWERDNS_DNSDIST_HOSTPORT"] == "true") && len(p.stubKept) > 0 {
		if v := p.data["POWERDNS_DNSDIST_EDGE_ONLY"]; v != "true" {
			out = append(out, fmt.Sprintf("%s: dnsdist holds host port 53 and %s, so it relies on POWERDNS_DNSDIST_EDGE_ONLY \"true\" (dnsdist off the workers), the overlay writes %q", p.name, strings.Join(p.stubKept, "; "), v))
		}
	}
	return out
}

// porRead reads what the pack declares and the data of its overlay.
func porRead(t *testing.T, name string) porPack {
	t.Helper()
	root := repoRoot(t)
	dir := filepath.Join(root, "infra", "providers", name)
	p := porPack{name: name}

	raw, err := os.ReadFile(filepath.Join(dir, "profile.yaml")) //nolint:gosec // a file of this repository
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	var profile any
	if err := yaml.Unmarshal(raw, &profile); err != nil {
		t.Fatalf("%s: profile.yaml: %v", name, err)
	}
	mode, ok := ftbDig(profile, "spec", "network", "loadBalancer", "mode").(string)
	if !ok || mode == "" {
		t.Fatalf("%s: profile.yaml has no spec.network.loadBalancer.mode", name)
	}
	p.mode = mode

	files, err := filepath.Glob(filepath.Join(dir, "*.tf"))
	if err != nil {
		t.Fatal(err)
	}
	tpl, err := filepath.Glob(filepath.Join(dir, "*.tftpl"))
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range append(files, tpl...) {
		b, err := os.ReadFile(f) //nolint:gosec // a file of this repository
		if err != nil {
			t.Fatal(err)
		}
		if porProxyPortLine.Match(b) {
			p.writesProxyPort = true
		}
		if filepath.Base(f) == "main.tf" {
			for _, m := range porHostNetworkLine.FindAllSubmatch(b, -1) {
				p.hostNetwork = append(p.hostNetwork, string(m[1]) == "true")
			}
			p.targets = porTargets(string(b))
		}
	}
	// Every worker first boot of the pack, the day-2 node pools' included.
	err = filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := os.ReadFile(path) //nolint:gosec // a file of this repository
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, path)
		if why := porStubKept(filepath.ToSlash(rel), b); why != "" {
			p.stubKept = append(p.stubKept, why)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	docs, err := ppFluxBuild(ppMem(t, ppRead(t)), "./"+ppProviders+"/"+name+"/variables", nil, types.LoadRestrictionsNone)
	if err != nil {
		t.Fatalf("%s: the overlay's variables do not build: %v", name, err)
	}
	var found []map[string]any
	for _, d := range docs {
		if d["kind"] == "ConfigMap" && ppGet(d, "metadata", "name") == "provider-variables" {
			found = append(found, d)
		}
	}
	if len(found) != 1 {
		t.Fatalf("%s: the overlay's variables build %d ConfigMaps provider-variables, want 1", name, len(found))
	}
	p.data = map[string]string{}
	if data, ok := found[0]["data"].(map[string]any); ok {
		for k, v := range data {
			s, ok := v.(string)
			if !ok {
				t.Errorf("%s: %s is %v, not a string", name, k, v)
			}
			p.data[k] = s
		}
	}
	return p
}

// TestProviderOverlayReliance: every overlay writes each key its pack
// relies on.
func TestProviderOverlayReliance(t *testing.T) {
	entries, err := os.ReadDir(filepath.Join(repoRoot(t), filepath.FromSlash(ppProviders)))
	if err != nil {
		t.Fatal(err)
	}
	var packs []string
	for _, e := range entries {
		if e.IsDir() {
			packs = append(packs, e.Name())
		}
	}
	if !slices.Contains(packs, "aws") || !slices.Contains(packs, "huawei") {
		t.Fatalf("the overlays are %v, want aws and huawei among them", packs)
	}
	for _, name := range packs {
		t.Run(name, func(t *testing.T) {
			p := porRead(t, name)
			// The AWS pack's balancers are read, or the port rule holds nothing.
			if want := []string{"console_listeners.http", "console_listeners.https", "gateway_ports.dns", "gateway_ports.http", "gateway_ports.https"}; name == "aws" && !slices.Equal(slices.Sorted(maps.Keys(p.targets)), want) {
				t.Fatalf("aws: main.tf's balancer targets read %v, want %v", p.targets, want)
			}
			for _, problem := range porProblems(p) {
				t.Error(problem)
			}
		})
	}
}

// TestProviderOverlayReliance_Detects: the rule names each key that is
// missing or wrong, and passes a pack that relies on none.
func TestProviderOverlayReliance_Detects(t *testing.T) {
	targets := map[string]int{"gateway_ports.https": 443, "gateway_ports.http": 80, "gateway_ports.dns": 53, "console_listeners.https": 8443, "console_listeners.http": 8080}
	stub := []string{`infra/providers/aws/main.tf hands the worker first boot machine_resolver ""`}
	aws := func(data map[string]string) porPack {
		return porPack{name: "aws", mode: porHostPort, hostNetwork: []bool{true}, writesProxyPort: true, targets: targets, stubKept: stub, data: data}
	}
	if got := porProblems(aws(maps.Clone(cld202AWSPack))); len(got) != 0 {
		t.Errorf("the AWS pack's keys: %v, want none", got)
	}
	// The overlay the audit found: data {}.
	if got := porProblems(aws(map[string]string{})); len(got) != 8 {
		t.Errorf("data {} on the AWS pack: %d problems %v, want 8", len(got), got)
	}
	// The eight keys the front door relies on; the pack's other key, the
	// cloud's API domain, is held by TestFirstBootToGitCLD202 and
	// TestProviderPack_AWSWritesTheCloudAPIDomain.
	for _, k := range []string{
		"CILIUM_CLUSTERMESH_PROXY_ENABLED", "POWERDNS_DNSDIST_HOSTPORT", "POWERDNS_DNSDIST_EDGE_ONLY", "CILIUM_GATEWAY_HOSTNETWORK_ENABLED",
		"CONSOLE_GATEWAY_HTTPS_PORT", "CONSOLE_GATEWAY_HTTP_PORT", "SOVEREIGN_GATEWAY_HTTPS_PORT", "SOVEREIGN_GATEWAY_HTTP_PORT",
	} {
		data := maps.Clone(cld202AWSPack)
		delete(data, k)
		if got := porProblems(aws(data)); len(got) == 0 {
			t.Errorf("without %s: no problem", k)
		}
	}
	for name, change := range map[string][2]string{
		"console https on 443": {"CONSOLE_GATEWAY_HTTPS_PORT", "443"},
		"a node port":          {"CONSOLE_GATEWAY_HTTPS_PORT", "31443"},
		"not a port":           {"SOVEREIGN_GATEWAY_HTTP_PORT", "http"},
		"gateway off the host": {"CILIUM_GATEWAY_HOSTNETWORK_ENABLED", "false"},
		"dnsdist off the host": {"POWERDNS_DNSDIST_HOSTPORT", "false"},
		"proxy off":            {"CILIUM_CLUSTERMESH_PROXY_ENABLED", "false"},
		"dnsdist on workers":   {"POWERDNS_DNSDIST_EDGE_ONLY", "false"},
		"https off the target": {"SOVEREIGN_GATEWAY_HTTPS_PORT", "8444"},
		"console http off it":  {"CONSOLE_GATEWAY_HTTP_PORT", "8081"},
	} {
		data := maps.Clone(cld202AWSPack)
		data[change[0]] = change[1]
		if got := porProblems(aws(data)); len(got) == 0 {
			t.Errorf("%s: no problem", name)
		}
	}
	mismatch := aws(maps.Clone(cld202AWSPack))
	mismatch.hostNetwork = []bool{true, false}
	if got := porProblems(mismatch); len(got) != 1 {
		t.Errorf("main.tf gateway_host_network false on a host-port pack: %v, want one problem", got)
	}
	proxyOnly := porPack{name: "x", mode: "controller", hostNetwork: []bool{false}, writesProxyPort: true, data: map[string]string{}}
	if got := porProblems(proxyOnly); len(got) != 1 {
		t.Errorf("a controller pack that writes the proxy port, data {}: %v, want one problem", got)
	}
	none := porPack{name: "x", mode: "controller", hostNetwork: []bool{false}, data: map[string]string{}}
	if got := porProblems(none); len(got) != 0 {
		t.Errorf("a controller pack without the proxy port, data {}: %v, want none", got)
	}
	// Workers that switch the stub off need no edge-only dnsdist.
	freed := aws(maps.Clone(cld202AWSPack))
	freed.stubKept = nil
	delete(freed.data, "POWERDNS_DNSDIST_EDGE_ONLY")
	if got := porProblems(freed); len(got) != 0 {
		t.Errorf("workers without the stub, dnsdist on every node: %v, want none", got)
	}
}

// TestProviderOverlayReliance_ReadsThePack: the readers find the balancers'
// target ports and each worker first boot that leaves the resolver stub on.
func TestProviderOverlayReliance_ReadsThePack(t *testing.T) {
	maintf := "locals {\n  gateway_ports = {\n    https = { port = 443, protocol = \"TCP\" }\n    dns   = { port = 53, protocol = \"TCP_UDP\" }\n  }\n" +
		"  console_listeners = { for name, p in { https = { listen = 443, target = 8443 }, http = { listen = 80, target = 8080 } } : name => p if local.on }\n}\n"
	want := map[string]int{"gateway_ports.https": 443, "gateway_ports.dns": 53, "console_listeners.https": 8443, "console_listeners.http": 8080}
	if got := porTargets(maintf); !maps.Equal(got, want) {
		t.Errorf("porTargets: %v, want %v", got, want)
	}
	for name, c := range map[string]struct {
		file, text string
		kept       bool
	}{
		"stub switched off":     {"p/cloudinit-worker.tftpl", "printf '[Resolve]\\nDNSStubListener=no\\n'", false},
		"step taken":            {"p/day2/nodepool/cloudinit-worker.tftpl", "%{ if machine_resolver != \"\" }", false},
		"neither":               {"p/day2/nodepool/cloudinit-worker.tftpl", "runcmd:\n  - k3s agent", true},
		"empty step handed":     {"p/main.tf", "    machine_resolver     = \"\"\n", true},
		"step handed":           {"p/main.tf", "    machine_resolver     = local.machine_resolver_step\n", false},
		"control-plane, no cue": {"p/cloudinit-control-plane.tftpl", "runcmd: []", false},
	} {
		if got := porStubKept(c.file, []byte(c.text)) != ""; got != c.kept {
			t.Errorf("%s: stub kept %t, want %t", name, got, c.kept)
		}
	}
}

// The same audit found the AWS overlay applying the ConfigMap
// pack-substitutes, whose keys (the cloud's API domain among them) no
// Kustomization substituted from: the chargeback slot read an empty domain.
// A ConfigMap of an overlay or of its variables folder reaches the kit only
// as a substitute source of a Flux Kustomization (spec.postBuild.
// substituteFrom) or as a values source of a HelmRelease (spec.valuesFrom).

// porReaders are the ConfigMaps something reads keys from, by name, each with
// the objects that read it, from the documents of every file of the tree.
func porReaders(files map[string][]map[string]any) map[string][]string {
	readers := map[string][]string{}
	for file, docs := range files {
		for _, d := range docs {
			var refs any
			switch d["kind"] {
			case "Kustomization":
				refs = ppGet(d, "spec", "postBuild", "substituteFrom")
			case "HelmRelease":
				refs = ppGet(d, "spec", "valuesFrom")
			}
			list, _ := refs.([]any)
			for _, r := range list {
				ref, _ := r.(map[string]any)
				if name, _ := ref["name"].(string); ref["kind"] == "ConfigMap" && name != "" {
					readers[name] = append(readers[name], fmt.Sprintf("%v %v (%s)", d["kind"], ppGet(d, "metadata", "name"), file))
				}
			}
		}
	}
	return readers
}

// porUnread names each ConfigMap with keys that nothing reads. A document of
// ppOutsideKit is read by the release of its Blueprint, which the
// sovereign-admin installs from the catalogue; the CLD-144 test of that
// document holds the Blueprint and the keys its chart declares.
func porUnread(pack string, docs []map[string]any, readers map[string][]string) []string {
	var out []string
	for _, d := range docs {
		data, _ := d["data"].(map[string]any)
		name, _ := ppGet(d, "metadata", "name").(string)
		if d["kind"] != "ConfigMap" || len(data) == 0 || len(readers[name]) > 0 || ppOutsideKit[name] != "" {
			continue
		}
		out = append(out, fmt.Sprintf("the overlay %s applies the ConfigMap %v/%s, which no Kustomization substitutes from and no HelmRelease takes values from: its keys %v reach nothing", pack, ppGet(d, "metadata", "namespace"), name, slices.Sorted(maps.Keys(data))))
	}
	return out
}

// TestProviderOverlayConfigMapsHaveAReader: every ConfigMap an overlay or its
// variables folder applies is read by a Kustomization or a HelmRelease.
func TestProviderOverlayConfigMapsHaveAReader(t *testing.T) {
	tree := ppRead(t)
	files := map[string][]map[string]any{}
	for name := range tree {
		if filepath.Ext(name) != ".yaml" {
			continue
		}
		if docs, err := ppReadDocs(tree, name); err == nil {
			files[name] = docs
		}
	}
	readers := porReaders(files)
	if len(readers["provider-variables"]) == 0 {
		t.Fatalf("no Kustomization substitutes from provider-variables among the %d files read: the readers are not found", len(files))
	}
	entries, err := os.ReadDir(filepath.Join(repoRoot(t), filepath.FromSlash(ppProviders)))
	if err != nil {
		t.Fatal(err)
	}
	_, components := ppPackSpec(t)
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		pack := e.Name()
		for dir, comps := range map[string][]string{
			"./" + ppProviders + "/" + pack:                components,
			"./" + ppProviders + "/" + pack + "/variables": nil,
		} {
			docs, err := ppFluxBuild(ppMem(t, tree), dir, comps, types.LoadRestrictionsNone)
			if err != nil {
				t.Errorf("%s does not build: %v", dir, err)
				continue
			}
			for _, problem := range porUnread(pack, docs, readers) {
				t.Error(problem)
			}
		}
	}
}

// TestProviderOverlayConfigMapsHaveAReader_Detects: the rule names a
// ConfigMap nothing reads, and passes one a Kustomization or a HelmRelease
// reads.
func TestProviderOverlayConfigMapsHaveAReader_Detects(t *testing.T) {
	cm := func(name string, data map[string]any) map[string]any {
		return map[string]any{"kind": "ConfigMap", "metadata": map[string]any{"name": name, "namespace": "flux-system"}, "data": data}
	}
	keys := map[string]any{"CLOUD_API_DOMAIN": "amazonaws.com"}
	readers := porReaders(map[string][]map[string]any{
		"root/bootstrap-kit.yaml": {{
			"kind": "Kustomization", "metadata": map[string]any{"name": "bootstrap-kit"},
			"spec": map[string]any{"postBuild": map[string]any{"substituteFrom": []any{
				map[string]any{"kind": "ConfigMap", "name": "provider-variables"},
				map[string]any{"kind": "Secret", "name": "pack-substitutes"},
			}}},
		}},
		"kit/slot.yaml": {{
			"kind": "HelmRelease", "metadata": map[string]any{"name": "bp-x"},
			"spec": map[string]any{"valuesFrom": []any{map[string]any{"kind": "ConfigMap", "name": "provider-values-bp-x"}}},
		}},
	})
	// The overlay the audit found: a Secret of the same name is not the ConfigMap.
	if got := porUnread("aws", []map[string]any{cm("pack-substitutes", keys)}, readers); len(got) != 1 {
		t.Errorf("pack-substitutes read by nothing: %v, want one problem", got)
	}
	if got := porUnread("aws", []map[string]any{cm("provider-variables", keys), cm("provider-values-bp-x", keys), cm("empty", map[string]any{})}, readers); len(got) != 0 {
		t.Errorf("ConfigMaps a Kustomization and a HelmRelease read, and one without keys: %v, want none", got)
	}
}
