package main

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"strings"
	"testing"
	"time"

	rbacv1 "k8s.io/api/rbac/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	k8stesting "k8s.io/client-go/testing"
	"sigs.k8s.io/yaml"
)

// windowRolePath is the ClusterRole the API server runs with, read from this directory.
const windowRolePath = "../../../../../../products/catalyst/chart/templates/clusterrole-cutover-driver.yaml"

func windowVars(region string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "v1", "kind": "ConfigMap",
		"metadata": map[string]interface{}{"name": "sovereign-variables", "namespace": "flux-system"},
		"data":     map[string]interface{}{"SOVEREIGN_REGION_CANONICAL_LABEL": region},
	}}
}

// windowBase is the base Workspace at generation gen; its conditions Ready and
// Synced have the given status and were observed at generation seen.
func windowBase(gen, seen int64, ready, synced string) *unstructured.Unstructured {
	cond := func(kind, status string) interface{} {
		return map[string]interface{}{"type": kind, "status": status, "reason": "Test", "observedGeneration": seen}
	}
	return &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "opentofu.m.upbound.io/v1beta1", "kind": "Workspace",
		"metadata": map[string]interface{}{"name": "sovereign-base", "namespace": "catalyst-infra", "generation": gen},
		"status":   map[string]interface{}{"conditions": []interface{}{cond("Ready", ready), cond("Synced", synced)}},
	}}
}

func windowCluster(objs ...runtime.Object) *dynamicfake.FakeDynamicClient {
	return dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{
		configMapGVR: "ConfigMapList", baseWorkspaceGVR: "WorkspaceList",
	}, objs...)
}

func TestBaseReadyReader(t *testing.T) {
	var clusters []*dynamicfake.FakeDynamicClient
	// region is the region the reader names: the label of this cluster, never
	// a region the caller chose.
	for _, c := range []struct {
		name    string
		objs    []runtime.Object
		region  string
		ready   bool
		why     string
		failure string
	}{
		{"own region, ready", []runtime.Object{windowVars("region-a"), windowBase(3, 3, "True", "True")}, "region-a", true, "", ""},
		{"own region, label padded", []runtime.Object{windowVars(" region-a "), windowBase(3, 3, "True", "True")}, "region-a", true, "", ""},
		{"the region is the label", []runtime.Object{windowVars("region-b"), windowBase(3, 3, "True", "True")}, "region-b", true, "", ""},
		{"synced false", []runtime.Object{windowVars("region-a"), windowBase(3, 3, "True", "False")}, "region-a", false, "condition Synced is False", ""},
		{"stale generation", []runtime.Object{windowVars("region-a"), windowBase(4, 3, "True", "True")}, "region-a", false, "generation 3, the object is at 4", ""},
		{"no region label", []runtime.Object{windowVars("  "), windowBase(3, 3, "True", "True")}, "", false, "", "has no SOVEREIGN_REGION_CANONICAL_LABEL"},
		{"no variables", []runtime.Object{windowBase(3, 3, "True", "True")}, "", false, "", "read flux-system/sovereign-variables"},
		{"no base Workspace", []runtime.Object{windowVars("region-a")}, "region-a", false, "", "region region-a: read Workspace catalyst-infra/sovereign-base"},
	} {
		cluster := windowCluster(c.objs...)
		clusters = append(clusters, cluster)
		region, ready, why, err := baseReadyReader(func() (dynamic.Interface, error) { return cluster, nil })(context.Background())
		if region != c.region {
			t.Errorf("%s: names region %q, want %q", c.name, region, c.region)
		}
		if c.failure != "" {
			if err == nil || !strings.Contains(err.Error(), c.failure) || ready {
				t.Errorf("%s: ready %v, err %v, want an error with %q", c.name, ready, err, c.failure)
			}
			continue
		}
		if err != nil || ready != c.ready || !strings.Contains(why, c.why) || (c.why == "") != (why == "") {
			t.Errorf("%s: got %v %q %v, want %v %q", c.name, ready, why, err, c.ready, c.why)
		}
	}
	region, ready, _, err := baseReadyReader(func() (dynamic.Interface, error) { return nil, errors.New("no service account") })(context.Background())
	if region != "" || ready || err == nil || !strings.Contains(err.Error(), "no cluster client: no service account") {
		t.Errorf("without a client: region %q, ready %v, err %v", region, ready, err)
	}

	// Every call the reader made is granted to the API server's service
	// account; a call the role lacks is refused on a cluster and the close
	// answers 409 ready-unknown for ever.
	b, err := os.ReadFile(windowRolePath)
	if err != nil {
		t.Fatalf("read %s: %v", windowRolePath, err)
	}
	var role rbacv1.ClusterRole
	if err := yaml.Unmarshal(b, &role); err != nil || len(role.Rules) == 0 {
		t.Fatalf("%s: %v", windowRolePath, err)
	}
	seen := map[string]bool{}
	for _, cluster := range clusters {
		for _, a := range cluster.Actions() {
			g, ok := a.(k8stesting.GetAction)
			if !ok {
				t.Errorf("the reader made a %s call; it only reads", a.GetVerb())
				continue
			}
			call := a.GetVerb() + " " + a.GetResource().Resource + "/" + g.GetName()
			seen[call] = true
			if !windowGranted(role.Rules, a.GetVerb(), a.GetResource().Group, a.GetResource().Resource, g.GetName()) {
				t.Errorf("%s (group %q) is not granted by %s", call, a.GetResource().Group, role.Name)
			}
		}
	}
	if !seen["get configmaps/sovereign-variables"] || !seen["get workspaces/sovereign-base"] {
		t.Fatalf("calls recorded %v; the reader did not run", seen)
	}
}

func windowGranted(rules []rbacv1.PolicyRule, verb, group, resource, name string) bool {
	has := func(list []string, v string) bool {
		for _, x := range list {
			if x == v || x == "*" {
				return true
			}
		}
		return false
	}
	for _, r := range rules {
		if has(r.APIGroups, group) && has(r.Resources, resource) && has(r.Verbs, verb) &&
			(len(r.ResourceNames) == 0 || has(r.ResourceNames, name)) {
			return true
		}
	}
	return false
}

func TestNewWindowRoute(t *testing.T) {
	saved := windowClient
	t.Cleanup(func() { windowClient = saved })
	cluster := windowCluster(windowVars("region-a"), windowBase(1, 1, "True", "True"))
	windowClient = func() (dynamic.Interface, error) { return cluster, nil }

	env := map[string]string{"CATALYST_GITEA_URL": "http://gitea.invalid:3000", "CATALYST_OPENBAO_ADDR": "http://openbao.invalid:8200", "SOVEREIGN_FQDN": " sov.example.test "}
	route := newWindowRoute(slog.Default(), func(k string) string { return env[k] })
	if route.Git == nil || route.FQDN != "sov.example.test" || route.Log == nil {
		t.Fatalf("configured: Git %v, FQDN %q, Log %v", route.Git, route.FQDN, route.Log)
	}
	if route.Now == nil || route.Now().Location() != time.Local || time.Since(route.Now()) > time.Minute {
		t.Fatal("Now is not the clock")
	}
	if route.Ready == nil {
		t.Fatal("no Ready reader")
	}
	if region, ready, why, err := route.Ready(context.Background()); region != "region-a" || !ready || why != "" || err != nil {
		t.Fatalf("Ready reads the in-cluster client: %q %v %q %v", region, ready, why, err)
	}
	delete(env, "CATALYST_OPENBAO_ADDR")
	if route := newWindowRoute(slog.Default(), func(k string) string { return env[k] }); route.Git != nil {
		t.Fatalf("without the OpenBao address the route has Git %v, want none", route.Git)
	}
}
