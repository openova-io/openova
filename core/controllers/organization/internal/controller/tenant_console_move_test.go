// tenant_console_move_test.go — NET-629. The console Gateway goes behind its
// firewall and back while the hosts of the Organizations are in use.
package controller

import (
	"context"
	"fmt"
	"reflect"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	orgapi "github.com/openova-io/openova/core/controllers/organization/internal/orgapi"
)

// moveBed is one region with two Organizations: acme, which the passes are of,
// and zeta, whose own pass does not come during the test.
type moveBed struct {
	*testing.T
	r   *Reconciler
	org *orgapi.Organization
	now time.Time
}

func newMoveBed(t *testing.T, public [2]int64, withFirewall bool) *moveBed {
	t.Helper()
	org := poolOrgFor()
	org.Spec.TenantPublic.PassthroughHosts = []string{"api"}
	pair := apexPair()
	pair[0].(map[string]any)["port"], pair[1].(map[string]any)["port"] = public[0], public[1]
	zeta := []any{
		map[string]any{"name": "console-https-zeta", "hostname": "*.zeta.omani.rest", "port": public[0], "protocol": "HTTPS",
			"tls": map[string]any{"mode": "Terminate", "certificateRefs": []any{map[string]any{"kind": "Secret", "name": "org-wildcard-tls-zeta-omani-rest"}}}},
		map[string]any{"name": "console-http-zeta", "hostname": "*.zeta.omani.rest", "port": public[1], "protocol": "HTTP"},
	}
	b := &moveBed{T: t, r: frontedReconciler(t, org, append(pair, zeta...), withFirewall), org: org,
		now: time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)}
	b.r.Now = func() time.Time { return b.now }
	return b
}

// pass is one pass of acme: the TLS step's writes, then the move.
func (b *moveBed) pass() time.Duration {
	b.Helper()
	names, _ := orgConsoleTLSNamesForOrg(b.org)
	out := b.r.consoleTLS(context.Background(), b.org, names)
	if out.waiting || out.certErr != nil || out.regionErr() != nil {
		b.Fatalf("waiting=%v %v, certificate %v, region %v: a move takes nothing from an Organization", out.waiting, out.waitErrs, out.certErr, out.regionErr())
	}
	again := b.r.moveConsoleListeners(context.Background(), b.org)
	edge, err := b.r.consoleOrgListenersReadback(context.Background(), b.r.Client, names)
	if err != nil || len(edge.PortDrift) > 0 {
		b.Fatalf("the check of the listeners reports %v (%v) during a move", edge.PortDrift, err)
	}
	return again
}

func (b *moveBed) get(gvk0 *unstructured.Unstructured, name string) *unstructured.Unstructured {
	b.Helper()
	if err := b.r.Get(context.Background(), client.ObjectKey{Namespace: consoleGatewayDefaultNamespace, Name: name}, gvk0); err != nil {
		b.Fatal(err)
	}
	return gvk0
}

func (b *moveBed) gateway() *unstructured.Unstructured {
	gw := &unstructured.Unstructured{}
	gw.SetGroupVersionKind(gatewayGVK)
	return b.get(gw, consoleGatewayDefaultName)
}

func (b *moveBed) firewall() *unstructured.Unstructured {
	waf := &unstructured.Unstructured{}
	waf.SetGroupVersionKind(firewallGVK)
	return b.get(waf, consoleFirewallName)
}

// kit moves the Gateway's own listeners, as the kit does it.
func (b *moveBed) kit(ports [2]int64) {
	b.Helper()
	gw := b.gateway()
	listeners, _, _ := unstructured.NestedSlice(gw.Object, "spec", "listeners")
	for _, l := range listeners {
		switch m := l.(map[string]any); m["name"] {
		case consoleApexListenerHTTPSName:
			m["port"] = ports[0]
		case consoleApexListenerHTTPName:
			m["port"] = ports[1]
		}
	}
	if err := unstructured.SetNestedSlice(gw.Object, listeners, "spec", "listeners"); err != nil {
		b.Fatal(err)
	}
	if err := b.r.Update(context.Background(), gw); err != nil {
		b.Fatal(err)
	}
}

// crossplane reports the firewall object as composed at a generation behind the
// live one by lag.
func (b *moveBed) crossplane(status string, lag int64) {
	b.Helper()
	waf := b.firewall()
	waf.SetGeneration(7)
	if err := unstructured.SetNestedSlice(waf.Object, []any{
		map[string]any{"type": "Synced", "status": status, "observedGeneration": 7 - lag},
	}, "status", "conditions"); err != nil {
		b.Fatal(err)
	}
	if err := b.r.Update(context.Background(), waf); err != nil {
		b.Fatal(err)
	}
}

// want compares the ports of every Organization's listener.
func (b *moveBed) want(moment string, ports [2]int64) {
	b.Helper()
	listeners, _, _ := unstructured.NestedSlice(b.gateway().Object, "spec", "listeners")
	seen := 0
	for _, l := range listeners {
		m := l.(map[string]any)
		if !organizationListener(m) {
			continue
		}
		seen++
		want := ports[0]
		if m["protocol"] == "HTTP" {
			want = ports[1]
		}
		if got, _ := listenerPort(m); got != want {
			b.Errorf("%s: %v is on %d, want %d", moment, m["name"], got, want)
		}
	}
	if seen != 5 {
		b.Errorf("%s: %d listeners of Organizations, want the two pairs and one passthrough", moment, seen)
	}
}

func TestTheOrganizationsMoveBehindTheFrontTogether(t *testing.T) {
	t.Parallel()
	inner := [2]int64{8445, 8082}
	for _, public := range [][2]int64{{8443, 8080}, {443, 80}} {
		t.Run(fmt.Sprint(public[0]), func(t *testing.T) {
			t.Parallel()
			b := newMoveBed(t, public, true)

			// The front stands and the Gateway has not moved: the front already
			// gets every host, and hands nothing on to the port it answers.
			if again := b.pass(); again != 0 {
				t.Errorf("nothing moves yet, and the next look is in %s", again)
			}
			hosts := frontHosts(t, b.r)
			if want := []any{"*.acme.omani.homes", "*.zeta.omani.rest"}; !reflect.DeepEqual(hosts["serverNames"], want) {
				t.Errorf("before the move the front answers for %v, want %v", hosts["serverNames"], want)
			}
			// The object takes the two only together.
			if hosts["gatewayPort"] != nil || hosts["passthrough"] != nil {
				t.Errorf("the front hands %v on to %v while the Gateway is on its public ports", hosts["passthrough"], hosts["gatewayPort"])
			}
			b.want("before the move", public)

			// The Gateway's own listeners moved. The Organizations' stay until
			// the front carries their hosts as they are now.
			b.kit(inner)
			b.now = b.now.Add(time.Hour)
			stays := func(moment string) {
				t.Helper()
				if again := b.pass(); again <= 0 || again > frontSettles {
					t.Errorf("%s: the next look is in %s, want one within %s", moment, again, frontSettles)
				}
				b.want(moment, public)
			}
			stays("the front was not composed")
			if h := frontHosts(t, b.r); h["gatewayPort"] != inner[0] || !reflect.DeepEqual(h["passthrough"], []any{"api.acme.omani.homes"}) {
				t.Errorf("the front hands %v on to %v, want the passthrough host and the Gateway's inner port", h["passthrough"], h["gatewayPort"])
			}
			b.now = b.now.Add(frontSettles)
			b.crossplane("False", 0)
			stays("the front could not be composed")
			b.crossplane("True", 1)
			stays("the front was composed in an older form")
			b.crossplane("True", 0)
			b.now = b.now.Add(-time.Second)
			stays("the proxies had no time to load it")
			b.now = b.now.Add(time.Second)

			// zeta's own pass never came: it moves with acme, in one write.
			before := b.gateway().GetResourceVersion()
			if again := b.pass(); again != 0 {
				t.Errorf("moved, and the next look is in %s", again)
			}
			b.want("the front carries them", inner)
			if after := b.gateway().GetResourceVersion(); fmt.Sprint(mustInt(t, before)+1) != after {
				t.Errorf("the Gateway went from version %s to %s, want one write", before, after)
			}

			// Off: all follow the Gateway back at once, and the front keeps the
			// hosts and the inner port as long as it stands.
			carried := frontHosts(t, b.r)
			b.kit(public)
			if again := b.pass(); again != 0 {
				t.Errorf("switched off, and the next look is in %s", again)
			}
			b.want("switched off", public)
			if got := frontHosts(t, b.r); !reflect.DeepEqual(got, carried) {
				t.Errorf("switched off, the front stands with %v, want %v", got, carried)
			}
		})
	}
}

func mustInt(t *testing.T, s string) int {
	t.Helper()
	var n int
	if _, err := fmt.Sscan(s, &n); err != nil {
		t.Fatal(err)
	}
	return n
}

// A host the front does not name keeps every listener where it is.
func TestTheMoveWaitsForEveryHost(t *testing.T) {
	t.Parallel()
	public, inner := [2]int64{8443, 8080}, [2]int64{8445, 8082}
	b := newMoveBed(t, public, true)
	b.kit(inner)
	b.pass()
	b.crossplane("True", 0)
	waf := b.firewall()
	if err := unstructured.SetNestedSlice(waf.Object, []any{"*.acme.omani.homes"}, "spec", "organizationHosts", "serverNames"); err != nil {
		t.Fatal(err)
	}
	if err := b.r.Update(context.Background(), waf); err != nil {
		t.Fatal(err)
	}
	b.now = b.now.Add(time.Hour)
	if moving, err := b.r.moveOrganizationListeners(context.Background(), b.r.Client); !moving || err != nil {
		t.Errorf("moving=%v err=%v: a host is missing on the front", moving, err)
	}
	b.want("a host is missing on the front", public)
}

// The firewall object is gone while a move is pending: the Gateway still
// answers for the Organizations, so nothing is reported and nothing moves.
func TestAPendingMoveWithoutAFirewallMovesNothing(t *testing.T) {
	t.Parallel()
	b := newMoveBed(t, [2]int64{8443, 8080}, false)
	b.kit([2]int64{8445, 8082})
	if again := b.pass(); again != frontSettles {
		t.Errorf("the next look is in %s, want %s", again, frontSettles)
	}
	b.want("no firewall object", [2]int64{8443, 8080})
}

// The whole pass comes back for a pending move by itself.
func TestAPendingMoveBringsTheNextPass(t *testing.T) {
	t.Parallel()
	b := newMoveBed(t, [2]int64{8443, 8080}, true)
	b.kit([2]int64{8445, 8082})
	reconcileToStatus(t, b.r, b.org.Name)
	res, err := b.r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Name: b.org.Name}})
	if err != nil {
		t.Fatal(err)
	}
	if res.RequeueAfter <= 0 || res.RequeueAfter > frontSettles {
		t.Errorf("the next pass is in %s, want one within %s", res.RequeueAfter, frontSettles)
	}
}
