package bootstrapkit

// Where dnsdist runs on the AWS pack, rendered from the overlay's keys. An
// audit of 22 December found the AWS overlay putting dnsdist on host port 53
// (POWERDNS_DNSDIST_HOSTPORT "true") without POWERDNS_DNSDIST_EDGE_ONLY: the
// chart then makes dnsdist a DaemonSet that tolerates every taint and selects
// no node, so it holds host port 53 on every worker as well, and the AWS
// worker first boot leaves the systemd-resolved stub on (machine_resolver "").
// Cilium's host-namespace socket balancer then hands the worker's own lookups
// (containerd's image pulls among them) to the Sovereign's authoritative
// server (NET-185).
//
// The slot 11-powerdns is substituted, as Flux does, from the overlay's
// provider-variables (built by porRead) and then the sovereign-variables of
// the AWS first-boot testdata (a later source wins), and the chart of the tree
// renders the HelmRelease's values. dnsdist must select only the node role
// the AWS first boot puts on the control-plane machine (node_roles of main.tf,
// labelled by firstboot's nodeRoleLabel), the one target of the balancer's dns
// listener, on the port that listener targets.

import (
	"bytes"
	"errors"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"testing"

	"gopkg.in/yaml.v3"
)

const (
	adeSlot          = "clusters/_template/bootstrap-kit/11-powerdns.yaml"
	adeFirstBootData = "core/cmd/sovereign-ops/internal/firstboot/testdata/aws-2-primary/flux-bootstrap.yaml"
	adeDerive        = "core/cmd/sovereign-ops/internal/firstboot/derive.go"
)

var (
	adeRoleLabel = regexp.MustCompile(`(?m)^const nodeRoleLabel = "([^"]+)"`)
	adeEdgeRole  = regexp.MustCompile(`(?m)^\s*node_roles\s*=\s*\[[^\]]*"edge"`)
)

// adeDocs decodes every YAML document of b.
func adeDocs(t *testing.T, what string, b []byte) []map[string]any {
	t.Helper()
	var out []map[string]any
	dec := yaml.NewDecoder(bytes.NewReader(b))
	for {
		var d map[string]any
		err := dec.Decode(&d)
		if errors.Is(err, io.EOF) {
			return out
		}
		if err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		if d != nil {
			out = append(out, d)
		}
	}
}

// adeRead returns a file of the tree, named by its slash path from root.
func adeRead(t *testing.T, root, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(name))) //nolint:gosec // a file of this repository
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// adeSovereignVariables is the data of the ConfigMap sovereign-variables the
// AWS first boot writes for a primary region.
func adeSovereignVariables(t *testing.T, root string) map[string]string {
	t.Helper()
	for _, d := range adeDocs(t, adeFirstBootData, adeRead(t, root, adeFirstBootData)) {
		if d["kind"] != "ConfigMap" || ppGet(d, "metadata", "name") != "sovereign-variables" {
			continue
		}
		out := map[string]string{}
		data, _ := d["data"].(map[string]any)
		for k, v := range data {
			s, _ := v.(string)
			out[k] = s
		}
		return out
	}
	t.Fatalf("%s has no ConfigMap sovereign-variables", adeFirstBootData)
	return nil
}

// adeRender renders templates/dnsdist.yaml of bp-powerdns with the slot
// substituted from vars, and returns the dnsdist workload.
func adeRender(t *testing.T, root, helmBin string, vars map[string]string) map[string]any {
	t.Helper()
	var values any
	for _, d := range adeDocs(t, adeSlot, []byte(pgwSubstitute(string(adeRead(t, root, adeSlot)), vars))) {
		if d["kind"] == "HelmRelease" {
			values = ppGet(d, "spec", "values")
		}
	}
	if values == nil {
		t.Fatalf("%s: no HelmRelease with values", adeSlot)
	}
	raw, err := yaml.Marshal(values)
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(t.TempDir(), "values.yaml")
	if err := os.WriteFile(file, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	chart := filepath.Join(root, "platform", "powerdns", "chart")
	ftbChartDeps(t, helmBin, chart)
	out, err := exec.Command(helmBin, "template", "bp-powerdns", chart, "--namespace", "powerdns", "-f", file, "--show-only", "templates/dnsdist.yaml").CombinedOutput() //nolint:gosec // G204: the helm of the test, the chart of the tree
	if err != nil {
		t.Fatalf("helm template of bp-powerdns: %v\n%s", err, out)
	}
	for _, d := range adeDocs(t, "the render of templates/dnsdist.yaml", out) {
		if d["kind"] == "DaemonSet" || d["kind"] == "Deployment" {
			return d
		}
	}
	t.Fatalf("templates/dnsdist.yaml renders no workload:\n%s", out)
	return nil
}

// adeSelector is the nodeSelector of a workload.
func adeSelector(w map[string]any) map[string]any {
	sel, _ := ftbDig(w, "spec", "template", "spec", "nodeSelector").(map[string]any)
	return sel
}

// adeHostPorts lists every hostPort of the workload's containers.
func adeHostPorts(w map[string]any) []int {
	var out []int
	containers, _ := ftbDig(w, "spec", "template", "spec", "containers").([]any)
	for _, c := range containers {
		ports, _ := ftbDig(c, "ports").([]any)
		for _, p := range ports {
			if n, ok := ftbDig(p, "hostPort").(int); ok {
				out = append(out, n)
			}
		}
	}
	return out
}

// TestAWSOverlayPlacesDnsdistOnTheEdgeNodeOnly: with the AWS overlay's keys,
// dnsdist holds the dns listener's target port on the edge node, the AWS
// control plane, and on no other node.
func TestAWSOverlayPlacesDnsdistOnTheEdgeNodeOnly(t *testing.T) {
	helmBin := sov153Helm(t)
	root := repoRoot(t)

	m := adeRoleLabel.FindSubmatch(adeRead(t, root, adeDerive))
	if m == nil {
		t.Fatalf("%s declares no nodeRoleLabel", adeDerive)
	}
	label := string(m[1])
	if !adeEdgeRole.Match(adeRead(t, root, "infra/providers/aws/main.tf")) {
		t.Fatal(`infra/providers/aws/main.tf gives the control-plane machine no node_roles with "edge": no node carries the role dnsdist selects`)
	}

	p := porRead(t, "aws")
	dns := p.targets["gateway_ports.dns"]
	if dns == 0 {
		t.Fatalf("infra/providers/aws/main.tf: no gateway_ports dns target read from %v", p.targets)
	}
	vars := maps.Clone(p.data)
	maps.Copy(vars, adeSovereignVariables(t, root))

	w := adeRender(t, root, helmBin, vars)
	if w["kind"] != "DaemonSet" {
		t.Fatalf("dnsdist renders as a %v, want the DaemonSet of host-port mode (POWERDNS_DNSDIST_HOSTPORT %q)", w["kind"], vars["POWERDNS_DNSDIST_HOSTPORT"])
	}
	if sel := adeSelector(w); len(sel) != 1 || sel[label] != "edge" {
		t.Errorf("dnsdist selects the nodes %v, want only %s: edge (the AWS control plane, the one target of the dns listener); without it dnsdist holds host port 53 on every worker", sel, label)
	}
	ports := adeHostPorts(w)
	if len(ports) == 0 {
		t.Errorf("dnsdist holds no host port; the dns listener targets %d", dns)
	}
	for _, n := range ports {
		if n != dns {
			t.Errorf("dnsdist holds host port %d, the dns listener targets %d", n, dns)
		}
	}

	// The render hangs on the key: without it, dnsdist selects no node.
	delete(vars, "POWERDNS_DNSDIST_EDGE_ONLY")
	if sel := adeSelector(adeRender(t, root, helmBin, vars)); len(sel) != 0 {
		t.Errorf("without POWERDNS_DNSDIST_EDGE_ONLY dnsdist selects %v, want no selector: the case above does not hold the key", sel)
	}
}
