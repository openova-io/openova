// tenant_console_follow_test.go — NET-628. The Organizations' hosts follow the
// console Gateway of every region without a pass of any Organization, and by the
// one move of NET-629: the front carries every host before a listener leaves.
package controller

import (
	"context"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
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
	now := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
	host.Now = func() time.Time { return now }
	peer := frontedReconciler(t, org, append(innerPair(), orgListeners("zeta", 8443, 8080)...), true)
	bed := &moveBed{T: t, r: peer, org: org}
	if err := host.Create(ctx, &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: consoleSecondaryKubeconfigSecretDefaultName, Namespace: consoleSecondaryKubeconfigSecretDefaultNamespace},
		Data:       map[string][]byte{secondaryRegionKey + ".yaml": []byte(fixtureRegionKubeconfig(secondaryRegionKey))},
	}); err != nil {
		t.Fatal(err)
	}
	host.RegionClientBuilder = func([]byte) (client.Client, error) { return peer.Client, nil }

	host.followConsoleGateways(ctx)
	if got := frontHosts(t, peer)["serverNames"]; len(got.([]any)) != 1 {
		t.Errorf("serverNames = %v, want the Organization's one name", got)
	}
	wantPorts(t, "the front does not carry the hosts yet", listenerPorts(t, peer), 8443, 8080, "zeta")

	bed.crossplane("True", 0)
	now = now.Add(frontSettles)
	host.followConsoleGateways(ctx)
	wantPorts(t, "the region with the firewall", listenerPorts(t, peer), 8445, 8082, "zeta")
	wantPorts(t, "the region without", listenerPorts(t, host), 8443, 8080, "zeta")

	before := consoleVersions(bed)
	host.followConsoleGateways(ctx)
	if after := consoleVersions(bed); after != before {
		t.Errorf("a further round wrote: %v, before %v", after, before)
	}

	// The object is deleted and made again, as its Kustomization does it.
	if err := peer.Delete(ctx, bed.firewall()); err != nil {
		t.Fatal(err)
	}
	host.followConsoleGateways(ctx) // no object: nothing to write, no failure
	createConsoleFirewall(t, peer)
	host.followConsoleGateways(ctx)
	if len(frontHosts(t, peer)) == 0 {
		t.Error("the firewall that was made again names no Organization")
	}

	// Switched off, all follow at once.
	bed.kit([2]int64{8443, 8080})
	host.followConsoleGateways(ctx)
	wantPorts(t, "switched off", listenerPorts(t, peer), 8443, 8080, "zeta")
}

// consoleVersions are the resource versions of the console Gateway and its firewall.
func consoleVersions(b *moveBed) [2]string {
	b.Helper()
	return [2]string{b.gateway().GetResourceVersion(), b.firewall().GetResourceVersion()}
}
