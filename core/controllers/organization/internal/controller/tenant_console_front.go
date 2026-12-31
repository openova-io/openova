// tenant_console_front.go — NET-634 (ADR-0050, point 12). Where the console
// Gateway stands behind the web application firewall, the firewall's front holds
// the public ports and the Gateway listens on inner ports. The front answers
// only for names it is given; those of the Organizations come and go at run
// time with their listeners, and the writer of the listeners writes them here
// too, in every region: spec.organizationHosts of the region's firewall object.
//
// The field is derived from the live Gateway as a whole, never edited per
// Organization, so a pass of any Organization repairs what another one missed.
package controller

import (
	"context"
	"fmt"
	"reflect"
	"sort"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// firewallGVK identifies the firewall object of a Gateway
// (platform/crossplane-claims).
var firewallGVK = schema.GroupVersionKind{
	Group:   "compose.openova.io",
	Version: "v1alpha1",
	Kind:    "WebApplicationFirewall",
}

const (
	// consoleFirewallName is the firewall object of the console Gateway: the name
	// FirewallName of the catalyst-api derives from cilium-gateway-console, and
	// clusters/_template/sovereign-firewall/console/ carries.
	consoleFirewallName = "cilium-gate-bee0b646"
	// frontSecretPrefix is where Cilium's proxy finds the certificate of a
	// Gateway in kube-system: <secrets namespace>/<namespace>-<Secret>.
	frontSecretPrefix = "cilium-secrets/" + consoleGatewayDefaultNamespace + "-"
)

// consolePublicPorts reports the pairs on which the console Gateway answers the
// load balancer itself, so that no front stands before it.
func consolePublicPorts(httpsPort, httpPort int64) bool {
	return httpsPort == 443 && httpPort == 80 || httpsPort == 8443 && httpPort == 8080
}

// organizationHosts derives spec.organizationHosts from the listeners of the
// console Gateway; nil when no Organization has one. The front ends the TLS of
// every console-https-<slug> listener with the listener's certificate, and
// hands the hosts of the passthrough listeners on to the Gateway's inner port.
func organizationHosts(listeners []any) map[string]any {
	names, secrets, passthrough := map[string]bool{}, map[string]bool{}, map[string]bool{}
	for _, l := range listeners {
		m, ok := l.(map[string]any)
		if !ok {
			continue
		}
		name, _ := m["name"].(string)
		host, _ := m["hostname"].(string)
		if host == "" {
			continue
		}
		mode, _, _ := unstructured.NestedString(m, "tls", "mode")
		switch {
		case strings.HasPrefix(name, consoleApexListenerHTTPSName+"-") && mode != "Passthrough":
			refs, _, _ := unstructured.NestedSlice(m, "tls", "certificateRefs")
			for _, r := range refs {
				ref, _ := r.(map[string]any)
				if secret, _ := ref["name"].(string); secret != "" {
					names[host] = true
					secrets[frontSecretPrefix+secret] = true
				}
			}
		case mode == "Passthrough":
			passthrough[host] = true
		}
	}
	if len(names) == 0 {
		return nil
	}
	certificates := []any{}
	for _, s := range sortedNames(secrets) {
		certificates = append(certificates, map[string]any{"name": s})
	}
	out := map[string]any{"serverNames": sortedNames(names), "certificates": certificates}
	if len(passthrough) > 0 {
		httpsPort, _ := consoleApexListenerPorts(listeners)
		out["passthrough"] = sortedNames(passthrough)
		out["gatewayPort"] = httpsPort
	}
	return out
}

func sortedNames(set map[string]bool) []any {
	keys := make([]string, 0, len(set))
	for k := range set {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]any, len(keys))
	for i, k := range keys {
		out[i] = k
	}
	return out
}

// consoleListeners reads the listeners of one region's console Gateway; none
// when the Gateway is absent.
func (r *Reconciler) consoleListeners(ctx context.Context, c client.Client) ([]any, error) {
	gw := unstructured.Unstructured{}
	gw.SetGroupVersionKind(gatewayGVK)
	key := client.ObjectKey{Namespace: r.consoleGatewayNamespace(), Name: r.consoleGatewayName()}
	if err := c.Get(ctx, key, &gw); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("get Gateway %s: %w", key, err)
	}
	listeners, _, err := unstructured.NestedSlice(gw.Object, "spec", "listeners")
	if err != nil {
		return nil, fmt.Errorf("read Gateway %s listeners: %w", key, err)
	}
	return listeners, nil
}

// ensureConsoleFront makes the firewall in front of one region's console
// Gateway answer for the hosts of the Organizations. It does nothing where the
// Gateway holds its public ports itself. waiting: the Gateway gave them up and
// the firewall object is not there yet, so no host of an Organization answers;
// the pass is repeated.
//
// The firewall is read before the listeners it is derived from, and written
// under its resource version: a pass that read older listeners than another
// one wrote from gets a conflict and is repeated.
func (r *Reconciler) ensureConsoleFront(ctx context.Context, c client.Client) (changed, waiting bool, err error) {
	if r.consoleGatewayName() != consoleGatewayDefaultName || r.consoleGatewayNamespace() != consoleGatewayDefaultNamespace {
		return false, false, nil // a Sovereign without a console Gateway of its own
	}
	listeners, err := r.consoleListeners(ctx, c)
	if err != nil {
		return false, false, err
	}
	if consolePublicPorts(consoleApexListenerPorts(listeners)) {
		return false, false, nil
	}
	waf := unstructured.Unstructured{}
	waf.SetGroupVersionKind(firewallGVK)
	key := client.ObjectKey{Namespace: consoleGatewayDefaultNamespace, Name: consoleFirewallName}
	if err := c.Get(ctx, key, &waf); err != nil {
		if apierrors.IsNotFound(err) || meta.IsNoMatchError(err) {
			return false, true, nil
		}
		return false, false, fmt.Errorf("get WebApplicationFirewall %s: %w", key, err)
	}
	if listeners, err = r.consoleListeners(ctx, c); err != nil {
		return false, false, err
	}
	want := organizationHosts(listeners)
	have, _, err := unstructured.NestedMap(waf.Object, "spec", "organizationHosts")
	if err != nil {
		return false, false, fmt.Errorf("read WebApplicationFirewall %s: %w", key, err)
	}
	if len(want) == 0 && len(have) == 0 || reflect.DeepEqual(have, want) {
		return false, false, nil
	}
	if want == nil {
		unstructured.RemoveNestedField(waf.Object, "spec", "organizationHosts")
	} else if err := unstructured.SetNestedMap(waf.Object, want, "spec", "organizationHosts"); err != nil {
		return false, false, fmt.Errorf("set WebApplicationFirewall %s: %w", key, err)
	}
	if err := c.Update(ctx, &waf); err != nil {
		return false, false, fmt.Errorf("update WebApplicationFirewall %s: %w", key, err)
	}
	return true, false, nil
}
