// tenant_console_front_test.go — NET-634. The firewall in front of the console
// Gateway answers for exactly the hosts the Organizations' listeners carry.
package controller

import (
	"context"
	"reflect"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	orgapi "github.com/openova-io/openova/core/controllers/organization/internal/orgapi"
)

// innerPair is the apex pair of a console Gateway behind the firewall.
func innerPair() []any {
	pair := apexPair()
	pair[0].(map[string]any)["port"] = int64(8445)
	pair[1].(map[string]any)["port"] = int64(8082)
	return pair
}

// frontedReconciler is consoleTLSReconciler with the kind of the firewall; the
// firewall object itself is there only when withFirewall.
func frontedReconciler(t *testing.T, org *orgapi.Organization, listeners []any, withFirewall bool) *Reconciler {
	t.Helper()
	r := consoleTLSReconciler(t, org, listeners)
	r.Scheme().AddKnownTypeWithName(firewallGVK, &unstructured.Unstructured{})
	r.Scheme().AddKnownTypeWithName(firewallGVK.GroupVersion().WithKind(firewallGVK.Kind+"List"), &unstructured.UnstructuredList{})
	if withFirewall {
		createConsoleFirewall(t, r)
	}
	return r
}

func createConsoleFirewall(t *testing.T, r *Reconciler) {
	t.Helper()
	waf := &unstructured.Unstructured{Object: map[string]any{"spec": map[string]any{
		"gatewayRef": map[string]any{"name": consoleGatewayDefaultName}, "mode": "block"}}}
	waf.SetGroupVersionKind(firewallGVK)
	waf.SetName(consoleFirewallName)
	waf.SetNamespace(consoleGatewayDefaultNamespace)
	if err := r.Create(context.Background(), waf); err != nil {
		t.Fatalf("create the firewall: %v", err)
	}
}

// frontHosts reads spec.organizationHosts, and that nothing else of the
// firewall was changed.
func frontHosts(t *testing.T, r *Reconciler) map[string]any {
	t.Helper()
	waf := unstructured.Unstructured{}
	waf.SetGroupVersionKind(firewallGVK)
	if err := r.Get(context.Background(), client.ObjectKey{Namespace: consoleGatewayDefaultNamespace, Name: consoleFirewallName}, &waf); err != nil {
		t.Fatalf("get the firewall: %v", err)
	}
	if mode, _, _ := unstructured.NestedString(waf.Object, "spec", "mode"); mode != "block" {
		t.Errorf("spec.mode = %q: the firewall's other fields are not this writer's", mode)
	}
	hosts, _, err := unstructured.NestedMap(waf.Object, "spec", "organizationHosts")
	if err != nil {
		t.Fatal(err)
	}
	return hosts
}

func TestTheFrontAnswersForTheOrganizationsHosts(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	org := poolOrgFor()
	org.Spec.TenantPublic.PassthroughHosts = []string{"api"}
	other := map[string]any{
		"name": "console-https-zeta", "hostname": "*.zeta.omani.rest", "port": int64(8445), "protocol": "HTTPS",
		"tls": map[string]any{"mode": "Terminate", "certificateRefs": []any{map[string]any{"kind": "Secret", "name": "org-wildcard-tls-zeta-omani-rest"}}},
	}
	r := frontedReconciler(t, org, append(innerPair(), other), true)
	if _, err := r.reconcileTenantConsoleTLS(ctx, org); err != nil {
		t.Fatalf("reconcileTenantConsoleTLS: %v", err)
	}
	want := map[string]any{
		"serverNames": []any{"*.acme.omani.homes", "*.zeta.omani.rest"},
		"certificates": []any{
			map[string]any{"name": "cilium-secrets/kube-system-org-wildcard-tls-acme-omani-homes"},
			map[string]any{"name": "cilium-secrets/kube-system-org-wildcard-tls-zeta-omani-rest"},
		},
		"passthrough": []any{"api.acme.omani.homes"},
		"gatewayPort": int64(8445),
	}
	if got := frontHosts(t, r); !reflect.DeepEqual(got, want) {
		t.Errorf("organizationHosts:\n got %v\nwant %v", got, want)
	}
	if changed, err := r.reconcileTenantConsoleTLS(ctx, org); err != nil || changed {
		t.Errorf("a second pass must write nothing: changed=%v err=%v", changed, err)
	}

	if _, err := r.teardownTenantConsoleTLS(ctx, org); err != nil {
		t.Fatalf("teardownTenantConsoleTLS: %v", err)
	}
	want = map[string]any{"serverNames": want["serverNames"].([]any)[1:], "certificates": want["certificates"].([]any)[1:]}
	if got := frontHosts(t, r); !reflect.DeepEqual(got, want) {
		t.Errorf("after the Organization is gone:\n got %v\nwant %v", got, want)
	}
}

// The last Organization's field goes away whole: an empty list of names would
// make a filter chain that answers for every host.
func TestTheFrontOfNoOrganizationNamesNone(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	org := poolOrgFor()
	r := frontedReconciler(t, org, innerPair(), true)
	if _, err := r.reconcileTenantConsoleTLS(ctx, org); err != nil {
		t.Fatal(err)
	}
	if len(frontHosts(t, r)) == 0 {
		t.Fatal("the Organization's host was not written")
	}
	if _, err := r.teardownTenantConsoleTLS(ctx, org); err != nil {
		t.Fatal(err)
	}
	if got := frontHosts(t, r); len(got) != 0 {
		t.Errorf("organizationHosts = %v, want none", got)
	}
}

// Between the Gateway's move and the firewall object no host of an
// Organization answers: the TLS step says so and is repeated, and the next pass
// writes the hosts.
func TestTheTLSStepWaitsForTheFront(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	org := poolOrgFor()
	r := frontedReconciler(t, org, innerPair(), false)
	names, _ := orgConsoleTLSNamesForOrg(org)
	out := r.consoleTLS(ctx, org, names)
	if !out.waiting || !strings.Contains(strings.Join(out.waitErrs, " "), "firewall front") {
		t.Errorf("waiting=%v %v, want the missing firewall named", out.waiting, out.waitErrs)
	}
	if err := out.regionErr(); err != nil {
		t.Errorf("a firewall not there yet is no failure: %v", err)
	}
	createConsoleFirewall(t, r)
	if out = r.consoleTLS(ctx, org, names); out.waiting || out.regionErr() != nil || len(frontHosts(t, r)) == 0 {
		t.Errorf("with the firewall: waiting=%v err=%v hosts=%v", out.waiting, out.regionErr(), frontHosts(t, r))
	}
}

// A Gateway that holds its public ports has no front: nothing is written and
// nothing waits, on either public pair.
func TestAGatewayOnItsPublicPortsHasNoFront(t *testing.T) {
	t.Parallel()
	for _, ports := range [][2]int64{{443, 80}, {8443, 8080}} {
		org := poolOrgFor()
		pair := apexPair()
		pair[0].(map[string]any)["port"], pair[1].(map[string]any)["port"] = ports[0], ports[1]
		r := frontedReconciler(t, org, pair, true)
		names, _ := orgConsoleTLSNamesForOrg(org)
		if out := r.consoleTLS(context.Background(), org, names); out.waiting || out.regionErr() != nil {
			t.Errorf("%v: waiting=%v err=%v", ports, out.waiting, out.regionErr())
		}
		if got := frontHosts(t, r); len(got) != 0 {
			t.Errorf("%v: organizationHosts = %v, want none", ports, got)
		}
	}
}
