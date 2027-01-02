package launchapp

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func org(name, slug, subdomain, tenantID string) unstructured.Unstructured {
	o := unstructured.Unstructured{Object: map[string]any{
		"metadata": map[string]any{"name": name},
		"spec":     map[string]any{"slug": slug, "tenantPublic": map[string]any{"subdomain": subdomain}},
	}}
	o.SetLabels(map[string]string{"openova.io/tenant-id": tenantID})
	return o
}

// TestOrgRecord: the name as it stands wins over the namespace form in either
// order of the list, and two objects that could be meant are none.
func TestOrgRecord(t *testing.T) {
	foo, orgFoo := org("foo", "foo", "", ""), org("org-foo", "org-foo", "", "")
	other := org("other", "other", "foo", "")
	for _, x := range []struct {
		name, slug    string
		namespaceForm bool
		items         []unstructured.Unstructured
		want          string
		err           error
	}{
		{"exact beside the namespace form", "org-foo", true, []unstructured.Unstructured{foo, orgFoo}, "org-foo", nil},
		{"the shorter name", "foo", true, []unstructured.Unstructured{foo, orgFoo}, "foo", nil},
		{"namespace form", "org-foo", true, []unstructured.Unstructured{foo}, "foo", nil},
		{"namespace form not asked for", "org-foo", false, []unstructured.Unstructured{foo}, "", nil},
		{"namespace form of the tenant id", "org-77", true, []unstructured.Unstructured{org("bar", "bar", "", "77"), foo}, "bar", nil},
		{"subdomain", "front", false, []unstructured.Unstructured{foo, org("bar", "bar", "front", "")}, "bar", nil},
		{"spelling", " Foo ", false, []unstructured.Unstructured{foo}, "foo", nil},
		{"slug of one, subdomain of another", "foo", true, []unstructured.Unstructured{foo, other}, "", ErrAmbiguous},
		{"slug of one, tenant id of another", "foo", true, []unstructured.Unstructured{foo, org("bar", "bar", "", "foo")}, "", ErrAmbiguous},
		{"namespace form of two", "org-foo", true, []unstructured.Unstructured{foo, other}, "", ErrAmbiguous},
		{"nobody", "baz", true, []unstructured.Unstructured{foo, orgFoo}, "", nil},
		{"no name", "", true, []unstructured.Unstructured{foo, org("bar", "", "", "")}, "", nil},
		{"the prefix alone", "org-", true, []unstructured.Unstructured{foo, org("bar", "", "", "")}, "", nil},
	} {
		for _, order := range []string{"as listed", "reversed"} {
			got, err := OrgRecord(x.items, x.slug, x.namespaceForm)
			name := ""
			if got != nil {
				name = got.GetName()
			}
			if name != x.want || !errors.Is(err, x.err) {
				t.Errorf("%s, %s: got %q, %v; want %q, %v", x.name, order, name, err, x.want, x.err)
			}
			slices.Reverse(x.items)
		}
	}
}

func TestHostBelongsTo(t *testing.T) {
	const domain = "a.homes.example"
	for _, x := range []struct {
		host, domain string
		want         bool
	}{
		{"agenity." + domain, domain, true},
		{"x.agenity-2." + domain, domain, true},
		{domain, domain, true},
		{"agenity.b.homes.example", domain, false},
		{"agenity.ba.homes.example", domain, false},
		{"monitoring.otech.example", domain, false},
		{"monitoring.otech.example", "", false},
		{"", "", false},
		{"evil.example/x." + domain, domain, false},
		{"evil.example#x." + domain, domain, false},
		{"evil.example?x." + domain, domain, false},
		{`evil.example\x.` + domain, domain, false},
		{"evil.example@x." + domain, domain, false},
		{"x@evil." + domain, domain, false},
		{"evil.example:443." + domain, domain, false},
		{"agenity." + domain + ":8443", domain, false},
		{"evil.example%2fx." + domain, domain, false},
		{"evil.example x." + domain, domain, false},
		{"evil.example\nx." + domain, domain, false},
		{"evil.example\tx." + domain, domain, false},
		{"agenity." + domain + "\n", domain, false},
		{"evil.example\u3002x." + domain, domain, false},
		{"evil_example." + domain, domain, false},
		{"Agenity." + domain, domain, false},
		{"A.homes.example", domain, false},
		{"." + domain, domain, false},
		{"x.." + domain, domain, false},
		{"-x." + domain, domain, false},
		{"x-." + domain, domain, false},
		{domain + ".", domain, false},
		{strings.Repeat("a", 63) + "." + domain, domain, true},
		{strings.Repeat("a", 64) + "." + domain, domain, false},
		{strings.Repeat("a.", 120) + domain, domain, false},
	} {
		if got := HostBelongsTo(x.host, x.domain); got != x.want {
			t.Errorf("%q under %q: %v", x.host, x.domain, got)
		}
	}
}

// TestUnresolvedCode: only a request without an Organization, for a template
// that an Organization would complete, is told that one is missing.
func TestUnresolvedCode(t *testing.T) {
	for _, x := range []struct{ template, org, want string }{
		{"agenity.{{.OrgDomain}}", "", CodeOrganizationRequired},
		{"agenity.{{ .OrgDomain }}", "", CodeOrganizationRequired},
		{"agenity.{OrgDomain}", " ", CodeOrganizationRequired},
		{"{{.AppName}}.{{.OrgSlug}}.{{.SovereignFQDN}}", "", CodeOrganizationRequired},
		{"agenity.{{.OrgDomain}}", "acme", CodeHostnameUnresolved},
		{"demo.{{.SovereignFQDN}}", "", CodeHostnameUnresolved},
		{"demo.{{.OrgDomian}}", "", CodeHostnameUnresolved},
		{"{{.Typo}}.{{.OrgDomain}}", "", CodeHostnameUnresolved},
		{"", "", CodeHostnameUnresolved},
	} {
		if got := UnresolvedCode(x.template, x.org); got != x.want {
			t.Errorf("%q for %q: %s, want %s", x.template, x.org, got, x.want)
		}
	}
}

func TestShimURL(t *testing.T) {
	for _, x := range []struct{ fqdn, id, want string }{
		{" t01.omani.works ", " uid-1 ", "https://api.t01.omani.works/catalyst/v1/apps/uid-1/openbao-sso-init"},
		{"t01.omani.works", "a/b?c", "https://api.t01.omani.works/catalyst/v1/apps/a%2Fb%3Fc/openbao-sso-init"},
		{"", "uid-1", ""},
		{"t01.omani.works", " ", ""},
	} {
		if got := ShimURL(x.fqdn, x.id); got != x.want {
			t.Errorf("%q, %q: %q, want %q", x.fqdn, x.id, got, x.want)
		}
	}
}
