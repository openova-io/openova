// tenant_console_follow_test.go — NET-628. The Organizations' hosts follow the
// console Gateway of every region without a pass of any Organization.
package controller

import (
	"context"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// The firewall is switched on in the other region only, where no watch of this
// controller looks, and every Organization is Ready: none has a pass coming.
func TestTheOtherRegionFollowsWithoutAPass(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	org := poolOrgFor()
	public := apexPair()
	public[0].(map[string]any)["port"], public[1].(map[string]any)["port"] = int64(8443), int64(8080)
	host := frontedReconciler(t, org, append(public, orgListeners("zeta", 8443, 8080)...), false)
	peer := frontedReconciler(t, org, append(innerPair(), orgListeners("zeta", 8443, 8080)...), true)
	if err := host.Create(ctx, &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: consoleSecondaryKubeconfigSecretDefaultName, Namespace: consoleSecondaryKubeconfigSecretDefaultNamespace},
		Data:       map[string][]byte{secondaryRegionKey + ".yaml": []byte(fixtureRegionKubeconfig(secondaryRegionKey))},
	}); err != nil {
		t.Fatal(err)
	}
	host.RegionClientBuilder = func([]byte) (client.Client, error) { return peer.Client, nil }

	host.followConsoleGateways(ctx)
	wantPorts(t, "the region with the firewall", listenerPorts(t, peer), 8445, 8082, "zeta")
	wantPorts(t, "the region without", listenerPorts(t, host), 8443, 8080, "zeta")
	if got := frontHosts(t, peer)["serverNames"]; len(got.([]any)) != 1 {
		t.Errorf("serverNames = %v, want the Organization's one name", got)
	}

	before := consoleVersions(t, peer)
	host.followConsoleGateways(ctx)
	if after := consoleVersions(t, peer); after != before {
		t.Errorf("a second round wrote: %v, before %v", after, before)
	}

	// The object is deleted and made again, as its Kustomization does it.
	waf := &unstructured.Unstructured{}
	waf.SetGroupVersionKind(firewallGVK)
	waf.SetNamespace(consoleGatewayDefaultNamespace)
	waf.SetName(consoleFirewallName)
	if err := peer.Delete(ctx, waf); err != nil {
		t.Fatal(err)
	}
	host.followConsoleGateways(ctx) // no object: nothing to write, no failure
	createConsoleFirewall(t, peer)
	host.followConsoleGateways(ctx)
	if len(frontHosts(t, peer)) == 0 {
		t.Error("the firewall that was made again names no Organization")
	}
}

// consoleVersions are the resource versions of the console Gateway and its firewall.
func consoleVersions(t *testing.T, r *Reconciler) [2]string {
	t.Helper()
	gw, waf := &unstructured.Unstructured{}, &unstructured.Unstructured{}
	gw.SetGroupVersionKind(gatewayGVK)
	waf.SetGroupVersionKind(firewallGVK)
	for name, obj := range map[string]*unstructured.Unstructured{consoleGatewayDefaultName: gw, consoleFirewallName: waf} {
		if err := r.Get(context.Background(), client.ObjectKey{Namespace: consoleGatewayDefaultNamespace, Name: name}, obj); err != nil {
			t.Fatal(err)
		}
	}
	return [2]string{gw.GetResourceVersion(), waf.GetResourceVersion()}
}
