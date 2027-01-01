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
//
// A move waits by watching. A change of the Gateway or of the firewall object
// enqueues the Organizations; a timer is set for the one instant nothing
// announces, the end of frontSettles. Only this cluster's objects are watched:
// another region is looked at by the follower (tenant_console_follow.go).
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
	"k8s.io/client-go/util/workqueue"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"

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
	// moveSafetyNet is the wait of a move that a watch wakes, or that is in a
	// region without one.
	moveSafetyNet = 10 * time.Minute
)

// sooner is the shorter of two waits; 0 is no wait.
func sooner(a, b time.Duration) time.Duration {
	if a <= 0 || (b > 0 && b < a) {
		return b
	}
	return a
}

// consoleFrontSource is the watch of the firewall object. Like the watch of the
// WorkerPools it begins only when a pass has seen its reason, a console Gateway
// on inner ports: an installation without the kind starts without it.
func (r *Reconciler) consoleFrontSource(c cache.Cache) source.Source {
	fronts := source.Kind[client.Object](c, watchObject(firewallGVK),
		handler.EnqueueRequestsFromMapFunc(r.organizationsForConsoleFront), consoleFrontChanged())
	seen := r.consoleFront
	return source.Func(func(ctx context.Context, q workqueue.TypedRateLimitingInterface[reconcile.Request]) error {
		go func() {
			select {
			case <-ctx.Done():
			case <-seen.ch:
				if err := fronts.Start(ctx, q); err != nil {
					r.Log.Error(err, "watch the firewall in front of the console Gateway")
				}
			}
		}()
		return nil
	})
}

// organizationsForConsoleFront maps the firewall object of the console Gateway
// to every Organization behind that Gateway, any other object to nothing.
func (r *Reconciler) organizationsForConsoleFront(ctx context.Context, obj client.Object) []reconcile.Request {
	if obj.GetNamespace() != consoleGatewayDefaultNamespace || obj.GetName() != consoleFirewallName {
		return nil
	}
	return r.organizationsBehindConsoleGateway(ctx)
}

// consoleFrontChanged passes a create, a delete, and an update after which
// Crossplane reports another form as composed: what frontCarries waits for.
func consoleFrontChanged() predicate.Funcs {
	return predicate.Funcs{
		UpdateFunc: func(e event.UpdateEvent) bool {
			return frontComposed(e.ObjectOld) != frontComposed(e.ObjectNew)
		},
		GenericFunc: func(event.GenericEvent) bool { return false },
	}
}

// frontComposed reports whether Crossplane has composed the firewall object in
// its present form.
func frontComposed(obj client.Object) bool {
	waf, ok := obj.(*unstructured.Unstructured)
	if !ok || waf == nil {
		return false
	}
	conditions, _, _ := unstructured.NestedSlice(waf.Object, "status", "conditions")
	for _, item := range conditions {
		cond, _ := item.(map[string]any)
		if cond["type"] != "Synced" || cond["status"] != "True" {
			continue
		}
		seen, dated, _ := unstructured.NestedInt64(cond, "observedGeneration")
		return !dated || seen >= waf.GetGeneration()
	}
	return false
}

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

// hasApexPair reports whether the Gateway carries both of its own listeners with
// a port. Without one of them it does not say where it serves, and no listener
// of an Organization is moved after it (NET-628).
func hasApexPair(listeners []any) bool {
	apex := map[string]bool{}
	for _, l := range listeners {
		if m, ok := l.(map[string]any); ok {
			name, _ := m["name"].(string)
			_, apex[name] = listenerPort(m)
		}
	}
	return apex[consoleApexListenerHTTPSName] && apex[consoleApexListenerHTTPName]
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
// form, and the proxies had time to load it. If not, wait is the time until the
// next look: the rest of that time when nothing else is missing.
func (r *Reconciler) frontCarries(ctx context.Context, c client.Client, listeners []any) (wait time.Duration, err error) {
	waf := unstructured.Unstructured{}
	waf.SetGroupVersionKind(firewallGVK)
	key := client.ObjectKey{Namespace: consoleGatewayDefaultNamespace, Name: consoleFirewallName}
	if err := c.Get(ctx, key, &waf); err != nil {
		if apierrors.IsNotFound(err) || meta.IsNoMatchError(err) {
			return moveSafetyNet, nil
		}
		return moveSafetyNet, fmt.Errorf("get WebApplicationFirewall %s: %w", key, err)
	}
	have, _, err := unstructured.NestedMap(waf.Object, "spec", "organizationHosts")
	if err != nil {
		return moveSafetyNet, fmt.Errorf("read WebApplicationFirewall %s: %w", key, err)
	}
	innerPort, _ := consoleApexListenerPorts(listeners)
	if !reflect.DeepEqual(have, organizationHosts(listeners, innerPort)) {
		return moveSafetyNet, nil
	}
	written, err := time.Parse(time.RFC3339, waf.GetAnnotations()[organizationHostsAtAnnotation])
	if err != nil {
		return moveSafetyNet, nil //nolint:nilerr // no time of the write: the next pass of ensureConsoleFront writes one
	}
	if left := written.Add(frontSettles).Sub(r.now()); left > 0 {
		return left, nil
	}
	if !frontComposed(&waf) {
		return moveSafetyNet, nil
	}
	return 0, nil
}

// moveOrganizationListeners puts the listeners of all Organizations of one
// region's console Gateway on the pair they belong on, in one write. wait is the
// time until the next look, 0 when nothing is left to do; behind: the Gateway's
// own listeners are on inner ports.
func (r *Reconciler) moveOrganizationListeners(ctx context.Context, c client.Client) (wait time.Duration, behind bool, err error) {
	if r.consoleGatewayName() != consoleGatewayDefaultName || r.consoleGatewayNamespace() != consoleGatewayDefaultNamespace {
		return 0, false, nil // a Sovereign without a console Gateway of its own
	}
	gw := unstructured.Unstructured{}
	gw.SetGroupVersionKind(gatewayGVK)
	key := client.ObjectKey{Namespace: r.consoleGatewayNamespace(), Name: r.consoleGatewayName()}
	if err := c.Get(ctx, key, &gw); err != nil {
		if apierrors.IsNotFound(err) {
			return 0, false, nil
		}
		return moveSafetyNet, false, fmt.Errorf("get Gateway %s: %w", key, err)
	}
	listeners, _, err := unstructured.NestedSlice(gw.Object, "spec", "listeners")
	if err != nil {
		return moveSafetyNet, false, fmt.Errorf("read Gateway %s listeners: %w", key, err)
	}
	if !hasApexPair(listeners) {
		return 0, false, nil
	}
	httpsPort, httpPort := consoleApexListenerPorts(listeners)
	behind = !consolePublicPorts(httpsPort, httpPort)
	if _, _, pending := organizationListenerPorts(listeners); pending {
		if wait, err := r.frontCarries(ctx, c, listeners); err != nil || wait > 0 {
			return wait, behind, err
		}
	}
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
		return 0, behind, nil
	}
	if err := unstructured.SetNestedSlice(gw.Object, listeners, "spec", "listeners"); err != nil {
		return moveSafetyNet, behind, fmt.Errorf("set Gateway %s listeners: %w", key, err)
	}
	// Under the version read above: a listener another writer added or changed in
	// between is a conflict; that writer's change enqueues the next pass.
	if err := c.Update(ctx, &gw); err != nil {
		return moveSafetyNet, behind, fmt.Errorf("update Gateway %s: %w", key, err)
	}
	r.Log.Info("the listeners of all Organizations follow the console Gateway", "https", httpsPort, "http", httpPort)
	return 0, behind, nil
}

// moveConsoleListeners runs the move in every region and returns the time until
// the next look, 0 when nothing is left to do. A pending move takes nothing
// away from an Organization, so it is no condition of it. A region whose Gateway
// is not where this cluster's is has its switch still to come, and no watch
// tells of it.
func (r *Reconciler) moveConsoleListeners(ctx context.Context, org *orgapi.Organization) time.Duration {
	if _, ok := orgConsoleTLSNamesForOrg(org); !ok {
		return 0
	}
	var again time.Duration
	hostBehind := false
	for _, tgt := range r.consoleRegionTargets(ctx).Targets {
		wait, behind, err := r.moveOrganizationListeners(ctx, tgt.Client)
		if err != nil {
			r.Log.Error(err, "the Organizations' listeners did not follow the console Gateway (requeue)", "region", tgt.Region)
		}
		again = sooner(again, wait)
		if tgt.Host {
			hostBehind = behind
			if behind {
				r.consoleFront.mark()
			}
		} else if behind != hostBehind {
			again = sooner(again, moveSafetyNet)
		}
	}
	return again
}
