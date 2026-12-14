package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	kfake "k8s.io/client-go/kubernetes/fake"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/auth"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/intent"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/k8scache"
)

// TestGatewayFirewallRoutesFollowTheCache: the firewall routes read the informer cache on
// every call. Before it has started a write answers 503 intent-not-ready and nothing is
// kept; once it has started without the WebApplicationFirewall kind, 404
// firewall-not-installed.
func TestGatewayFirewallRoutesFollowTheCache(t *testing.T) {
	var f *k8scache.Factory
	env := map[string]string{"CATALYST_GITEA_URL": "http://gitea.gitea.svc:3000", "CATALYST_OPENBAO_ADDR": "http://openbao.openbao.svc:8200",
		"SOVEREIGN_FQDN": "t1.example.invalid", "CATALYST_SELF_DEPLOYMENT_ID": "c2"}
	rt := newGatewayFirewallRoutes(func() *k8scache.Factory { return f }, func(k string) string { return env[k] })
	r := chi.NewRouter()
	rt.Register(r)
	call := func() (int, string) {
		req := httptest.NewRequest(http.MethodPut, "/api/v1/sovereigns/s1/gateways/gateway-system/public/firewall",
			strings.NewReader(`{"implementation":"coraza","mode":"detect","level":1}`))
		req = req.WithContext(context.WithValue(req.Context(), auth.ClaimsKey, &auth.Claims{Email: "admin@example.invalid", Tier: "admin"}))
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		body := map[string]any{}
		_ = json.Unmarshal(w.Body.Bytes(), &body)
		code, _ := body["error"].(string)
		return w.Code, code
	}
	if _, err := rt.List("c2", k8scache.KindWebApplicationFirewall); err == nil || rt.Synced("c2", k8scache.KindWebApplicationFirewall) {
		t.Fatalf("no cache: List err %v, Synced %v; want an error and false", err, rt.Synced("c2", k8scache.KindWebApplicationFirewall))
	}
	if status, code := call(); status != http.StatusServiceUnavailable || code != "intent-not-ready" {
		t.Fatalf("no cache: %d %s, want 503 intent-not-ready", status, code)
	}
	f, _, _ = intentTestFactory(t)
	if status, code := call(); status != http.StatusNotFound || code != "firewall-not-installed" {
		t.Fatalf("a cache without the firewall kind: %d %s, want 404 firewall-not-installed", status, code)
	}
}

// TestGatewayFirewallDepsNameOnlyTheAbsentConfiguration: catalyst-zero (no SOVEREIGN_FQDN)
// is intent.ErrNotConfigured, which the routes answer 404 firewall-not-installed.
func TestGatewayFirewallDepsNameOnlyTheAbsentConfiguration(t *testing.T) {
	f, _, _ := intentTestFactory(t)
	env := map[string]string{"CATALYST_GITEA_URL": "http://gitea.gitea.svc:3000", "CATALYST_OPENBAO_ADDR": "http://openbao.openbao.svc:8200"}
	_, err := newGatewayFirewallRoutes(func() *k8scache.Factory { return f }, func(k string) string { return env[k] }).Deps()
	if !errors.Is(err, intent.ErrNotConfigured) || errors.Is(err, intent.ErrNotReady) {
		t.Fatalf("no SOVEREIGN_FQDN: err %v, want an error named ErrNotConfigured", err)
	}
}

// firewallTestFactory starts an informer cache over the one cluster c2 that
// serves the Gateway and WebApplicationFirewall kinds of DefaultKinds and
// holds objs, and waits until it has listed both. The objects are created
// under the resource of their kind: the fake's own guess from the kind would
// file a Gateway under "gatewaies".
func firewallTestFactory(t *testing.T, objs ...*unstructured.Unstructured) *k8scache.Factory {
	t.Helper()
	r := k8scache.NewRegistry()
	scheme := runtime.NewScheme()
	lists := map[schema.GroupVersionResource]string{}
	gvrs := map[string]schema.GroupVersionResource{}
	core := kfake.NewSimpleClientset()
	kinds := map[string]string{"gateway": "Gateway", k8scache.KindWebApplicationFirewall: intent.FirewallKind}
	for _, k := range k8scache.DefaultKinds {
		kind, ok := kinds[k.Name]
		if !ok {
			continue
		}
		if err := r.Add(k); err != nil {
			t.Fatal(err)
		}
		scheme.AddKnownTypeWithName(k.GVR.GroupVersion().WithKind(kind), &unstructured.Unstructured{})
		scheme.AddKnownTypeWithName(k.GVR.GroupVersion().WithKind(kind+"List"), &unstructured.UnstructuredList{})
		lists[k.GVR] = kind + "List"
		gvrs[kind] = k.GVR
		core.Resources = append(core.Resources, &metav1.APIResourceList{GroupVersion: k.GVR.GroupVersion().String(),
			APIResources: []metav1.APIResource{{Name: k.GVR.Resource, Namespaced: true, Kind: kind}}})
	}
	if len(lists) != len(kinds) {
		t.Fatalf("DefaultKinds holds %d of the kinds %v", len(lists), kinds)
	}
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(scheme, lists)
	for _, o := range objs {
		if err := dyn.Tracker().Create(gvrs[o.GetKind()], o, o.GetNamespace()); err != nil {
			t.Fatal(err)
		}
	}
	f, err := k8scache.NewFactory(k8scache.Config{
		Logger:   slog.New(slog.NewTextHandler(io.Discard, nil)),
		Registry: r,
		Clusters: []k8scache.ClusterRef{{ID: "c2", DynamicClient: dyn, CoreClient: core}},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(f.Stop)
	if err := f.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(5 * time.Second); !f.Synced()["c2"]["gateway"] || !f.Synced()["c2"][k8scache.KindWebApplicationFirewall]; {
		if time.Now().After(deadline) {
			t.Fatalf("the cache never listed the Gateway and firewall kinds: %v", f.Synced())
		}
		time.Sleep(20 * time.Millisecond)
	}
	return f
}

// TestGatewayFirewallRoutesReadTheServedKinds: over a cache that serves the
// Gateway and WebApplicationFirewall kinds, the routes list both from the
// primary region c2: a Gateway c2 does not hold is 404 gateway-not-found, and
// a firewall of the Gateway written by hand under another name is 409
// firewall-not-in-git for PUT and DELETE. No call reaches Git.
func TestGatewayFirewallRoutesReadTheServedKinds(t *testing.T) {
	gateway := &unstructured.Unstructured{}
	gateway.SetAPIVersion("gateway.networking.k8s.io/v1")
	gateway.SetKind("Gateway")
	gateway.SetNamespace("gateway-system")
	gateway.SetName("public")
	waf := &unstructured.Unstructured{Object: map[string]any{"spec": map[string]any{"gatewayRef": map[string]any{"name": "public"}}}}
	waf.SetAPIVersion(intent.FirewallAPIVersion)
	waf.SetKind(intent.FirewallKind)
	waf.SetNamespace("gateway-system")
	waf.SetName("public-by-hand")
	f := firewallTestFactory(t, gateway, waf)
	env := map[string]string{"CATALYST_GITEA_URL": "http://gitea.gitea.svc:3000", "CATALYST_OPENBAO_ADDR": "http://openbao.openbao.svc:8200",
		"SOVEREIGN_FQDN": "t1.example.invalid", "CATALYST_SELF_DEPLOYMENT_ID": "c2"}
	rt := newGatewayFirewallRoutes(func() *k8scache.Factory { return f }, func(k string) string { return env[k] })
	for _, k := range []string{"gateway", k8scache.KindWebApplicationFirewall} {
		if items, err := rt.List("c2", k); err != nil || len(items) != 1 || !rt.Synced("c2", k) {
			t.Fatalf("served kind %s: List %d items, err %v, Synced %v; want one object and true", k, len(items), err, rt.Synced("c2", k))
		}
	}
	r := chi.NewRouter()
	rt.Register(r)
	for _, tc := range []struct {
		method, gw string
		status     int
		code       string
	}{
		{http.MethodPut, "other", http.StatusNotFound, "gateway-not-found"},
		{http.MethodPut, "public", http.StatusConflict, "firewall-not-in-git"},
		{http.MethodDelete, "public", http.StatusConflict, "firewall-not-in-git"},
	} {
		req := httptest.NewRequest(tc.method, "/api/v1/sovereigns/s1/gateways/gateway-system/"+tc.gw+"/firewall",
			strings.NewReader(`{"implementation":"coraza","mode":"detect","level":1}`))
		req = req.WithContext(context.WithValue(req.Context(), auth.ClaimsKey, &auth.Claims{Email: "admin@example.invalid", Tier: "admin"}))
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		body := map[string]any{}
		_ = json.Unmarshal(w.Body.Bytes(), &body)
		if code, _ := body["error"].(string); w.Code != tc.status || code != tc.code {
			t.Fatalf("%s %s: %d %s (%v), want %d %s", tc.method, tc.gw, w.Code, code, body["message"], tc.status, tc.code)
		}
	}
}
