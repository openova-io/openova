// tenant_console_move.go — NET-629. The firewall in front of the console Gateway
// is switched on and off while the Organizations' hosts are in use.
//
// Cilium answers for all listeners of a Gateway with one Envoy listener on all
// their ports and picks the host by its name, not by its port. So as long as
// one Organization's listener is on the public port, the Gateway answers there
// for every host. Two things follow for the switch to on:
//   - the listeners of the Organizations stay on the public pair until the
//     front carries every one of their hosts: nobody loses an answer;
//   - then all of them move in ONE write: the way past the front closes at once
//     and not when the last Organization had its pass.
//
// Back to the public pair they follow the Gateway's own listeners at once, all
// in one write as well: the front stays until the last one is there.
package controller

import (
	"context"
	"fmt"
	"reflect"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	orgapi "github.com/openova-io/openova/core/controllers/organization/internal/orgapi"
)

const (
	// organizationHostsAtAnnotation holds the time spec.organizationHosts was
	// last written.
	organizationHostsAtAnnotation = "catalyst.openova.io/organization-hosts-at"
	// frontSettles is the time from that write until every edge node's proxy
	// answers for the new hosts: Crossplane composes the listener from the
	// object, the Cilium agents hand it to Envoy. No status says when the last
	// proxy has it, so the move waits for this long after the write.
	frontSettles = 30 * time.Second
)

// publicPair is the public pair a port belongs to; ok is false for any other.
func publicPair(port int64) (httpsPort, httpPort int64, ok bool) {
	switch port {
	case 443, 80:
		return 443, 80, true
	case 8443, 8080:
		return 8443, 8080, true
	}
	return 0, 0, false
}

// organizationListener reports whether a listener is one of an Organization's
// on the console Gateway: the pair of its zone, or a passthrough listener.
func organizationListener(l map[string]any) bool {
	name, _ := l["name"].(string)
	return strings.HasPrefix(name, consoleApexListenerHTTPSName+"-") ||
		strings.HasPrefix(name, consoleApexListenerHTTPName+"-") ||
		strings.HasPrefix(name, "console-tls-")
}

// organizationListenerPorts is the pair the Organizations' listeners belong on
// now: that of the Gateway's own listeners, except while a move is pending. A
// move is pending when the Gateway's own listeners are on inner ports and a
// listener of an Organization is still on a public one; the public pair holds
// for all of them then, for a new Organization too.
func organizationListenerPorts(listeners []any) (httpsPort, httpPort int64, pending bool) {
	httpsPort, httpPort = consoleApexListenerPorts(listeners)
	if consolePublicPorts(httpsPort, httpPort) {
		return httpsPort, httpPort, false
	}
	for _, l := range listeners {
		m, ok := l.(map[string]any)
		if !ok || !organizationListener(m) {
			continue
		}
		if port, ok := listenerPort(m); ok {
			if publicHTTPS, publicHTTP, public := publicPair(port); public {
				return publicHTTPS, publicHTTP, true
			}
		}
	}
	return httpsPort, httpPort, false
}

// frontCarries reports whether the front answers for the hosts of these
// listeners: the firewall object names exactly them, Crossplane composed that
// form, and the proxies had time to load it.
func (r *Reconciler) frontCarries(ctx context.Context, c client.Client, listeners []any) (bool, error) {
	waf := unstructured.Unstructured{}
	waf.SetGroupVersionKind(firewallGVK)
	key := client.ObjectKey{Namespace: consoleGatewayDefaultNamespace, Name: consoleFirewallName}
	if err := c.Get(ctx, key, &waf); err != nil {
		if apierrors.IsNotFound(err) || meta.IsNoMatchError(err) {
			return false, nil
		}
		return false, fmt.Errorf("get WebApplicationFirewall %s: %w", key, err)
	}
	have, _, err := unstructured.NestedMap(waf.Object, "spec", "organizationHosts")
	if err != nil {
		return false, fmt.Errorf("read WebApplicationFirewall %s: %w", key, err)
	}
	innerPort, _ := consoleApexListenerPorts(listeners)
	if !reflect.DeepEqual(have, organizationHosts(listeners, innerPort)) {
		return false, nil
	}
	written, err := time.Parse(time.RFC3339, waf.GetAnnotations()[organizationHostsAtAnnotation])
	if err != nil || r.now().Before(written.Add(frontSettles)) {
		return false, nil //nolint:nilerr // no time of the write: the next pass of ensureConsoleFront writes one
	}
	conditions, _, _ := unstructured.NestedSlice(waf.Object, "status", "conditions")
	for _, item := range conditions {
		cond, _ := item.(map[string]any)
		if cond["type"] != "Synced" || cond["status"] != "True" {
			continue
		}
		seen, dated, _ := unstructured.NestedInt64(cond, "observedGeneration")
		return !dated || seen >= waf.GetGeneration(), nil
	}
	return false, nil
}

// moveOrganizationListeners puts the listeners of all Organizations of one
// region's console Gateway on the pair they belong on, in one write. moving: a
// move waits for the front.
func (r *Reconciler) moveOrganizationListeners(ctx context.Context, c client.Client) (moving bool, err error) {
	if r.consoleGatewayName() != consoleGatewayDefaultName || r.consoleGatewayNamespace() != consoleGatewayDefaultNamespace {
		return false, nil // a Sovereign without a console Gateway of its own
	}
	gw := unstructured.Unstructured{}
	gw.SetGroupVersionKind(gatewayGVK)
	key := client.ObjectKey{Namespace: r.consoleGatewayNamespace(), Name: r.consoleGatewayName()}
	if err := c.Get(ctx, key, &gw); err != nil {
		if apierrors.IsNotFound(err) {
			return false, nil
		}
		return false, fmt.Errorf("get Gateway %s: %w", key, err)
	}
	listeners, _, err := unstructured.NestedSlice(gw.Object, "spec", "listeners")
	if err != nil {
		return false, fmt.Errorf("read Gateway %s listeners: %w", key, err)
	}
	if _, _, pending := organizationListenerPorts(listeners); pending {
		if ready, err := r.frontCarries(ctx, c, listeners); err != nil || !ready {
			return true, err
		}
	}
	httpsPort, httpPort := consoleApexListenerPorts(listeners)
	changed := false
	for _, l := range listeners {
		m, ok := l.(map[string]any)
		if !ok || !organizationListener(m) {
			continue
		}
		want := httpsPort
		if m["protocol"] == "HTTP" {
			want = httpPort
		}
		if have, ok := listenerPort(m); !ok || have != want {
			m["port"], changed = want, true
		}
	}
	if !changed {
		return false, nil
	}
	if err := unstructured.SetNestedSlice(gw.Object, listeners, "spec", "listeners"); err != nil {
		return true, fmt.Errorf("set Gateway %s listeners: %w", key, err)
	}
	// Under the version read above: a listener another writer added or changed in
	// between is a conflict, and the pass is repeated.
	if err := c.Update(ctx, &gw); err != nil {
		return true, fmt.Errorf("update Gateway %s: %w", key, err)
	}
	r.Log.Info("the listeners of all Organizations follow the console Gateway", "https", httpsPort, "http", httpPort)
	return false, nil
}

// moveConsoleListeners runs the move in every region and returns the time until
// the next look, 0 when nothing is left to do. A pending move takes nothing
// away from an Organization, so it is no condition of it.
func (r *Reconciler) moveConsoleListeners(ctx context.Context, org *orgapi.Organization) time.Duration {
	if _, ok := orgConsoleTLSNamesForOrg(org); !ok {
		return 0
	}
	var again time.Duration
	for _, tgt := range r.consoleRegionTargets(ctx).Targets {
		moving, err := r.moveOrganizationListeners(ctx, tgt.Client)
		if err != nil {
			r.Log.Error(err, "the Organizations' listeners did not follow the console Gateway (requeue)", "region", tgt.Region)
		}
		if moving || err != nil {
			again = frontSettles
		}
	}
	return again
}
