package routehosts

import (
	"testing"

	"github.com/openova-io/openova/products/catalyst/bootstrap/api/internal/store"
)

// The resolver takes every form of a ref the install doors carry, ignores rows
// that are no Organization, and gives nothing on a miss.
func TestConsoleHost(t *testing.T) {
	regs := []store.TenantRegistration{
		{Host: "console.cloud.example", TenantID: "self", TenantKind: store.TenantKindOTECH},
		{Host: "console.nstar.homes.example", TenantID: "t-nstar", TenantKind: store.TenantKindOrg, OrganizationNamespace: "nstar"},
		{Host: "console.acme.rest.example", TenantID: "t-acme", TenantKind: store.TenantKindOrg, OrganizationNamespace: "org-t-acme"},
	}
	for _, c := range []struct{ namespace, ref, want string }{
		{"nstar", "nstar", "console.nstar.homes.example"},
		{"nstar-homes-example", "nstar.homes.example", "console.nstar.homes.example"},
		{"org-t-acme", "org-t-acme", "console.acme.rest.example"},
		{"acme-rest-example", "acme.rest.example", "console.acme.rest.example"},
		{"cloud-example", "cloud.example", ""},
		{"unknown", "unknown", ""},
		{"", "", ""},
	} {
		if got := ConsoleHost(regs, c.namespace, c.ref); got != c.want {
			t.Errorf("ConsoleHost(%q, %q) = %q, want %q", c.namespace, c.ref, got, c.want)
		}
	}
	o := Owners{Namespace: "nstar"}
	o.Register(regs, "nstar")
	if o.ConsoleHost != "console.nstar.homes.example" || len(o.Registered) != 2 || o.Registered["console.acme.rest.example"] != "org-t-acme" {
		t.Errorf("Register gives %+v", o)
	}
}

func TestOrgSlug(t *testing.T) {
	for host, want := range map[string]string{
		"console.demo.homes.example": "demo", "api.demo.homes.example": "demo", "marketplace.acme.rest.example": "acme",
		"console.cloud.example": "cloud", // the caller asks the registry whether it is one
		"demo.homes.example":    "", "homes.example": "", "": "",
	} {
		if got := OrgSlug(host); got != want {
			t.Errorf("OrgSlug(%q) = %q, want %q", host, got, want)
		}
	}
}
