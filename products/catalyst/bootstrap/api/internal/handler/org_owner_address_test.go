package handler

import (
	"errors"
	"net/http"
	"net/url"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	k8stesting "k8s.io/client-go/testing"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/auth"
	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/store"
)

// prefixedHandler holds the Organizations foo and org-foo, as the intake writes
// them: object name = slug = namespace, and a registered console host. more are
// further Organization objects.
func prefixedHandler(t *testing.T, ui map[string]interface{}, more ...runtime.Object) *Handler {
	t.Helper()
	h := membershipHandler(t)
	for _, s := range []string{"foo", "org-foo"} {
		if err := seedIndex(h.tenants, store.TenantRegistration{
			Host: consoleOf(s), TenantID: s, TenantKind: store.TenantKindOrg, OrganizationNamespace: s,
		}); err != nil {
			t.Fatal(err)
		}
	}
	h.SetSovereignDepsFactory(orgCRDepsFactory(
		orgWithOwners(orgCR("foo", "homes.example", "foo", ""), "owner@foo.example"),
		orgWithOwners(orgCR("org-foo", "homes.example", "org-foo", ""), "owner@org-foo.example"),
	))
	factory, _ := fakeEndpointDynamic(append([]runtime.Object{
		seedApp("uid-foo", "agenity", "foo", "agenity"),
		seedApp("uid-org-foo", "agenity", "org-foo", "agenity"),
		orgCR("foo", "homes.example", "foo", ""), orgCR("org-foo", "homes.example", "org-foo", ""),
	}, more...)...)
	h.SetEndpointPrecheckDeps(EndpointPrecheckDeps{DynamicClient: factory, SovereignFQDN: "otech.example"})
	h.SetCatalogClient(fakeBlueprintInCatalog("agenity", []map[string]interface{}{ui}, false, []string{"singleton"}))
	return h
}

func consoleOf(org string) string { return "console." + org + ".homes.example" }

func ownerOf(org string) *auth.Claims {
	return &auth.Claims{Email: "owner@" + org + ".example", Tier: orgScopedTier, Org: org}
}

func uiAt(template string, tls bool) map[string]interface{} {
	return map[string]interface{}{"name": "ui", "hostnameTemplate": template, "tls": tls, "launchDefault": true, "ssoEnabled": true}
}

// TestOrgOwner_LaunchURL_PrefixedOrganization: org-foo is an Organization of its
// own, not the namespace of foo. Its owner, and a sovereign-admin who opens its
// application, get its own address.
func TestOrgOwner_LaunchURL_PrefixedOrganization(t *testing.T) {
	h := prefixedHandler(t, workspaceUI)
	admin := &auth.Claims{Email: "root@otech.example", Tier: "admin"}
	for _, org := range []string{"foo", "org-foo"} {
		want := "agenity." + org + ".homes.example"
		for who, got := range map[string]string{
			"owner":           launchedURL(t, launch(h, "agenity", consoleOf(org), ownerOf(org))),
			"sovereign-admin": launchedURL(t, launch(h, "uid-"+org, sovereignHost, admin)),
		} {
			if u, err := url.Parse(got); err != nil || u.Host != want {
				t.Errorf("%s, %s: sent to %q, want %s", org, who, got, want)
			}
		}
	}
}

// TestOrgOwner_LaunchURL_AmbiguousOrganization: a second object could be the
// one meant, so no address is given.
func TestOrgOwner_LaunchURL_AmbiguousOrganization(t *testing.T) {
	for name, other := range map[string]*unstructured.Unstructured{
		"by its subdomain": orgCR("bar", "rest.example", "foo", ""),
		"by its tenant id": orgCR("bar", "rest.example", "", "foo"),
	} {
		t.Run(name, func(t *testing.T) {
			h := prefixedHandler(t, workspaceUI, other)
			wantAnswer(t, launch(h, "agenity", consoleOf("foo"), ownerOf("foo")), http.StatusNotFound, "application-not-found")
			launchedURL(t, launch(h, "agenity", consoleOf("org-foo"), ownerOf("org-foo")))
		})
	}
}

// TestOrgOwner_LaunchURL_OrganizationsUnreadable: without the Organization's
// record there is no guess at its domain.
func TestOrgOwner_LaunchURL_OrganizationsUnreadable(t *testing.T) {
	h := prefixedHandler(t, workspaceUI)
	factory, client := fakeEndpointDynamic(seedApp("uid-foo", "agenity", "foo", "agenity"))
	client.PrependReactor("list", "organizations", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("no answer")
	})
	h.SetEndpointPrecheckDeps(EndpointPrecheckDeps{DynamicClient: factory, SovereignFQDN: "otech.example"})
	wantAnswer(t, launch(h, "agenity", consoleOf("foo"), ownerOf("foo")), http.StatusServiceUnavailable, "applications-unavailable")
}

// TestOrgOwner_LaunchURL_TemplateStaysInTheDomain: a Blueprint's text ends in
// the Organization's domain and opens another host.
func TestOrgOwner_LaunchURL_TemplateStaysInTheDomain(t *testing.T) {
	for _, tpl := range []string{
		"evil.example/x.{OrgDomain}", "evil.example#x.{OrgDomain}", "evil.example?x.{OrgDomain}",
		`evil.example\x.{OrgDomain}`, "evil.example@x.{OrgDomain}", "evil.example:443.{OrgDomain}",
		"EVIL.example/x.{OrgDomain}", "evil.example%2fx.{OrgDomain}", "evil.example x.{OrgDomain}",
		"agenity.{OrgDomain}:8443", "agenity.{OrgDomain}/x",
	} {
		w := launch(prefixedHandler(t, uiAt(tpl, true)), "agenity", consoleOf("foo"), ownerOf("foo"))
		if w.Code != http.StatusNotFound {
			t.Errorf("template %q: %d %s", tpl, w.Code, w.Body.String())
		}
	}
	got := launchedURL(t, launch(prefixedHandler(t, uiAt("agenity.{OrgDomain}", false)), "agenity", consoleOf("foo"), ownerOf("foo")))
	if u, err := url.Parse(got); err != nil || u.Scheme != "https" || u.Host != "agenity.foo.homes.example" {
		t.Errorf("a Blueprint without TLS: %q, want https", got)
	}
}

// TestOrgOwner_LaunchURL_SessionWithoutOrganization gets no address anywhere.
func TestOrgOwner_LaunchURL_SessionWithoutOrganization(t *testing.T) {
	h := prefixedHandler(t, workspaceUI)
	nobody := &auth.Claims{Email: "owner@foo.example", Tier: orgScopedTier}
	for _, host := range []string{consoleOf("foo"), sovereignHost, "unknown.example"} {
		if w := launch(h, "agenity", host, nobody); w.Code == http.StatusOK {
			t.Errorf("%s answered %s", host, w.Body.String())
		}
	}
}
