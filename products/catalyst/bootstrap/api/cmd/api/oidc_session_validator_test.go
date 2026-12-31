package main

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	kfake "k8s.io/client-go/kubernetes/fake"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/auth"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/handoverjwt"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/k8scache"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/orgconsole"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/store"
)

// TestMakeSessionValidator_AcceptsOnlyASession: the OpenID provider signs a
// person in from a session of this API. Another token of the same key is not
// one.
func TestMakeSessionValidator_AcceptsOnlyASession(t *testing.T) {
	const issuer = "https://console.site.example"
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := handoverjwt.New(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}), "", 0)
	if err != nil {
		t.Fatal(err)
	}
	validate := makeSessionValidator(signer, issuer, nil, nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
	exp := time.Now().Add(time.Hour).Unix()
	for _, c := range []struct {
		name   string
		claims jwt.MapClaims
		ok     bool
	}{
		{"session", jwt.MapClaims{"iss": issuer, "typ": "session", "email": "a@b.example", "exp": exp}, true},
		{"support session", jwt.MapClaims{"iss": issuer, "typ": "session", "email": "support+a@b.example", "support_session": true, "exp": exp}, false},
		{"agent token", jwt.MapClaims{"iss": issuer, "typ": "agent", "aud": "catalyst-api", "sub": "agent:x", "exp": exp}, false},
		{"another kind", jwt.MapClaims{"iss": issuer, "email": "a@b.example", "role": "sovereign-admin", "exp": exp}, false},
		{"another issuer", jwt.MapClaims{"iss": "https://x.example", "typ": "session", "email": "a@b.example", "exp": exp}, false},
		{"no expiry", jwt.MapClaims{"iss": issuer, "typ": "session", "email": "a@b.example"}, false},
	} {
		tok, err := jwt.NewWithClaims(jwt.SigningMethodRS256, c.claims).SignedString(key)
		if err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest(http.MethodGet, "/oidc/auth", nil)
		req.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: tok})
		email, _, err := validate(req)
		if (err == nil) != c.ok || (c.ok && email != "a@b.example") {
			t.Errorf("%s: %q, %v; want accepted=%v", c.name, email, err, c.ok)
		}
	}
}

// The provider the binary runs accepts the address the realm import gives
// Keycloak's broker.
func TestNewOIDCProvider_IsWiredToTheRealmsBroker(t *testing.T) {
	t.Setenv("SOVEREIGN_FQDN", "sovereign.example")
	t.Setenv("CATALYST_KC_PUBLIC_ADDR", "")
	t.Setenv("CATALYST_KC_REALM", "acme")
	t.Setenv("CATALYST_PIN_BROKER_CLIENT_ID", "")
	p := newOIDCProvider("https://api.sovereign.example", "test-only", nil, nil, nil, orgconsole.New(), nil, slog.Default())
	if want := "https://auth.sovereign.example/realms/acme/broker/catalyst-pin/endpoint"; p.RedirectURI != want {
		t.Errorf("RedirectURI %q, want %q", p.RedirectURI, want)
	}
	if p.ExpectedClientID != "catalyst-pin" {
		t.Errorf("client %q", p.ExpectedClientID)
	}
}

// consoleCluster is one cluster of the cache. With served it holds the
// listener and the route of console.acme.pool.test as the platform writes them.
func consoleCluster(t *testing.T, id, uid string, served bool) k8scache.ClusterRef {
	t.Helper()
	gvr := func(group, resource string) schema.GroupVersionResource {
		return schema.GroupVersionResource{Group: group, Version: "v1", Resource: resource}
	}
	namespaces, gateways, routes := gvr("", "namespaces"), gvr("gateway.networking.k8s.io", "gateways"), gvr("gateway.networking.k8s.io", "httproutes")
	client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{
		namespaces: "NamespaceList", gateways: "GatewayList", routes: "HTTPRouteList",
	})
	create := func(in schema.GroupVersionResource, kind, namespace, name string, spec map[string]any) {
		o := &unstructured.Unstructured{Object: map[string]any{"apiVersion": in.GroupVersion().String(), "kind": kind, "spec": spec}}
		o.SetNamespace(namespace)
		o.SetName(name)
		o.SetUID(types.UID(uid))
		o.SetLabels(map[string]string{"kubernetes.io/metadata.name": name})
		if _, err := client.Resource(in).Namespace(namespace).Create(context.Background(), o, metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	create(namespaces, "Namespace", "", "kube-system", nil)
	if served {
		create(gateways, "Gateway", "kube-system", "console", map[string]any{"listeners": []any{map[string]any{
			"hostname": "*.acme.pool.test", "protocol": "HTTPS", "allowedRoutes": map[string]any{"kinds": []any{map[string]any{"kind": "HTTPRoute"}}}}}})
		create(routes, "HTTPRoute", "catalyst-system", "console", map[string]any{
			"hostnames": []any{"console.acme.pool.test"},
			"rules":     []any{map[string]any{"matches": []any{map[string]any{"path": map[string]any{"type": "Exact", "value": "/oidc/auth"}}}}}})
	}
	return k8scache.ClusterRef{ID: id, CoreClient: kfake.NewSimpleClientset(), DynamicClient: client}
}

// The provider asks a console that the index names only when the cache shows
// the platform's route for it in every region of this installation. A cluster
// of a child is no region of it, and a cluster under two ids is one region.
func TestNewOIDCProvider_AsksAConsoleOnlyAfterTheLook(t *testing.T) {
	const console = "console.acme.pool.test"
	t.Setenv("CATALYST_CONFIGURED_REGIONS", "region-a,region-b")
	x := orgconsole.New()
	x.Replace([]store.TenantRegistration{{
		Host: console, TenantID: "tnt-acme", TenantKind: store.TenantKindOrg, OrganizationNamespace: "acme", ServesSignInStep: true,
	}})
	if !x.ServesSignInStep(console) {
		t.Fatal("the index does not name the console")
	}
	registry := k8scache.NewRegistry()
	for _, k := range k8scache.DefaultKinds {
		if k.Name == "namespace" || k.Name == "gateway" || k.Name == "httproute" {
			if err := registry.Add(k); err != nil {
				t.Fatal(err)
			}
		}
	}
	own, again, peer := consoleCluster(t, "sovereign-one", "own", true), consoleCluster(t, "dep", "own", true), consoleCluster(t, "dep-region-b", "peer", true)
	child := consoleCluster(t, "child", "child", false)
	for name, tc := range map[string]struct {
		clusters []k8scache.ClusterRef // nil: no cache at all
		want     bool
	}{
		"every region":                        {[]k8scache.ClusterRef{own, peer}, true},
		"every region, and a child":           {[]k8scache.ClusterRef{own, again, peer, child}, true},
		"the own region twice, no peer":       {[]k8scache.ClusterRef{own, again}, false},
		"the peer is without the console":     {[]k8scache.ClusterRef{own, consoleCluster(t, "dep-region-b", "peer", false)}, false},
		"no cache of the regions' routes yet": {nil, false},
	} {
		t.Run(name, func(t *testing.T) {
			var f *k8scache.Factory
			if tc.clusters != nil {
				var err error
				f, err = k8scache.NewFactory(k8scache.Config{Logger: slog.New(slog.NewTextHandler(io.Discard, nil)), Registry: registry, Clusters: tc.clusters})
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(f.Stop)
				f.SetChildren(func() []string { return []string{"child"} })
				if err := f.Start(context.Background()); err != nil {
					t.Fatal(err)
				}
				for deadline := time.Now().Add(10 * time.Second); !allSynced(f); time.Sleep(10 * time.Millisecond) {
					if time.Now().After(deadline) {
						t.Fatalf("the cache does not sync: %v", f.Synced())
					}
				}
			}
			p := newOIDCProvider("https://api.sovereign.example", "test-only", nil, nil, nil, x, f, slog.Default())
			if got := p.OrganizationConsole(console); got != tc.want {
				t.Errorf("the console is asked: %v, want %v", got, tc.want)
			}
		})
	}
}

func allSynced(f *k8scache.Factory) bool {
	for _, kinds := range f.Synced() {
		if !kinds["namespace"] || !kinds["gateway"] || !kinds["httproute"] {
			return false
		}
	}
	return true
}
