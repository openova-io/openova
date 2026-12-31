package controller

// A Sovereign without console isolation serves its console on the SHARED
// Gateway (kit key SOVEREIGN_CONSOLE_GATEWAY=cilium-gateway, one public address).
// The per-Organization listener pair must land there, on the port of that
// Gateway's https / http pair, and leave the platform's own listeners as they
// were: an Organization's routes attach to its own host names only.

import (
	"context"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const sharedGatewayName = "cilium-gateway"

// sharedGatewayListeners is the shared Gateway of bootstrap-kit slot 01: https
// and apex-https on the HTTPS port admit only the platform's namespaces, http
// admits only the Gateway's own namespace (the redirect to https).
func sharedGatewayListeners(httpsPort, httpPort int64) []any {
	platform := map[string]any{"namespaces": map[string]any{"from": "Selector", "selector": map[string]any{
		"matchExpressions": []any{map[string]any{"key": "kubernetes.io/metadata.name", "operator": "In",
			"values": []any{"catalyst-system", "keycloak"}}}}}}
	return []any{
		map[string]any{"name": "https", "hostname": "*.t1.omani.works", "port": httpsPort, "protocol": "HTTPS", "allowedRoutes": platform},
		map[string]any{"name": "http", "hostname": "*.t1.omani.works", "port": httpPort, "protocol": "HTTP",
			"allowedRoutes": map[string]any{"namespaces": map[string]any{"from": "Same"}}},
		map[string]any{"name": "apex-https", "hostname": "t1.omani.works", "port": httpsPort, "protocol": "HTTPS", "allowedRoutes": platform},
	}
}

func TestConsoleApexListenerPorts_SharedGateway(t *testing.T) {
	t.Parallel()
	consolePair := []any{
		map[string]any{"name": consoleApexListenerHTTPSName, "port": int64(8443)},
		map[string]any{"name": consoleApexListenerHTTPName, "port": int64(8080)},
	}
	for _, tc := range []struct {
		name            string
		listeners       []any
		wantHTTPS, want int64
	}{
		{"the shared Gateway's pair", sharedGatewayListeners(443, 80), 443, 80},
		{"the shared Gateway on moved ports", sharedGatewayListeners(9443, 9080), 9443, 9080},
		{"the console pair wins over the shared pair", append(append([]any{}, consolePair...), sharedGatewayListeners(443, 80)...), 8443, 8080},
		{"neither pair: the fallback", []any{map[string]any{"name": "https-omani-homes", "port": int64(443)}}, consoleListenerHTTPSPortFallback, consoleListenerHTTPPortFallback},
	} {
		httpsPort, httpPort := consoleApexListenerPorts(tc.listeners)
		if httpsPort != tc.wantHTTPS || httpPort != tc.want {
			t.Errorf("%s: got %d / %d, want %d / %d", tc.name, httpsPort, httpPort, tc.wantHTTPS, tc.want)
		}
	}
}

func TestEnsureConsoleOrgListener_OnTheSharedGateway(t *testing.T) {
	t.Parallel()
	org := poolOrgFor()
	r, _, _ := makeReconciler(t, org)
	r.ConsoleGatewayName = sharedGatewayName
	for _, gvk := range []schema.GroupVersionKind{certificateGVK, gatewayGVK} {
		r.Scheme().AddKnownTypeWithName(gvk, &unstructured.Unstructured{})
		r.Scheme().AddKnownTypeWithName(gvk.GroupVersion().WithKind(gvk.Kind+"List"), &unstructured.UnstructuredList{})
	}
	platform := sharedGatewayListeners(443, 80)
	gw := &unstructured.Unstructured{}
	gw.SetGroupVersionKind(gatewayGVK)
	gw.SetName(sharedGatewayName)
	gw.SetNamespace(consoleGatewayDefaultNamespace)
	gw.Object["spec"] = map[string]any{"gatewayClassName": "cilium"}
	if err := unstructured.SetNestedSlice(gw.Object, sharedGatewayListeners(443, 80), "spec", "listeners"); err != nil {
		t.Fatalf("seed listeners: %v", err)
	}
	if err := r.Create(context.Background(), gw); err != nil {
		t.Fatalf("seed the shared Gateway: %v", err)
	}

	if _, err := r.reconcileTenantConsoleTLS(context.Background(), org); err != nil {
		t.Fatalf("reconcileTenantConsoleTLS: %v", err)
	}

	live := unstructured.Unstructured{}
	live.SetGroupVersionKind(gatewayGVK)
	if err := r.Get(context.Background(), client.ObjectKey{Namespace: consoleGatewayDefaultNamespace, Name: sharedGatewayName}, &live); err != nil {
		t.Fatalf("get the shared Gateway: %v", err)
	}
	listeners, _, _ := unstructured.NestedSlice(live.Object, "spec", "listeners")
	byName := map[string]map[string]any{}
	for _, l := range listeners {
		if m, ok := l.(map[string]any); ok {
			n, _ := m["name"].(string)
			byName[n] = m
		}
	}
	if len(listeners) != 5 {
		t.Fatalf("spec.listeners: got %d %v, want 5 (the platform's three and the Organization's pair)", len(listeners), byName)
	}
	for name, want := range map[string]int64{"console-https-acme": 443, "console-http-acme": 80} {
		m, ok := byName[name]
		if !ok {
			t.Fatalf("listener %q is not on the shared Gateway: %v", name, byName)
		}
		if got, _ := listenerPort(m); got != want {
			t.Errorf("listener %q port: got %d, want %d, the port of the shared Gateway's pair", name, got, want)
		}
		if host, _ := m["hostname"].(string); host != "*.acme.omani.homes" {
			t.Errorf("listener %q hostname: got %q, want the Organization's own *.acme.omani.homes", name, host)
		}
	}
	exprs, _, _ := unstructured.NestedSlice(byName["console-https-acme"], "allowedRoutes", "namespaces", "selector", "matchExpressions")
	if len(exprs) != 1 {
		t.Fatalf("console-https-acme admits %v, want one namespace selector", exprs)
	}
	admitted, _, _ := unstructured.NestedStringSlice(exprs[0].(map[string]any), "values")
	if len(admitted) != 2 || admitted[0] != "acme" || admitted[1] != consoleRouteDefaultNamespace {
		t.Errorf("console-https-acme admits the namespaces %v, want [acme %s] only", admitted, consoleRouteDefaultNamespace)
	}
	for _, want := range platform {
		w := want.(map[string]any)
		n := w["name"].(string)
		if !listenerSatisfies(byName[n], w) || !listenerSatisfies(w, byName[n]) {
			t.Errorf("the platform listener %q changed: got %v, want %v", n, byName[n], w)
		}
	}
}
