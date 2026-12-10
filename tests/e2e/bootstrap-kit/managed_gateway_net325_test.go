package bootstrapkit

// NET-325: the public entry of a managed cluster of class cce-standard-vpc
// (ADR-0037 MC7). The provider pack's load balancer
// (infra/providers/huawei/managed_cluster.tf, tested by
// infra/providers/huawei/tests/managed_cluster.tftest.hcl) has TCP listeners
// on 443 and 80 whose members are the nodes of the pools labelled
// catalyst.openova.io/node-role=edge, at host ports 443 and 80. These tests
// hold the cluster's side of it:
//
//	TestManagedGateway_ListensOnTheEdgeHostPortsWithNoNodePort
//	  platform/cilium/chart rendered with the class's values binds the Gateway
//	  API listeners in the host network of the edge nodes only, keeps the Envoy
//	  capabilities the bind needs, and renders no Service of type NodePort or
//	  LoadBalancer and no node port; the class's folder adds no Service.
//	TestManagedGateway_SelectsThePacksEdgeLabel
//	  the label the listeners select is the label whose pools the pack's load
//	  balancer takes as members.
//
// Each test also proves on a changed input that it can fail. The helpers mc*
// are those of managed_cilium_net324_test.go.

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"
)

const (
	mgLabelKey   = "catalyst.openova.io/node-role"
	mgLabelValue = "edge"
	mgPack       = "infra/providers/huawei/managed_cluster.tf"
	mgPackVars   = "infra/providers/huawei/variables.tf"
)

// mgNodePortProblems names every Service of type NodePort or LoadBalancer and
// every node port other than 0 in a list of objects. A managed cluster hands no
// Service of type LoadBalancer to the service's own load-balancer controller,
// which allocates node ports (ADR-0037 MC7).
func mgNodePortProblems(docs []map[string]any) []string {
	var p []string
	var walk func(id, at string, v any)
	walk = func(id, at string, v any) {
		switch x := v.(type) {
		case map[string]any:
			for k, e := range x {
				if k == "nodePort" && fmt.Sprint(e) != "0" {
					p = append(p, fmt.Sprintf("%s: %s.nodePort is %v", id, at, e))
				}
				walk(id, at+"."+k, e)
			}
		case []any:
			for i, e := range x {
				walk(id, fmt.Sprintf("%s[%d]", at, i), e)
			}
		}
	}
	for _, d := range docs {
		id := mcID(d)
		if d["kind"] == "Service" {
			if ty, _ := mcGet(d, "spec.type"); ty == "NodePort" || ty == "LoadBalancer" {
				p = append(p, fmt.Sprintf("%s is of type %v", id, ty))
			}
		}
		walk(id, "", d)
	}
	return p
}

// mgListenerProblems names what is missing for the Gateway API listeners to
// bind host ports 443 and 80 on the edge nodes only.
func mgListenerProblems(t *testing.T, docs []map[string]any) []string {
	t.Helper()
	var p []string
	cfg, _ := mcGet(mcFind(t, docs, "ConfigMap kube-system/cilium-config"), "data")
	c, _ := cfg.(map[string]any)
	for k, want := range map[string]string{
		"enable-gateway-api":                        "true",
		"gateway-api-hostnetwork-enabled":           "true",
		"gateway-api-hostnetwork-nodelabelselector": mgLabelKey + "=" + mgLabelValue,
	} {
		if c[k] != want {
			p = append(p, fmt.Sprintf("cilium-config %s is %v, want %q", k, c[k], want))
		}
	}
	envoy := mcFind(t, docs, "DaemonSet kube-system/cilium-envoy")
	if h, _ := mcGet(envoy, "spec.template.spec.hostNetwork"); h != true {
		p = append(p, fmt.Sprintf("cilium-envoy runs outside the host network: %v", h))
	}
	cs, _ := mcGet(envoy, "spec.template.spec.containers")
	bind, keep := false, false
	for _, ci := range cs.([]any) {
		cm := ci.(map[string]any)
		add, _ := mcGet(cm, "securityContext.capabilities.add")
		bind = bind || strings.Contains(fmt.Sprint(add), "NET_BIND_SERVICE")
		keep = keep || strings.Contains(fmt.Sprint(cm["args"]), "--keep-cap-net-bind-service")
	}
	if !bind || !keep {
		p = append(p, fmt.Sprintf("cilium-envoy cannot bind ports below 1024: NET_BIND_SERVICE added %v, kept %v", bind, keep))
	}
	return p
}

func TestManagedGateway_ListensOnTheEdgeHostPortsWithNoNodePort(t *testing.T) {
	root := repoRoot(t)
	helmBin := os.Getenv("HELM_BIN")
	if helmBin == "" {
		helmBin = "helm"
	}
	if _, err := exec.LookPath(helmBin); err != nil {
		t.Fatalf("helm not on PATH (%v): the chart cannot be rendered", err)
	}
	chart := filepath.Join(t.TempDir(), "chart")
	cp := exec.Command("cp", "-r", filepath.Join(root, mcChart), chart) //nolint:gosec // the chart of the repository into the test's folder
	if out, err := cp.CombinedOutput(); err != nil {
		t.Fatalf("copy the chart: %v %s", err, out)
	}
	for _, d := range []string{"charts", "tests"} {
		if err := os.RemoveAll(filepath.Join(chart, d)); err != nil {
			t.Fatal(err)
		}
	}
	dep := exec.Command("bash", filepath.Join(root, "scripts", "helm-dep.sh"), "build", chart) //nolint:gosec // the repository's dependency script on the test's copy
	dep.Env = append(os.Environ(), "HELM_BIN="+helmBin)
	if out, err := dep.CombinedOutput(); err != nil {
		t.Fatalf("scripts/helm-dep.sh build: %v\n%s", err, out)
	}
	vars := map[string]string{
		"CILIUM_NATIVE_ROUTING_CIDR": mcRange,
		"CILIUM_K8S_SERVICE_HOST":    mcAPI,
		"SOVEREIGN_FQDN":             "mc.example.test",
		"CLUSTER_MESH_NAME":          "mc1",
	}
	folder := mcBuildText(t, filepath.Join(root, mcDir))
	md := mcRender(t, helmBin, chart, mcValues(t, folder, vars))
	if p := mgListenerProblems(t, md); len(p) > 0 {
		t.Errorf("the class's gateway:\n  %s", strings.Join(p, "\n  "))
	}
	if p := mgNodePortProblems(md); len(p) > 0 {
		t.Errorf("the chart rendered with the class's values:\n  %s", strings.Join(p, "\n  "))
	}
	for _, d := range mcDocs(t, folder) {
		if d["kind"] == "Service" {
			t.Errorf("the class's folder adds %s", mcID(d))
		}
	}

	// The listener check can fail: the reference slot's values, with the host
	// network off, open no listener (they select the edge nodes, NET-182).
	slot, err := os.ReadFile(filepath.Join(root, mcSlot)) //nolint:gosec // a file of the repository, named by the test
	if err != nil {
		t.Fatal(err)
	}
	if p := mgListenerProblems(t, mcRender(t, helmBin, chart, mcValues(t, slot, vars))); len(p) != 1 || !strings.Contains(p[0], "gateway-api-hostnetwork-enabled") {
		t.Errorf("the slot's values (host network off) give the listener problems %q, want one: gateway-api-hostnetwork-enabled", p)
	}
	// The node-port check can fail: one problem for each Service added to the
	// render, a node port in a ClusterIP Service included.
	for _, c := range []struct {
		name string
		spec map[string]any
	}{
		{"type NodePort", map[string]any{"type": "NodePort"}},
		{"type LoadBalancer, no node port allocated", map[string]any{"type": "LoadBalancer", "allocateLoadBalancerNodePorts": false, "ports": []any{map[string]any{"port": 443, "nodePort": 0}}}},
		{"a node port", map[string]any{"type": "ClusterIP", "ports": []any{map[string]any{"port": 443, "nodePort": 30443}}}},
	} {
		svc := map[string]any{"apiVersion": "v1", "kind": "Service", "metadata": map[string]any{"name": "probe", "namespace": "kube-system"}, "spec": c.spec}
		if p := mgNodePortProblems(append(append([]map[string]any{}, md...), svc)); len(p) != 1 {
			t.Errorf("with a Service of %s added the check finds %q, want one problem", c.name, p)
		}
	}
}

// mgPackLabel reads the edge label of the pack's load balancer from the text of
// managed_cluster.tf, and the label its variable validation asks for.
func mgPackLabel(tf, vars string) (key, value, validated string) {
	if m := regexp.MustCompile(`(?m)^\s*managed_edge_label_key\s*=\s*"([^"]*)"`).FindStringSubmatch(tf); m != nil {
		key = m[1]
	}
	if m := regexp.MustCompile(`(?m)^\s*managed_edge_label_value\s*=\s*"([^"]*)"`).FindStringSubmatch(tf); m != nil {
		value = m[1]
	}
	if m := regexp.MustCompile(`lookup\(p\.labels, "([^"]*)", ""\) == "([^"]*)"`).FindStringSubmatch(vars); m != nil {
		validated = m[1] + "=" + m[2]
	}
	return key, value, validated
}

func TestManagedGateway_SelectsThePacksEdgeLabel(t *testing.T) {
	root := repoRoot(t)
	read := func(rel string) string {
		b, err := os.ReadFile(filepath.Join(root, rel)) //nolint:gosec // a file of the repository, named by the test
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	managed, _ := mcReleases(t)
	sel, _ := mcGet(managed, "spec.values.cilium.gatewayAPI.hostNetwork.nodes.matchLabels")
	want := map[string]any{mgLabelKey: mgLabelValue}
	if !reflect.DeepEqual(sel, want) {
		t.Errorf("the class's listeners select %v, want %v", sel, want)
	}
	check := func(tf, vars string) []string {
		var p []string
		k, v, val := mgPackLabel(tf, vars)
		if k+"="+v != mgLabelKey+"="+mgLabelValue {
			p = append(p, fmt.Sprintf("the pack's load balancer takes the pools labelled %q", k+"="+v))
		}
		if val != mgLabelKey+"="+mgLabelValue {
			p = append(p, fmt.Sprintf("the pack's validation asks for a pool labelled %q", val))
		}
		return p
	}
	tf, vars := read(mgPack), read(mgPackVars)
	if p := check(tf, vars); len(p) > 0 {
		t.Errorf("the pack and the class's listeners name another edge label:\n  %s", strings.Join(p, "\n  "))
	}
	// The check can fail: another value in each of the two files.
	other := strings.Replace(tf, `managed_edge_label_value = "edge"`, `managed_edge_label_value = "gateway"`, 1)
	if other == tf || len(check(other, vars)) != 1 {
		t.Errorf("with another label value in the load balancer's pools the check finds %q, want one problem", check(other, vars))
	}
	otherVars := strings.Replace(vars, `"catalyst.openova.io/node-role", "") == "edge"`, `"catalyst.openova.io/node-role", "") == "gateway"`, 1)
	if otherVars == vars || len(check(tf, otherVars)) != 1 {
		t.Errorf("with another label value in the validation the check finds %q, want one problem", check(tf, otherVars))
	}
}
