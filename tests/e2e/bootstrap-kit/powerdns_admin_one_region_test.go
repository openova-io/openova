// The name servers' admin page (bp-powerdns-admin, slot 11a) runs in one
// region, beside its writable database. In the other region its release is
// suspended, and that region's sign-on gate reaches the page over ClusterMesh:
// slot 11a publishes the Service, slot 13e renders the stub of the same name.
//
// Before, the release ran in both regions. The page reads its settings from
// the database on every request, the writable database is in the other region,
// "/" outlasted the probes and the release never became ready.
package bootstrapkit

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// pdaSubstitute resolves ${NAME}, ${NAME:=default} and ${NAME:-default} of one
// value, the forms the kit uses, with the values of one region.
func pdaSubstitute(v any, vars map[string]string) string {
	s, _ := v.(string)
	return regexp.MustCompile(`\$\{([A-Z0-9_]+)(?::[=-]([^}]*))?\}`).ReplaceAllStringFunc(s, func(m string) string {
		g := regexp.MustCompile(`\$\{([A-Z0-9_]+)(?::[=-]([^}]*))?\}`).FindStringSubmatch(m)
		if got, ok := vars[g[1]]; ok {
			return got
		}
		return g[2]
	})
}

func TestBootstrapKit_PowerdnsAdminRunsInOneRegion(t *testing.T) {
	root := repoRoot(t)
	page := cbLoadHR(t, root, "11a-bp-powerdns-admin.yaml", "bp-powerdns-admin")
	edge := cbLoadHR(t, root, "13e-bp-catalyst-secondary-edge-routes.yaml", "bp-catalyst-secondary-edge")

	for _, c := range []struct {
		region                      string
		vars                        map[string]string
		pageSuspended, edgeSuspends string
	}{
		{"second region", map[string]string{"SECONDARY_HR_SUSPEND": "true", "SECONDARY_EDGE_SUSPEND": "false", "SOVEREIGN_ENABLE_HOT_STANDBY": "true"}, "true", "false"},
		{"primary region", map[string]string{"SECONDARY_HR_SUSPEND": "false", "SECONDARY_EDGE_SUSPEND": "true", "SOVEREIGN_ENABLE_HOT_STANDBY": "true"}, "false", "true"},
		{"single region", map[string]string{}, "false", "true"},
	} {
		if got := pdaSubstitute(cbDig(page, "spec", "suspend"), c.vars); got != c.pageSuspended {
			t.Errorf("%s: slot 11a spec.suspend = %q, want %q", c.region, got, c.pageSuspended)
		}
		if got := pdaSubstitute(cbDig(edge, "spec", "suspend"), c.vars); got != c.edgeSuspends {
			t.Errorf("%s: slot 13e spec.suspend = %q, want %q", c.region, got, c.edgeSuspends)
		}
	}
	if got := cbDig(edge, "spec", "values", "services", "powerdnsAdmin", "enabled"); got != true {
		t.Errorf("slot 13e services.powerdnsAdmin.enabled = %v, want true: the gate of the second region would find no such Service", got)
	}
	publish := cbDig(page, "spec", "values", "multiRegion", "enabled")
	if got := pdaSubstitute(publish, map[string]string{"SOVEREIGN_ENABLE_HOT_STANDBY": "true"}); got != "true" {
		t.Errorf("two regions: slot 11a multiRegion.enabled = %q, want true: the stub would have no backend", got)
	}
	if got := pdaSubstitute(publish, nil); got != "false" {
		t.Errorf("single region: slot 11a multiRegion.enabled = %q, want false", got)
	}

	// A suspended release is never Ready: nothing in the kit may wait for it.
	slots, err := filepath.Glob(filepath.Join(root, "clusters", "_template", "bootstrap-kit", "*.yaml"))
	if err != nil || len(slots) == 0 {
		t.Fatalf("no kit slots found: %v", err)
	}
	for _, slot := range slots {
		raw, err := os.ReadFile(slot) //nolint:gosec // a slot file of this repository
		if err != nil {
			t.Fatal(err)
		}
		dec := yaml.NewDecoder(strings.NewReader(string(raw)))
		for {
			var doc map[string]any
			if err := dec.Decode(&doc); err != nil {
				break
			}
			deps, _ := cbDig(doc, "spec", "dependsOn").([]any)
			for _, d := range deps {
				if cbDig(d, "name") == "bp-powerdns-admin" {
					t.Errorf("%s depends on bp-powerdns-admin, which is suspended in the second region", filepath.Base(slot))
				}
			}
		}
	}

	// The gate's upstream is the name both chart legs must meet.
	const svcName, svcNamespace = "powerdns-admin-bp-powerdns-admin", "powerdns-admin"
	gate := cbLoadHR(t, root, "13c-bp-oidc-gate.yaml", "bp-oidc-gate")
	upstream := ""
	instances, _ := cbDig(gate, "spec", "values", "instances").([]any)
	for _, i := range instances {
		if cbDig(i, "name") == "powerdns-admin" {
			upstream, _ = cbDig(i, "upstream").(string)
		}
	}
	if want := "http://" + svcName + "." + svcNamespace + ".svc.cluster.local:80"; upstream != want {
		t.Fatalf("slot 13c powerdns-admin upstream = %q, want %q", upstream, want)
	}

	helmBin := os.Getenv("HELM_BIN")
	if helmBin == "" {
		helmBin = "helm"
	}
	if _, err := exec.LookPath(helmBin); err != nil {
		t.Skipf("helm not on PATH (%v): the slot checks above still ran", err)
	}
	edgeDir := filepath.Join(root, "platform", "catalyst-edge-routes", "chart")
	pageDir := filepath.Join(root, "platform", "powerdns-admin", "chart")
	ensureChartDeps(t, helmBin, edgeDir)
	ensureChartDeps(t, helmBin, pageDir)

	stub := cbFind(cbRender(t, helmBin, edgeDir, "catalyst-secondary-edge", ".", "-n", "catalyst-system",
		"--set", "ingress.gateway.enabled=true", "--set", "services.powerdnsAdmin.enabled=true"), "Service", svcNamespace, svcName)
	if stub == nil {
		t.Fatalf("edge render: no Service %s/%s", svcNamespace, svcName)
	}
	if cbFind(cbRender(t, helmBin, edgeDir, "catalyst-secondary-edge", ".", "-n", "catalyst-system"), "Service", svcNamespace, svcName) != nil {
		t.Error("edge default render carries the stub")
	}
	real := cbFind(cbRender(t, helmBin, pageDir, "powerdns-admin", ".", "-n", svcNamespace,
		"--set", "gateway.enabled=false", "--set", "multiRegion.enabled=true"), "Service", svcNamespace, svcName)
	if real == nil {
		t.Fatalf("page render: no Service %s/%s", svcNamespace, svcName)
	}
	for _, a := range []string{"service.cilium.io/global", "service.cilium.io/shared"} {
		for side, svc := range map[string]map[string]any{"stub": stub, "page": real} {
			if got := cbDig(svc, "metadata", "annotations", a); got != "true" {
				t.Errorf("%s Service annotation %s = %v, want \"true\"", side, a, got)
			}
		}
	}
	for _, field := range []string{"type", "selector", "ports"} {
		if a, b := yamlText(t, cbDig(real, "spec", field)), yamlText(t, cbDig(stub, "spec", field)); a != b {
			t.Errorf("spec.%s differs: page %s stub %s", field, a, b)
		}
	}
	single := cbFind(cbRender(t, helmBin, pageDir, "powerdns-admin", ".", "-n", svcNamespace, "--set", "gateway.enabled=false"), "Service", svcNamespace, svcName)
	if single == nil || cbDig(single, "metadata", "annotations", "service.cilium.io/global") != nil {
		t.Error("page default render publishes the Service to ClusterMesh")
	}

	// Who may call the page: its own gate, of either region, and no other pod.
	polDir := filepath.Join(root, "platform", "network-policies", "chart")
	ensureChartDeps(t, helmBin, polDir)
	policy := cbFind(cbRender(t, helmBin, polDir, "network-policies", ".", "-n", "catalyst-system", "--skip-tests",
		"--set", "enforcedNamespaces={"+svcNamespace+"}"), "CiliumClusterwideNetworkPolicy", "", "allow-"+svcNamespace)
	if policy == nil {
		t.Fatalf("policy render: no CiliumClusterwideNetworkPolicy allow-%s", svcNamespace)
	}
	pdaOnlyItsGateCalls(t, policy, svcNamespace)
}

// pdaOnlyItsGateCalls holds every ingress rule of the page's policy that admits
// port 80 to one of three sources: the page's own namespace, the kubelet
// (entity host) and, exactly once, the page's own gate in any cluster of the
// mesh.
func pdaOnlyItsGateCalls(t *testing.T, policy map[string]any, ns string) {
	t.Helper()
	const gate = "fromEndpoints:\n    - matchExpressions:\n        - key: io.cilium.k8s.policy.cluster\n          operator: Exists\n" +
		"      matchLabels:\n        catalyst.openova.io/component: oidc-gate-powerdns-admin\n        io.kubernetes.pod.namespace: oidc-gate"
	const kubelet = "fromEntities:\n    - host"
	own := "fromEndpoints:\n    - matchLabels:\n        io.kubernetes.pod.namespace: " + ns

	specs, _ := policy["specs"].([]any)
	gates := 0
	for _, spec := range append([]any{policy["spec"]}, specs...) {
		rules, _ := cbDig(spec, "ingress").([]any)
		for _, r := range rules {
			rule, _ := r.(map[string]any)
			source := map[string]any{}
			for k, v := range rule {
				if k != "toPorts" {
					source[k] = v
				}
			}
			if !pdaAdmitsPort80(rule) {
				continue
			}
			switch got := strings.TrimSpace(yamlText(t, source)); got {
			case gate:
				gates++
			case kubelet, own:
			default:
				t.Errorf("the policy of %s admits another caller than the page's own gate on port 80:\n%s", ns, got)
			}
		}
	}
	if gates != 1 {
		t.Errorf("the policy of %s admits the page's own gate on port 80 in %d rules, want 1", ns, gates)
	}
}

// pdaAdmitsPort80 reads a rule as Cilium does: without toPorts, or with an
// entry that names no port, it admits every port. A port that is not a plain
// number other than 80, or that opens a range, counts as admitting it.
func pdaAdmitsPort80(rule map[string]any) bool {
	entries, _ := rule["toPorts"].([]any)
	if len(entries) == 0 {
		return true
	}
	for _, e := range entries {
		ports, _ := cbDig(e, "ports").([]any)
		if len(ports) == 0 {
			return true
		}
		for _, p := range ports {
			port, _ := cbDig(p, "port").(string)
			if port == "80" || !regexp.MustCompile(`^[1-9][0-9]*$`).MatchString(port) || cbDig(p, "endPort") != nil {
				return true
			}
		}
	}
	return false
}
