// tenant_http_redirect_test.go — port 80 of an Organization's hosts answers
// with a redirect to https and serves nothing else.
package controller

import (
	"context"
	"encoding/json"
	"testing"

	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// redirectRouteSpec returns the spec of acme's redirect route as JSON, or ""
// when the route does not exist.
func redirectRouteSpec(t *testing.T, r *Reconciler) string {
	t.Helper()
	route := &unstructured.Unstructured{}
	route.SetGroupVersionKind(httpRouteGVK)
	err := r.Get(context.Background(), client.ObjectKey{
		Namespace: consoleGatewayDefaultNamespace, Name: "console-http-acme-redirect",
	}, route)
	if errors.IsNotFound(err) {
		return ""
	}
	if err != nil {
		t.Fatalf("get the redirect route: %v", err)
	}
	b, err := json.Marshal(route.Object["spec"])
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// acmeRedirectSpec is the redirect in full: on the plain listener only, for
// every host of the Organization, 301 to https, no backend.
const acmeRedirectSpec = `{"hostnames":["*.acme.omani.homes"],` +
	`"parentRefs":[{"name":"cilium-gateway-console","namespace":"kube-system","sectionName":"console-http-acme"}],` +
	`"rules":[{"filters":[{"requestRedirect":{"scheme":"https","statusCode":301},"type":"RequestRedirect"}]}]}`

func TestReconcileTenantConsoleTLS_PlainListenerRedirectsToHTTPS(t *testing.T) {
	t.Parallel()
	org := poolOrgFor()
	r := consoleTLSReconciler(t, org, apexPair())

	if _, err := r.reconcileTenantConsoleTLS(context.Background(), org); err != nil {
		t.Fatalf("reconcileTenantConsoleTLS: %v", err)
	}
	if got := redirectRouteSpec(t, r); got != acmeRedirectSpec {
		t.Errorf("redirect route:\n got %s\nwant %s", got, acmeRedirectSpec)
	}

	changed, err := r.ensureConsoleOrgListener(context.Background(), r.Client, orgConsoleTLSNamesFor("acme", "omani.homes"))
	if err != nil {
		t.Fatalf("pass 2: %v", err)
	}
	if changed {
		t.Error("pass 2 must change nothing")
	}

	// Without the listeners (a former host with the same listener names) the
	// redirect stays; with them it goes, and a second teardown is a no-op.
	names := orgConsoleTLSNamesFor("acme", "omani.homes")
	if _, err := r.teardownConsoleTLSNames(context.Background(), names, false); err != nil {
		t.Fatalf("teardown without the listeners: %v", err)
	}
	if redirectRouteSpec(t, r) == "" {
		t.Error("the redirect must stay as long as its listener")
	}
	for range 2 {
		if _, err := r.teardownTenantConsoleTLS(context.Background(), org); err != nil {
			t.Fatalf("teardown: %v", err)
		}
		if got := redirectRouteSpec(t, r); got != "" {
			t.Errorf("the redirect must go with its listener, got %s", got)
		}
	}
}

// A redirect that someone changed, or that names the host of a former parent
// zone, is written again also when the listener pair needs no write.
func TestEnsureConsoleOrgListener_RepairsTheRedirect(t *testing.T) {
	t.Parallel()
	r := consoleTLSReconciler(t, poolOrgFor(), apexPair())
	names := orgConsoleTLSNamesFor("acme", "omani.homes")
	ctx := context.Background()
	if _, err := r.ensureConsoleOrgListener(ctx, r.Client, names); err != nil {
		t.Fatalf("pass 1: %v", err)
	}

	route := r.desiredHTTPRedirectRoute(names)
	if err := r.Get(ctx, client.ObjectKeyFromObject(route), route); err != nil {
		t.Fatalf("get the redirect route: %v", err)
	}
	if err := unstructured.SetNestedStringSlice(route.Object, []string{"*.acme.omani.rest"}, "spec", "hostnames"); err != nil {
		t.Fatal(err)
	}
	if err := r.Update(ctx, route); err != nil {
		t.Fatalf("change the redirect route: %v", err)
	}

	changed, err := r.ensureConsoleOrgListener(ctx, r.Client, names)
	if err != nil {
		t.Fatalf("pass 2: %v", err)
	}
	if !changed {
		t.Error("a repaired redirect must be reported as changed")
	}
	if got := redirectRouteSpec(t, r); got != acmeRedirectSpec {
		t.Errorf("redirect route after repair:\n got %s\nwant %s", got, acmeRedirectSpec)
	}
}
